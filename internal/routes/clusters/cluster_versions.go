package clusters

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/Masterminds/semver/v3"
	"github.com/gin-gonic/gin"
	"github.com/google/go-containerregistry/pkg/authn"
	"golang.org/x/sync/errgroup"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
	"github.com/neutree-ai/neutree/internal/registry"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	codeRegistryRateLimited = "10387"
	codeRegistryUnavailable = "10388"

	labelReadConcurrency = 10

	// maxUnavailableInARow bounds the wait for a registry that is down.
	maxUnavailableInARow = 10
)

type availableClusterVersionsResponse struct {
	AvailableVersions []string `json:"available_versions"`
}

// getAvailableClusterVersions handles GET /clusters/available_versions
// Query params: image_registry (required), workspace (required), cluster_type (required), accelerator_type (optional)
func getAvailableClusterVersions(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		workspace := c.Query("workspace")
		if workspace == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "workspace is required"})
			return
		}

		imageRegistryName := c.Query("image_registry")
		if imageRegistryName == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "image_registry is required"})
			return
		}

		clusterType := c.Query("cluster_type")
		if clusterType == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cluster_type is required"})
			return
		}

		acceleratorType := c.Query("accelerator_type")

		// Get image registry
		imageRegistries, err := deps.Storage.ListImageRegistry(storage.ListOption{
			Filters: []storage.Filter{
				{Column: "metadata->name", Operator: "eq", Value: fmt.Sprintf(`"%s"`, imageRegistryName)},
				{Column: "metadata->workspace", Operator: "eq", Value: fmt.Sprintf(`"%s"`, workspace)},
			},
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to get image registry: %v", err)})
			return
		}

		if len(imageRegistries) == 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("image registry %s/%s not found", workspace, imageRegistryName)})
			return
		}

		imageRegistry := &imageRegistries[0]
		useHTTP := util.IsHTTPRegistryURL(imageRegistry.Spec.URL)

		imagePrefix, err := util.GetImagePrefix(imageRegistry)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to get image prefix: %v", err)})
			return
		}

		var imageName string

		switch clusterType {
		case string(v1.SSHClusterType):
			imageName = v1.NeutreeServeImageName
		case string(v1.KubernetesClusterType):
			imageName = v1.NeutreeRouterImageName
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("unsupported cluster_type: %s, must be 'ssh' or 'kubernetes'", clusterType)})
			return
		}

		imageRepo := imagePrefix + "/" + imageName

		// Build auth
		username, password, err := util.GetImageRegistryAuthInfo(imageRegistry)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to get auth info: %v", err)})
			return
		}

		var auth authn.Authenticator
		if username != "" || password != "" {
			auth = authn.FromConfig(authn.AuthConfig{
				Username: username,
				Password: password,
			})
		} else {
			auth = authn.Anonymous
		}

		// The labels of an image are the truth about its version and accelerator.
		// Images without the version label (dev builds) are not listed.
		tags, err := deps.ImageService.ListImageTags(imageRepo, auth, useHTTP)
		if err != nil {
			if registry.IsUnavailable(err) {
				registryUnavailable(c, workspace, imageRegistryName, err)
				return
			}

			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to list image tags: %v", err)})

			return
		}

		images, err := readImageLabels(c.Request.Context(), deps.ImageService, imageRepo, tags, auth, useHTTP)
		if err != nil {
			registryUnavailable(c, workspace, imageRegistryName, err)
			return
		}

		// Deduplicate and collect versions
		seen := make(map[string]struct{})
		var versions []*semver.Version

		for _, labels := range images {
			version := selectableVersion(labels, acceleratorType)
			if version == nil {
				continue
			}

			key := version.String()
			if _, ok := seen[key]; ok {
				continue
			}

			seen[key] = struct{}{}

			versions = append(versions, version)
		}

		sort.Sort(semver.Collection(versions))

		availableVersions := make([]string, 0, len(versions))
		for _, v := range versions {
			availableVersions = append(availableVersions, "v"+v.String())
		}

		c.JSON(http.StatusOK, availableClusterVersionsResponse{
			AvailableVersions: availableVersions,
		})
	}
}

// readImageLabels returns the labels of the images behind tags. An image that
// cannot be read is skipped. The call fails when the registry limits requests,
// or when it looks down: no image can be read, or many in a row cannot.
func readImageLabels(ctx context.Context, imageSvc registry.ImageService, imageRepo string, tags []string,
	auth authn.Authenticator, useHTTP bool) ([]map[string]string, error) {
	images := make([]map[string]string, len(tags))

	var (
		mu       sync.Mutex
		read     int
		failures int // since the last image that was read
		lastErr  error
	)

	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(labelReadConcurrency)

	for i, tag := range tags {
		if !mayHoldSelectableVersion(tag) {
			continue
		}

		group.Go(func() error {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			labels, err := imageSvc.GetImageLabels(imageRepo+":"+tag, auth, useHTTP)
			if registry.IsRateLimited(err) {
				return err
			}

			mu.Lock()
			defer mu.Unlock()

			if err == nil {
				images[i] = labels
				read++
				failures = 0

				return nil
			}

			klog.Warningf("skipping %s:%s: failed to get labels: %v", imageRepo, tag, err)

			if registry.IsUnavailable(err) {
				failures++
				lastErr = err

				if failures >= maxUnavailableInARow {
					return err
				}
			}

			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return nil, err
	}

	if read == 0 && lastErr != nil {
		return nil, lastErr
	}

	return images, nil
}

// mayHoldSelectableVersion reports whether the image has to be read. A release
// tag is the version label plus an optional accelerator suffix, so an x.y.z
// that is not selectable rules the image out. The suffix is not compared: it can
// be an accelerator or a pre-release. Any other tag, such as "latest" or "v1",
// says nothing about the version.
func mayHoldSelectableVersion(tag string) bool {
	version, err := semver.StrictNewVersion(strings.TrimPrefix(tag, "v"))
	if err != nil {
		return true
	}

	release := fmt.Sprintf("v%d.%d.%d", version.Major(), version.Minor(), version.Patch())
	selectable, err := clusterversion.IsSelectableClusterVersion(release)

	return err != nil || selectable
}

// selectableVersion returns the cluster version of an image, or nil if the image
// is not to be offered.
func selectableVersion(labels map[string]string, acceleratorType string) *semver.Version {
	label := labels[v1.ImageLabelVersion]
	if label == "" {
		return nil
	}

	if acceleratorType != "" && labels[v1.ImageLabelAcceleratorType] != acceleratorType {
		return nil
	}

	version, err := semver.NewVersion(label)
	if err != nil {
		return nil
	}

	selectable, err := clusterversion.IsSelectableClusterVersion(label)
	if err != nil || !selectable {
		return nil
	}

	return version
}

func registryUnavailable(c *gin.Context, workspace, imageRegistryName string, err error) {
	klog.Errorf("failed to list cluster versions from image registry %s/%s: %v", workspace, imageRegistryName, err)

	if registry.IsRateLimited(err) {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"code":    codeRegistryRateLimited,
			"message": fmt.Sprintf("image registry %s has reached its rate limit", imageRegistryName),
			"hint":    "Retry later",
		})

		return
	}

	c.JSON(http.StatusBadGateway, gin.H{
		"code":    codeRegistryUnavailable,
		"message": fmt.Sprintf("image registry %s did not answer all requests", imageRegistryName),
		"hint":    "Check the image registry and retry",
	})
}
