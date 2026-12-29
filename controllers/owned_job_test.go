package controllers

import (
	"context"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/component"
	registrymocks "github.com/neutree-ai/neutree/internal/registry/mocks"
)

// imageServiceAnswering gives every image check the same answer.
func imageServiceAnswering(t *testing.T, exists bool, err error) *registrymocks.MockImageService {
	t.Helper()

	images := registrymocks.NewMockImageService(t)
	images.On("CheckImageExists", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(exists, err).Maybe()

	return images
}

func missingImageMessage(prefix string) string {
	return "image " + prefix + "/neutree/llm-bench:" + component.LLMBench +
		" is not in the image registry; import the llm-bench package with `neutree-cli import tool`"
}

func TestJobImageCheckUsesTheRegistry(t *testing.T) {
	for name, tt := range map[string]struct {
		url     string
		config  v1.ImageRegistryAuthConfig
		auth    authn.Authenticator
		useHTTP bool
	}{
		"HTTPS, anonymous": {url: "https://registry.example.com", auth: authn.Anonymous},
		"HTTP, password": {
			url: "http://registry.example.com", config: v1.ImageRegistryAuthConfig{Username: "u", Password: "p"},
			auth: authn.FromConfig(authn.AuthConfig{Username: "u", Password: "p"}), useHTTP: true,
		},
		"encoded credentials": {
			url: "registry.example.com", config: v1.ImageRegistryAuthConfig{Auth: "dTpw"},
			auth: authn.FromConfig(authn.AuthConfig{Auth: "dTpw"}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			images := registrymocks.NewMockImageService(t)
			images.On("CheckImageExists", mock.MatchedBy(func(ctx context.Context) bool {
				deadline, ok := ctx.Deadline()
				return ok && time.Until(deadline) <= imageCheckTimeout
			}), "registry.example.com/a:b", tt.auth, tt.useHTTP).Return(false, nil).Once()

			image := &jobImage{ref: "registry.example.com/a:b", registry: &v1.ImageRegistry{
				Spec: &v1.ImageRegistrySpec{URL: tt.url, AuthConfig: tt.config},
			}}
			assert.True(t, image.missing(images))
		})
	}
}
