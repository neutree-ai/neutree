package clusters

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	fakeregistry "github.com/google/go-containerregistry/pkg/registry"
	containerv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/registry"
	storageMocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

type versionRegistry struct {
	*httptest.Server

	mu     sync.Mutex
	status map[string]int // answer for the manifest of a tag, instead of the image
	reads  map[string]int
	active int
	peak   int
}

func newVersionRegistry(t *testing.T, images map[string]map[string]string) *versionRegistry {
	t.Helper()

	reg := &versionRegistry{status: map[string]int{}, reads: map[string]int{}}
	backend := fakeregistry.New(fakeregistry.Logger(log.New(io.Discard, "", 0)))
	reg.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, tag, isManifest := strings.Cut(r.URL.Path, "/manifests/")
		if !isManifest || r.Method == http.MethodPut {
			backend.ServeHTTP(w, r)
			return
		}

		reg.mu.Lock()
		reg.reads[tag]++
		reg.active++
		reg.peak = max(reg.peak, reg.active)
		status := reg.status[tag]
		reg.mu.Unlock()

		if status != 0 {
			w.WriteHeader(status)
		} else {
			backend.ServeHTTP(w, r)
		}

		reg.mu.Lock()
		reg.active--
		reg.mu.Unlock()
	}))
	t.Cleanup(reg.Close)

	for tag, labels := range images {
		image, err := mutate.Config(empty.Image, containerv1.Config{Labels: labels})
		require.NoError(t, err)
		ref, err := name.ParseReference(strings.TrimPrefix(reg.URL, "http://") + "/" + v1.NeutreeServeImageName + ":" + tag)
		require.NoError(t, err)
		require.NoError(t, remote.Write(ref, image))
	}

	reg.takeReads()

	return reg
}

func (r *versionRegistry) takeReads() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()

	reads := r.reads
	r.reads = map[string]int{}

	return reads
}

func (r *versionRegistry) setStatus(tag string, status int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.status[tag] = status
}

func (r *versionRegistry) dependencies(t *testing.T) *Dependencies {
	t.Helper()

	storage := storageMocks.NewMockStorage(t)
	storage.On("ListImageRegistry", mock.Anything).
		Return([]v1.ImageRegistry{{Spec: &v1.ImageRegistrySpec{URL: r.URL}}}, nil)

	return &Dependencies{Storage: storage, ImageService: registry.NewImageService()}
}

func requestVersions(deps *Dependencies, acceleratorType string) *httptest.ResponseRecorder {
	c, w := createTestContextWithQuery(map[string]string{
		"workspace": "default", "image_registry": "hub", "cluster_type": "ssh", "accelerator_type": acceleratorType,
	})
	getAvailableClusterVersions(deps)(c)

	return w
}

func requireVersions(t *testing.T, w *httptest.ResponseRecorder, want ...string) {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var got availableClusterVersionsResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Equal(t, want, got.AvailableVersions)
}

func requireCode(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, w.Code, w.Body.String())

	var got map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Equal(t, code, got["code"])
	require.NotEmpty(t, got["message"])
	require.NotContains(t, got, "available_versions")
}

func image(version, accelerator string) map[string]string {
	return map[string]string{v1.ImageLabelVersion: version, v1.ImageLabelAcceleratorType: accelerator}
}

func TestAvailableClusterVersions_ListAndRequests(t *testing.T) {
	reg := newVersionRegistry(t, map[string]map[string]string{
		"v0.9.0":                  nil,
		"v1.0.0-rocm":             image("v1.0.0", "amd_gpu"),
		"v1.0.1":                  image("v1.0.1", "nvidia_gpu"),
		"v1.0.1-rc.1":             image("v1.0.1-rc.1", "nvidia_gpu"),
		"v1.0.1-alpha.1-0315-1":   image("v1.0.1-alpha.1-0315-1", "nvidia_gpu"),
		"v1.0.2-rc.1":             image("v1.0.2-rc.1", "nvidia_gpu"),
		"v1.1.0":                  image("v1.1.0", "nvidia_gpu"),
		"v1.1.0-rocm":             image("v1.1.0", "amd_gpu"),
		"1.1.0-0626-test":         image("1.1.0-0626-test", "nvidia_gpu"),
		"v1.2.0-rocm":             image("v1.2.0", "amd_gpu"),
		"v1.2.1-0720-fix-NEU-573": image("v1.2.1-0720-fix-NEU-573", "nvidia_gpu"),
		"v1.3.0-dev":              nil,
		"latest":                  image("v1.3.0", "nvidia_gpu"),
		"v1":                      image("v1.4.0", "nvidia_gpu"),
		"old":                     image("v1.0.0", "nvidia_gpu"),
		"rocm-base":               nil,
	})
	deps := reg.dependencies(t)

	requireVersions(t, requestVersions(deps, "nvidia_gpu"),
		"v1.0.2-rc.1", "v1.1.0-0626-test", "v1.1.0", "v1.2.1-0720-fix-NEU-573", "v1.3.0", "v1.4.0")
	requireVersions(t, requestVersions(deps, "amd_gpu"), "v1.1.0", "v1.2.0")
	requireVersions(t, requestVersions(deps, ""),
		"v1.0.2-rc.1", "v1.1.0-0626-test", "v1.1.0", "v1.2.0", "v1.2.1-0720-fix-NEU-573", "v1.3.0", "v1.4.0")

	// Three requests, one read of each tag that can matter.
	reads := reg.takeReads()
	require.Len(t, reads, 11)

	for tag, count := range reads {
		require.Equal(t, 1, count, tag)
	}
}

