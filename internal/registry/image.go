package registry

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/pkg/errors"
)

var errAuthenticationFailed = errors.New("registry authentication failed: check the credentials or temporary account lock")
var errCredentialCheck = errors.New("could not verify registry credentials")

type ImageService interface {
	// CheckImageExists returns false only when the registry answers that it does
	// not have the image. Every other problem is an error.
	CheckImageExists(ctx context.Context, image string, auth authn.Authenticator, useHTTP bool) (bool, error)
	// CheckPullPermission checks if the provided auth has pull permission for the image
	CheckPullPermission(image string, auth authn.Authenticator, useHTTP bool) (bool, error)
	ListImageTags(imageRepo string, auth authn.Authenticator, useHTTP bool) ([]string, error)
	// GetImageLabels returns the labels from an image's config.
	GetImageLabels(image string, auth authn.Authenticator, useHTTP bool) (map[string]string, error)
}

type imageService struct {
	transport http.RoundTripper
}

func NewImageService() ImageService {
	return &imageService{
		transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		},
	}
}

func (svc *imageService) CheckImageExists(ctx context.Context, image string, auth authn.Authenticator, useHTTP bool) (bool, error) {
	ref, err := name.ParseReference(image, registryNameOptions(useHTTP)...)
	if err != nil {
		return false, errors.Wrap(err, "failed to parse image "+image)
	}

	_, err = remote.Head(ref, remote.WithContext(ctx), remote.WithAuth(auth),
		remote.WithTransport(svc.registryTransport(ref.Context().Registry.RegistryStr(), useHTTP)))
	if err != nil {
		// A 404 of /v2/ or of the token service says nothing about the image.
		var transportErr *transport.Error
		if errors.As(err, &transportErr) && transportErr.StatusCode == http.StatusNotFound &&
			transportErr.Request != nil && strings.Contains(transportErr.Request.URL.Path, "/manifests/") {
			return false, nil
		}

		return false, errors.Wrap(err, "failed to request image "+image)
	}

	return true, nil
}

func (svc *imageService) CheckPullPermission(image string, auth authn.Authenticator, useHTTP bool) (bool, error) {
	ref, err := name.ParseReference(image, registryNameOptions(useHTTP)...)
	if err != nil {
		return false, errors.Wrap(err, "failed to parse image "+image)
	}

	reg := ref.Context().Registry
	rt := svc.registryTransport(reg.RegistryStr(), useHTTP)

	if auth != authn.Anonymous {
		if err := verifyRegistryCredentials(reg, auth, rt); err != nil {
			return false, err
		}
	}

	_, err = remote.Head(ref, remote.WithAuth(auth), remote.WithTransport(rt))
	if err != nil {
		if transportErr, ok := err.(*transport.Error); ok {
			if transportErr.StatusCode == http.StatusUnauthorized || transportErr.StatusCode == http.StatusForbidden {
				return false, nil
			}

			// If the image does not exist, we consider that pull permission is granted
			if transportErr.StatusCode == http.StatusNotFound {
				return true, nil
			}
		}

		return false, errors.Wrap(err, "failed to request image "+image)
	}

	return true, nil
}

func verifyRegistryCredentials(reg name.Registry, auth authn.Authenticator, rt http.RoundTripper) error {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	challenge, err := transport.Ping(ctx, reg, rt)
	if err != nil {
		return errors.Wrap(err, "failed to reach registry")
	}

	if !strings.EqualFold(challenge.Scheme, "bearer") {
		return nil
	}

	// A scoped token can grant anonymous pull on public Harbor projects even
	// when login fails. Request a login token without a repository scope first.
	_, err = transport.Exchange(ctx, reg, auth, rt, nil, challenge)
	if err == nil {
		return nil
	}

	var responseErr *transport.Error
	if errors.As(err, &responseErr) {
		if responseErr.StatusCode == http.StatusUnauthorized {
			return errAuthenticationFailed
		}

		return fmt.Errorf("%w: token service returned HTTP %d %s",
			errCredentialCheck, responseErr.StatusCode, http.StatusText(responseErr.StatusCode))
	}

	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		return fmt.Errorf("%w: %w", errCredentialCheck, err)
	}

	// The exchange error can contain the entire token response.
	return errors.Wrap(errCredentialCheck, "invalid registry authentication response")
}

func (svc *imageService) GetImageLabels(image string, auth authn.Authenticator, useHTTP bool) (map[string]string, error) {
	ref, err := name.ParseReference(image, registryNameOptions(useHTTP)...)
	if err != nil {
		return nil, errors.Wrap(err, "failed to parse image "+image)
	}

	img, err := remote.Image(ref, remote.WithAuth(auth), remote.WithTransport(svc.registryTransport(ref.Context().Registry.RegistryStr(), useHTTP)))
	if err != nil {
		return nil, errors.Wrap(err, "failed to fetch image "+image)
	}

	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get config for image "+image)
	}

	if cfg == nil || cfg.Config.Labels == nil {
		return map[string]string{}, nil
	}

	return cfg.Config.Labels, nil
}

func (svc *imageService) ListImageTags(imageRepo string, auth authn.Authenticator, useHTTP bool) ([]string, error) {
	repo, err := name.NewRepository(imageRepo, registryNameOptions(useHTTP)...)
	if err != nil {
		return nil, errors.Wrap(err, "failed to parse image repo "+imageRepo)
	}

	tags, err := remote.List(repo, remote.WithAuth(auth), remote.WithTransport(svc.registryTransport(repo.Registry.RegistryStr(), useHTTP)))
	if err != nil {
		if transportErr, ok := err.(*transport.Error); ok {
			if transportErr.StatusCode == http.StatusNotFound {
				return nil, nil
			}
		}

		return nil, errors.Wrap(err, "failed to list the image tags of image repo "+imageRepo)
	}

	return tags, nil
}

func registryNameOptions(useHTTP bool) []name.Option {
	if useHTTP {
		return []name.Option{name.Insecure}
	}

	return nil
}

func (svc *imageService) registryTransport(registry string, useHTTP bool) http.RoundTripper {
	if useHTTP {
		return svc.transport
	}

	return &forceHTTPSRegistryTransport{inner: svc.transport, registry: registry}
}

type forceHTTPSRegistryTransport struct {
	inner    http.RoundTripper
	registry string
}

func (t *forceHTTPSRegistryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "http" || request.URL.Host != t.registry {
		return t.inner.RoundTrip(request)
	}

	request = request.Clone(request.Context())
	request.URL.Scheme = "https"

	return t.inner.RoundTrip(request)
}
