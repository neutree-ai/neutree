package controllers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/registry"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestImageRegistryController_Sync_RegistryAnswers(t *testing.T) {
	connected := &v1.ImageRegistryStatus{Phase: v1.ImageRegistryPhaseCONNECTED}
	failed := &v1.ImageRegistryStatus{Phase: v1.ImageRegistryPhaseFAILED, ErrorMessage: "wrong password"}
	pending := &v1.ImageRegistryStatus{Phase: v1.ImageRegistryPhasePENDING, ErrorMessage: "429 Too Many Requests"}

	tests := []struct {
		name        string
		status      *v1.ImageRegistryStatus
		answer      int                   // 0: nothing listens
		wantPhase   v1.ImageRegistryPhase // empty: the status is not written
		wantMessage string
	}{
		{name: "rate limit keeps Connected", status: connected, answer: 429},
		{name: "rate limit keeps Failed and its error", status: failed, answer: 429},
		{name: "rate limit keeps Pending", status: pending, answer: 429},
		{name: "rate limit on a new registry", answer: 429,
			wantPhase: v1.ImageRegistryPhasePENDING, wantMessage: "429"},
		{name: "rate limit on an empty status", status: &v1.ImageRegistryStatus{}, answer: 429,
			wantPhase: v1.ImageRegistryPhasePENDING, wantMessage: "429"},
		{name: "Pending connects after the limit", status: pending, answer: 200,
			wantPhase: v1.ImageRegistryPhaseCONNECTED},
		{name: "unauthorized", status: connected, answer: 401,
			wantPhase: v1.ImageRegistryPhaseFAILED, wantMessage: "no pull permission"},
		{name: "server error", status: connected, answer: 501,
			wantPhase: v1.ImageRegistryPhaseFAILED, wantMessage: "501"},
		{name: "unreachable", status: connected,
			wantPhase: v1.ImageRegistryPhaseFAILED, wantMessage: "refused"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/" {
					return
				}

				w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
				w.Header().Set("Content-Length", "2")
				w.Header().Set("Docker-Content-Digest",
					"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a")
				w.WriteHeader(tt.answer)
			}))
			defer server.Close()

			if tt.answer == 0 {
				server.Close()
			}

			storage := storagemocks.NewMockStorage(t)
			if tt.wantPhase != "" {
				storage.On("UpdateImageRegistry", "1", mock.MatchedBy(func(r *v1.ImageRegistry) bool {
					return assert.Equal(t, tt.wantPhase, r.Status.Phase) &&
						assert.Contains(t, r.Status.ErrorMessage, tt.wantMessage) &&
						assert.Equal(t, tt.wantMessage == "", r.Status.ErrorMessage == "")
				})).Return(nil).Once()
			}

			controller := &ImageRegistryController{storage: storage, imageService: registry.NewImageService()}
			err := controller.sync(&v1.ImageRegistry{
				ID:       1,
				Metadata: &v1.Metadata{Name: "hub"},
				Spec:     &v1.ImageRegistrySpec{URL: server.URL},
				Status:   tt.status,
			})
			require.Equal(t, tt.answer != http.StatusOK, err != nil)
		})
	}
}