func TestAvailableClusterVersions_RateLimitIsAnErrorAndIsNotCached(t *testing.T) {
	reg := newVersionRegistry(t, map[string]map[string]string{
		"v1.1.0": image("v1.1.0", "nvidia_gpu"),
		"v1.2.0": image("v1.2.0", "nvidia_gpu"),
	})
	reg.setStatus("v1.2.0", http.StatusTooManyRequests)
	deps := reg.dependencies(t)

	requireCode(t, requestVersions(deps, ""), http.StatusServiceUnavailable, codeRegistryRateLimited)

	reg.setStatus("v1.2.0", 0)
	requireVersions(t, requestVersions(deps, ""), "v1.1.0", "v1.2.0")
}

func TestAvailableClusterVersions_StopsAtTheRateLimit(t *testing.T) {
	images := map[string]map[string]string{}
	for minor := range 40 {
		images[fmt.Sprintf("v2.%d.0", minor)] = nil
	}

	reg := newVersionRegistry(t, images)
	for tag := range images {
		reg.setStatus(tag, http.StatusTooManyRequests)
	}

	requireCode(t, requestVersions(reg.dependencies(t), ""), http.StatusServiceUnavailable, codeRegistryRateLimited)
	require.Less(t, len(reg.takeReads()), len(images))
	require.LessOrEqual(t, reg.peak, labelReadConcurrency)
}

func TestAvailableClusterVersions_OtherFailures(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		tags   []string
		broken bool
	}{
		{name: "missing manifest is one broken image", status: http.StatusNotFound, tags: []string{"v1.2.0"}},
		{name: "forbidden is one broken image", status: http.StatusForbidden, tags: []string{"v1.2.0"}},
		{name: "server error on one tag is one broken image", status: http.StatusInternalServerError, tags: []string{"v1.2.0"}},
		{name: "server error on every tag is the registry", status: http.StatusInternalServerError, tags: []string{"v1.1.0", "v1.2.0"}, broken: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := newVersionRegistry(t, map[string]map[string]string{
				"v1.1.0": image("v1.1.0", "nvidia_gpu"),
				"v1.2.0": image("v1.2.0", "nvidia_gpu"),
			})
			for _, tag := range tt.tags {
				reg.setStatus(tag, tt.status)
			}

			w := requestVersions(reg.dependencies(t), "")
			if tt.broken {
				requireCode(t, w, http.StatusBadGateway, codeRegistryUnavailable)
			} else {
				requireVersions(t, w, "v1.1.0")
			}
		})
	}
}

func TestAvailableClusterVersions_RateLimitOnTheTagList(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)

	reg := &versionRegistry{Server: server}
	requireCode(t, requestVersions(reg.dependencies(t), ""), http.StatusServiceUnavailable, codeRegistryRateLimited)
}

func TestAvailableClusterVersions_StopsWhenTheRegistryIsDown(t *testing.T) {
	images := map[string]map[string]string{}
	for minor := range 60 {
		images[fmt.Sprintf("v2.%d.0", minor)] = nil
	}

	reg := newVersionRegistry(t, images)
	for tag := range images {
		reg.setStatus(tag, http.StatusInternalServerError)
	}

	requireCode(t, requestVersions(reg.dependencies(t), ""), http.StatusBadGateway, codeRegistryUnavailable)
	require.Less(t, len(reg.takeReads()), len(images))
}
