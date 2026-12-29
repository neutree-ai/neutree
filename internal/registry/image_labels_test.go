package registry

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	fakeregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
)

// labelRegistry is a registry that records the manifest requests.
type labelRegistry struct {
	image string

	mu       sync.Mutex
	requests []string
	status   int
	delay    time.Duration
	password string
}

func newLabelRegistry(t *testing.T) *labelRegistry {
	t.Helper()

	reg := &labelRegistry{}
	backend := fakeregistry.New(fakeregistry.Logger(log.New(io.Discard, "", 0)))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reg.mu.Lock()
		status, delay, password := reg.status, reg.delay, reg.password
		isRead := strings.Contains(r.URL.Path, "/manifests/") && r.Method != http.MethodPut
		if isRead {
			reg.requests = append(reg.requests, r.Method)
		}
		reg.mu.Unlock()

		if _, given, _ := r.BasicAuth(); given != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		if isRead {
			time.Sleep(delay)

			if status != 0 {
				w.WriteHeader(status)
				return
			}
		}

		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	reg.image = strings.TrimPrefix(server.URL, "http://") + "/neutree/router:v1.2.0"

	return reg
}

func (r *labelRegistry) push(t *testing.T, version string) {
	t.Helper()

	image, err := mutate.Config(empty.Image, v1.Config{Labels: map[string]string{"version": version}})
	require.NoError(t, err)
	ref, err := name.ParseReference(r.image)
	require.NoError(t, err)
	require.NoError(t, remote.Write(ref, image))
	r.takeRequests()
}

func (r *labelRegistry) set(change func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change()
}

func (r *labelRegistry) takeRequests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	requests := r.requests
	r.requests = nil

	return requests
}

func newTestLabelService() (svc *imageService, advance func(time.Duration)) {
	now := time.Now()
	svc = &imageService{transport: &http.Transport{}, labels: newLabelCache()}
	svc.labels.now = func() time.Time { return now }

	return svc, func(d time.Duration) { now = now.Add(d) }
}

func TestImageService_GetImageLabelsReadsATagOnce(t *testing.T) {
	reg := newLabelRegistry(t)
	reg.push(t, "v1.2.0")
	svc, advance := newTestLabelService()

	read := func() string {
		labels, err := svc.GetImageLabels(reg.image, authn.Anonymous, true)
		require.NoError(t, err)

		version := labels["version"]
		labels["version"] = "changed by the caller"

		return version
	}

	require.Equal(t, "v1.2.0", read())
	require.Equal(t, []string{http.MethodGet}, reg.takeRequests())

	require.Equal(t, "v1.2.0", read())
	require.Empty(t, reg.takeRequests())

	// The tag did not move: only the free HEAD, and then fresh again.
	advance(labelFreshness)
	require.Equal(t, "v1.2.0", read())
	require.Equal(t, "v1.2.0", read())
	require.Equal(t, []string{http.MethodHead}, reg.takeRequests())

	reg.push(t, "v1.2.0-moved")
	advance(labelFreshness)
	require.Equal(t, "v1.2.0-moved", read())
	require.Equal(t, []string{http.MethodHead, http.MethodGet}, reg.takeRequests())
}

func TestImageService_GetImageLabelsConcurrentCallsReadOnce(t *testing.T) {
	reg := newLabelRegistry(t)
	reg.push(t, "v1.2.0")
	reg.set(func() { reg.delay = 50 * time.Millisecond })
	svc, _ := newTestLabelService()

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			labels, err := svc.GetImageLabels(reg.image, authn.Anonymous, true)
			if err != nil || labels["version"] != "v1.2.0" {
				t.Errorf("labels %v, error %v", labels, err)
			}
		})
	}
	wg.Wait()

	require.Equal(t, []string{http.MethodGet}, reg.takeRequests())
}

func TestImageService_GetImageLabelsDoesNotCacheFailures(t *testing.T) {
	reg := newLabelRegistry(t)
	reg.push(t, "v1.2.0")
	svc, advance := newTestLabelService()

	reg.set(func() { reg.status = http.StatusTooManyRequests })
	_, err := svc.GetImageLabels(reg.image, authn.Anonymous, true)
	require.True(t, IsRateLimited(err), "%v", err)

	reg.set(func() { reg.status = 0 })
	_, err = svc.GetImageLabels(reg.image, authn.Anonymous, true)
	require.NoError(t, err)

	advance(labelFreshness)
	reg.set(func() { reg.status = http.StatusTooManyRequests })
	_, err = svc.GetImageLabels(reg.image, authn.Anonymous, true)
	require.True(t, IsRateLimited(err), "%v", err)
}

func TestImageService_GetImageLabelsKeepsCredentialsApart(t *testing.T) {
	reg := newLabelRegistry(t)
	reg.push(t, "v1.2.0")
	reg.set(func() { reg.password = "right" })
	svc, _ := newTestLabelService()

	login := func(password string) authn.Authenticator {
		return authn.FromConfig(authn.AuthConfig{Username: "reader", Password: password})
	}

	_, err := svc.GetImageLabels(reg.image, login("right"), true)
	require.NoError(t, err)

	for _, auth := range []authn.Authenticator{login("wrong"), authn.Anonymous} {
		_, err = svc.GetImageLabels(reg.image, auth, true)
		require.Error(t, err)
	}
}

func TestLabelCacheIsBounded(t *testing.T) {
	cache := newLabelCache()
	now := time.Now()
	cache.now = func() time.Time { now = now.Add(time.Second); return now }

	for i := range maxLabelEntries + 1 {
		cache.put(fmt.Sprint(i), v1.Hash{}, nil)
	}

	require.Len(t, cache.entries, maxLabelEntries)
	require.NotContains(t, cache.entries, "0")
	require.Contains(t, cache.entries, "1")
}

func TestIsUnavailable(t *testing.T) {
	status := func(code int) error {
		return errors.Wrap(&transport.Error{StatusCode: code}, "failed")
	}

	for _, err := range []error{
		status(429), status(408), status(500), status(503),
		&url.Error{Op: "Get", Err: errors.New("refused")}, &net.DNSError{},
		context.DeadlineExceeded, errors.Wrap(io.ErrUnexpectedEOF, "failed"),
	} {
		require.True(t, IsUnavailable(err), "%v", err)
	}

	for _, err := range []error{nil, status(401), status(403), status(404), errors.New("invalid manifest")} {
		require.False(t, IsUnavailable(err), "%v", err)
	}
}

func TestImageService_CheckPullPermissionReportsRateLimit(t *testing.T) {
	credentials := authn.FromConfig(authn.AuthConfig{Username: "reader", Password: "valid"})

	for _, limited := range []string{"/v2/", "/auth", "/v2/team/model/manifests/latest"} {
		for _, auth := range []authn.Authenticator{authn.Anonymous, credentials} {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case limited:
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte("secret"))
				case "/v2/":
					w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+r.Host+`/auth",service="registry"`)
					w.WriteHeader(http.StatusUnauthorized)
				case "/auth":
					_, _ = w.Write([]byte(`{"token":"valid"}`))
				}
			}))

			allowed, err := NewImageService().CheckPullPermission(
				strings.TrimPrefix(server.URL, "https://")+"/team/model:latest", auth, false)
			server.Close()

			require.False(t, allowed)
			require.True(t, IsRateLimited(err), "%s: %v", limited, err)

			if limited == "/auth" && auth == credentials {
				require.ErrorIs(t, err, errCredentialCheck)
				require.NotContains(t, err.Error(), "secret")
			}
		}
	}
}
