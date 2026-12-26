package registry

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/pkg/errors"
	"golang.org/x/sync/singleflight"
)

const (
	// labelFreshness is how long a tag is trusted not to have moved.
	labelFreshness = time.Hour
	// labelReadTimeout bounds reading one image.
	labelReadTimeout = 30 * time.Second
	maxLabelEntries  = 2048
)

// IsRateLimited reports whether the registry, or its token service, answered 429.
func IsRateLimited(err error) bool {
	var responseErr *transport.Error

	return errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusTooManyRequests
}

// IsUnavailable reports whether err is about the registry (rate limit, server
// error, timeout, broken connection) and not about the one image that was read.
func IsUnavailable(err error) bool {
	var responseErr *transport.Error
	if errors.As(err, &responseErr) {
		return responseErr.StatusCode == http.StatusTooManyRequests ||
			responseErr.StatusCode == http.StatusRequestTimeout ||
			responseErr.StatusCode >= http.StatusInternalServerError
	}

	var (
		requestErr *url.Error
		netErr     net.Error
	)

	return errors.As(err, &requestErr) || errors.As(err, &netErr) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF)
}

type labelEntry struct {
	digest    v1.Hash
	labels    map[string]string
	checkedAt time.Time
}

// labelCache keeps the labels of images that were read successfully.
type labelCache struct {
	reads singleflight.Group
	now   func() time.Time

	mu      sync.Mutex
	entries map[string]labelEntry
}

func newLabelCache() *labelCache {
	return &labelCache{now: time.Now, entries: map[string]labelEntry{}}
}

func (c *labelCache) get(key string) (labelEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[key]

	return entry, ok
}

func (c *labelCache) put(key string, digest v1.Hash, labels map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, ok := c.entries[key]; !ok && len(c.entries) >= maxLabelEntries {
		oldest := ""
		for candidate, entry := range c.entries {
			if oldest == "" || entry.checkedAt.Before(c.entries[oldest].checkedAt) {
				oldest = candidate
			}
		}

		delete(c.entries, oldest)
	}

	c.entries[key] = labelEntry{digest: digest, labels: labels, checkedAt: c.now()}
}

// labelCacheKey includes the credentials, so that nobody is served an image that
// only the credentials of another registry can read.
func labelCacheKey(ref name.Reference, auth authn.Authenticator, useHTTP bool) (string, error) {
	config, err := auth.Authorization()
	if err != nil {
		return "", errors.Wrap(err, "failed to read registry credentials")
	}

	credentials, err := json.Marshal([]string{
		config.Username, config.Password, config.Auth, config.IdentityToken, config.RegistryToken,
	})
	if err != nil {
		return "", errors.Wrap(err, "failed to encode registry credentials")
	}

	return fmt.Sprintf("%t %x %s", useHTTP, sha256.Sum256(credentials), ref.Name()), nil
}

func (svc *imageService) GetImageLabels(image string, auth authn.Authenticator, useHTTP bool) (map[string]string, error) {
	ref, err := name.ParseReference(image, registryNameOptions(useHTTP)...)
	if err != nil {
		return nil, errors.Wrap(err, "failed to parse image "+image)
	}

	key, err := labelCacheKey(ref, auth, useHTTP)
	if err != nil {
		return nil, err
	}

	result, err, _ := svc.labels.reads.Do(key, func() (any, error) {
		return svc.readImageLabels(key, ref, auth, useHTTP)
	})
	if err != nil {
		return nil, err
	}

	labels, _ := result.(map[string]string)

	return maps.Clone(labels), nil
}

func (svc *imageService) readImageLabels(key string, ref name.Reference, auth authn.Authenticator,
	useHTTP bool) (map[string]string, error) {
	cached, known := svc.labels.get(key)
	if known && svc.labels.now().Sub(cached.checkedAt) < labelFreshness {
		return cached.labels, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), labelReadTimeout)
	defer cancel()

	options := []remote.Option{
		remote.WithContext(ctx),
		remote.WithAuth(auth),
		remote.WithTransport(svc.registryTransport(ref.Context().Registry.RegistryStr(), useHTTP)),
	}

	if known {
		// Docker Hub counts a GET of a manifest as a pull, but not a HEAD.
		// If the HEAD fails, the GET below reports why.
		if head, err := remote.Head(ref, options...); err == nil && head.Digest == cached.digest {
			svc.labels.put(key, cached.digest, cached.labels)

			return cached.labels, nil
		}
	}

	descriptor, err := remote.Get(ref, options...)
	if err != nil {
		return nil, errors.Wrap(err, "failed to fetch image "+ref.Name())
	}

	img, err := descriptor.Image()
	if err != nil {
		return nil, errors.Wrap(err, "failed to fetch image "+ref.Name())
	}

	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get config for image "+ref.Name())
	}

	labels := map[string]string{}
	if cfg != nil && cfg.Config.Labels != nil {
		labels = cfg.Config.Labels
	}

	svc.labels.put(key, descriptor.Digest, labels)

	return labels, nil
}
