package controllers

import (
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/gateway"
	gatewaymocks "github.com/neutree-ai/neutree/internal/gateway/mocks"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func newTestExternalEndpointController(store *storagemocks.MockStorage, gw *gatewaymocks.MockGateway) *ExternalEndpointController {
	c, _ := NewExternalEndpointController(&ExternalEndpointControllerOption{Storage: store, Gw: gw})
	return c
}

func ee(id int, phase v1.ExternalEndpointPhase) *v1.ExternalEndpoint {
	e := &v1.ExternalEndpoint{
		ID: id,
		Metadata: &v1.Metadata{
			Name:      "test-ext-ep-" + strconv.Itoa(id),
			Workspace: "default",
		},
		Spec: &v1.ExternalEndpointSpec{},
	}
	if phase != "" {
		e.Status = &v1.ExternalEndpointStatus{Phase: phase}
	}

	return e
}

// routedEE builds an external endpoint whose upstreams are named and whose
// model routes map each model to one upstream name.
func routedEE(id int, upstreams []string, routes map[string]string) *v1.ExternalEndpoint {
	e := ee(id, v1.ExternalEndpointPhaseRUNNING)

	for _, name := range upstreams {
		e.Spec.Upstreams = append(e.Spec.Upstreams, v1.ExternalEndpointUpstreamEntry{Name: name})
	}

	for model, upstream := range routes {
		e.Spec.ModelRoutes = append(e.Spec.ModelRoutes, v1.ExternalEndpointModelRoute{
			Model:   model,
			Targets: []v1.ExternalEndpointModelRouteTarget{{Upstream: upstream}},
		})
	}

	return e
}

func eeDel(id int, phase v1.ExternalEndpointPhase) *v1.ExternalEndpoint {
	e := ee(id, phase)
	e.Metadata.DeletionTimestamp = time.Now().Format(time.RFC3339Nano)

	return e
}

/* ---------- Reconcile ---------- */

func TestExternalEndpointController_Reconcile(t *testing.T) {
	tests := []struct {
		name    string
		obj     any
		wantErr bool
	}{
		{
			name:    "valid external endpoint",
			obj:     ee(1, v1.ExternalEndpointPhaseRUNNING),
			wantErr: false,
		},
		{
			name:    "invalid type",
			obj:     "not-an-external-endpoint",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ms := &storagemocks.MockStorage{}
			gw := &gatewaymocks.MockGateway{}
			c := &ExternalEndpointController{
				storage:     ms,
				gw:          gw,
				syncHandler: func(*v1.ExternalEndpoint) error { return nil },
			}
			err := c.Reconcile(tt.obj)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

/* ---------- Deletion ---------- */

func TestExternalEndpointController_Sync_Deletion(t *testing.T) {
	id := 1
	tests := []struct {
		name    string
		in      *v1.ExternalEndpoint
		setup   func(*storagemocks.MockStorage, *gatewaymocks.MockGateway)
		wantErr bool
	}{
		{
			name: "phase=DELETED deletes from DB",
			in:   eeDel(id, v1.ExternalEndpointPhaseDELETED),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				expectPolicyRemoval(s, "route:/workspace/default/external-endpoint/test-ext-ep-1")
				s.On("DeleteExternalEndpoint", strconv.Itoa(id)).Return(nil)
			},
			wantErr: false,
		},
		{
			name: "phase=DELETED delete fails returns error",
			in:   eeDel(id, v1.ExternalEndpointPhaseDELETED),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				expectPolicyRemoval(s, "route:/workspace/default/external-endpoint/test-ext-ep-1")
				s.On("DeleteExternalEndpoint", strconv.Itoa(id)).Return(assert.AnError)
			},
			wantErr: true,
		},
		{
			name: "gateway config deletion failure keeps resource retryable",
			in:   eeDel(id, v1.ExternalEndpointPhaseRUNNING),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("DeleteExternalEndpoint", mock.Anything).Return(assert.AnError)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(e *v1.ExternalEndpoint) bool {
					return e.Status.Phase == v1.ExternalEndpointPhaseFAILED && e.Status.ErrorMessage != ""
				})).Return(nil)
			},
			wantErr: true,
		},
		{
			name: "first deletion calls gateway and updates to DELETED",
			in:   eeDel(id, v1.ExternalEndpointPhasePENDING),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("DeleteExternalEndpoint", mock.Anything).Return(nil)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil && ee.Status.Phase == v1.ExternalEndpointPhaseDELETED
				})).Return(nil)
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ms := &storagemocks.MockStorage{}
			gw := &gatewaymocks.MockGateway{}
			tt.setup(ms, gw)
			c := newTestExternalEndpointController(ms, gw)
			err := c.sync(tt.in)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			ms.AssertExpectations(t)
			gw.AssertExpectations(t)
		})
	}
}

func TestExternalEndpointConfigPersistErrorPreservesServingState(t *testing.T) {
	old := []v1.ExternalEndpointUpstreamStatus{{Ref: "upstream", Phase: v1.ExternalEndpointUpstreamPhaseReady}}
	for _, tc := range []struct {
		name      string
		phase     v1.ExternalEndpointPhase
		wantPhase v1.ExternalEndpointPhase
	}{
		{name: "degraded keeps serving state", phase: v1.ExternalEndpointPhaseDEGRADED, wantPhase: v1.ExternalEndpointPhaseDEGRADED},
		{name: "pending becomes failed", phase: v1.ExternalEndpointPhasePENDING, wantPhase: v1.ExternalEndpointPhaseFAILED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &storagemocks.MockStorage{}
			gw := &gatewaymocks.MockGateway{}
			obj := ee(1, tc.phase)
			obj.Status.UpstreamStatuses = old
			gw.On("SyncExternalEndpoint", mock.Anything).Return([]v1.ExternalEndpointUpstreamStatus{{Ref: "new"}}, gateway.ErrConfigPersist)
			if tc.phase == v1.ExternalEndpointPhaseDEGRADED {
				gw.On("GetExternalEndpointServeUrl", mock.Anything).Return("http://serve", nil)
			}
			store.On("UpdateExternalEndpoint", "1", mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
				if ee.Status == nil || ee.Status.Phase != tc.wantPhase {
					return false
				}
				if tc.wantPhase == v1.ExternalEndpointPhaseDEGRADED {
					return len(ee.Status.UpstreamStatuses) == 1 && ee.Status.UpstreamStatuses[0].Ref == "upstream"
				}
				return len(ee.Status.UpstreamStatuses) == 1 && ee.Status.UpstreamStatuses[0].Ref == "new"
			})).Return(nil)
			c := newTestExternalEndpointController(store, gw)
			require.ErrorIs(t, c.sync(obj), gateway.ErrConfigPersist)
			store.AssertExpectations(t)
			gw.AssertExpectations(t)
		})
	}
}

/* ---------- Create / Update ---------- */

func TestExternalEndpointController_Sync_CreateUpdate(t *testing.T) {
	id := 1
	tests := []struct {
		name    string
		in      *v1.ExternalEndpoint
		setup   func(*storagemocks.MockStorage, *gatewaymocks.MockGateway)
		wantErr bool
	}{
		{
			name: "sync success transitions Pending to Running",
			in:   ee(id, v1.ExternalEndpointPhasePENDING),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return(nil, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("http://serve-url", nil)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil &&
						ee.Status.Phase == v1.ExternalEndpointPhaseRUNNING &&
						ee.Status.ServiceURL == "http://serve-url"
				})).Return(nil)
			},
			wantErr: false,
		},
		{
			name: "sync success with no prior status transitions to Running",
			in:   ee(id, ""),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return(nil, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("", nil)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil && ee.Status.Phase == v1.ExternalEndpointPhaseRUNNING
				})).Return(nil)
			},
			wantErr: false,
		},
		{
			name: "sync failure transitions to Failed",
			in:   ee(id, v1.ExternalEndpointPhasePENDING),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return(nil, assert.AnError)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil && ee.Status.Phase == v1.ExternalEndpointPhaseFAILED
				})).Return(nil)
			},
			wantErr: true,
		},
		{
			name: "already running with same URL recomputes but skips storage write",
			in: func() *v1.ExternalEndpoint {
				e := ee(id, v1.ExternalEndpointPhaseRUNNING)
				e.Status = &v1.ExternalEndpointStatus{
					Phase:      v1.ExternalEndpointPhaseRUNNING,
					ServiceURL: "http://stable-gateway/path",
				}
				return e
			}(),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return(nil, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("http://stable-gateway/path", nil)
				// No UpdateExternalEndpoint expectation: drift detect should suppress write.
			},
			wantErr: false,
		},
		{
			// When the gateway proxy URL changes (e.g. neutree-core restarts with a
			// different --gateway-proxy-url), existing RUNNING external endpoints must
			// refresh status.service_url on the next reconcile instead of staying frozen.
			name: "already running with stale URL refreshes service_url on drift",
			in: func() *v1.ExternalEndpoint {
				e := ee(id, v1.ExternalEndpointPhaseRUNNING)
				e.Status = &v1.ExternalEndpointStatus{
					Phase:      v1.ExternalEndpointPhaseRUNNING,
					ServiceURL: "http://old-gateway/path",
				}
				return e
			}(),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return(nil, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("http://new-gateway/path", nil)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil &&
						ee.Status.Phase == v1.ExternalEndpointPhaseRUNNING &&
						ee.Status.ServiceURL == "http://new-gateway/path"
				})).Return(nil)
			},
			wantErr: false,
		},
		{
			name: "already failed with same error skips storage write",
			in: func() *v1.ExternalEndpoint {
				e := ee(id, v1.ExternalEndpointPhaseFAILED)
				e.Status = &v1.ExternalEndpointStatus{
					Phase:        v1.ExternalEndpointPhaseFAILED,
					ErrorMessage: assert.AnError.Error(),
				}
				return e
			}(),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return(nil, assert.AnError)
				// No UpdateExternalEndpoint: phase and error message unchanged.
			},
			wantErr: true,
		},
		{
			name: "already failed with different error persists new error",
			in: func() *v1.ExternalEndpoint {
				e := ee(id, v1.ExternalEndpointPhaseFAILED)
				e.Status = &v1.ExternalEndpointStatus{
					Phase:        v1.ExternalEndpointPhaseFAILED,
					ErrorMessage: "previous gateway error",
				}
				return e
			}(),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return(nil, assert.AnError)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil &&
						ee.Status.Phase == v1.ExternalEndpointPhaseFAILED &&
						ee.Status.ErrorMessage == assert.AnError.Error()
				})).Return(nil)
			},
			wantErr: true,
		},
		{
			// NEU-580: the gateway pushed the healthy upstreams and reported the
			// broken one. The endpoint serves, so it must not be marked Failed.
			name: "partial upstream failure transitions to Degraded and records detail",
			in:   ee(id, v1.ExternalEndpointPhaseRUNNING),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return([]v1.ExternalEndpointUpstreamStatus{
					{
						Kind:         v1.ExternalEndpointUpstreamKindEndpointRef,
						Ref:          "ep-deleted",
						Models:       []string{"gone"},
						Phase:        v1.ExternalEndpointUpstreamPhaseFailed,
						ErrorMessage: "internal endpoint ep-deleted not found in workspace ws",
					},
					{
						Kind:   v1.ExternalEndpointUpstreamKindExternal,
						Ref:    "https://api.openai.com/v1",
						Models: []string{"fast"},
						Phase:  v1.ExternalEndpointUpstreamPhaseReady,
					},
				}, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("http://serve-url", nil)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil &&
						ee.Status.Phase == v1.ExternalEndpointPhaseDEGRADED &&
						// a degraded endpoint is still served, so the URL is kept fresh
						ee.Status.ServiceURL == "http://serve-url" &&
						strings.Contains(ee.Status.ErrorMessage, "ep-deleted") &&
						len(ee.Status.UpstreamStatuses) == 2 &&
						ee.Status.UpstreamStatuses[0].Phase == v1.ExternalEndpointUpstreamPhaseFailed &&
						ee.Status.UpstreamStatuses[1].Phase == v1.ExternalEndpointUpstreamPhaseReady
				})).Return(nil)
			},
			wantErr: false,
		},
		{
			// A degraded endpoint reconciles repeatedly; identical detail must not
			// rewrite the row on every pass.
			name: "unchanged degraded detail skips storage write",
			in: func() *v1.ExternalEndpoint {
				e := ee(id, v1.ExternalEndpointPhaseDEGRADED)
				e.Status = &v1.ExternalEndpointStatus{
					Phase:      v1.ExternalEndpointPhaseDEGRADED,
					ServiceURL: "http://serve-url",
					ErrorMessage: "1 upstream(s) unavailable and excluded from the gateway " +
						"configuration: ep-deleted",
					UpstreamStatuses: []v1.ExternalEndpointUpstreamStatus{{
						Kind:         v1.ExternalEndpointUpstreamKindEndpointRef,
						Ref:          "ep-deleted",
						Models:       []string{"gone"},
						Phase:        v1.ExternalEndpointUpstreamPhaseFailed,
						ErrorMessage: "internal endpoint ep-deleted not found",
					}, {Ref: "ready", Phase: v1.ExternalEndpointUpstreamPhaseReady}},
				}
				return e
			}(),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return([]v1.ExternalEndpointUpstreamStatus{{
					Kind:         v1.ExternalEndpointUpstreamKindEndpointRef,
					Ref:          "ep-deleted",
					Models:       []string{"gone"},
					Phase:        v1.ExternalEndpointUpstreamPhaseFailed,
					ErrorMessage: "internal endpoint ep-deleted not found",
				}, {Ref: "ready", Phase: v1.ExternalEndpointUpstreamPhaseReady}}, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("http://serve-url", nil)
				// No UpdateExternalEndpoint: nothing user-visible moved.
			},
			wantErr: false,
		},
		{
			// The user restored the deleted endpoint: the phase must fall back to
			// Running and the stale error detail must be cleared.
			name: "recovered upstream transitions Degraded back to Running",
			in: func() *v1.ExternalEndpoint {
				e := ee(id, v1.ExternalEndpointPhaseDEGRADED)
				e.Status = &v1.ExternalEndpointStatus{
					Phase:        v1.ExternalEndpointPhaseDEGRADED,
					ServiceURL:   "http://serve-url",
					ErrorMessage: "1 upstream(s) unavailable",
					UpstreamStatuses: []v1.ExternalEndpointUpstreamStatus{{
						Ref:   "ep-restored",
						Phase: v1.ExternalEndpointUpstreamPhaseFailed,
					}},
				}
				return e
			}(),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return([]v1.ExternalEndpointUpstreamStatus{{
					Ref:   "ep-restored",
					Phase: v1.ExternalEndpointUpstreamPhaseReady,
				}}, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("http://serve-url", nil)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil &&
						ee.Status.Phase == v1.ExternalEndpointPhaseRUNNING &&
						ee.Status.ErrorMessage == "" &&
						len(ee.Status.UpstreamStatuses) == 1 &&
						ee.Status.UpstreamStatuses[0].Phase == v1.ExternalEndpointUpstreamPhaseReady
				})).Return(nil)
			},
			wantErr: false,
		},
		{
			// A spec entry with neither endpoint_ref nor upstream has an empty Ref;
			// the summary must not render an empty identifier.
			name: "degraded summary falls back to position for an unidentifiable upstream",
			in:   ee(id, v1.ExternalEndpointPhaseRUNNING),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return([]v1.ExternalEndpointUpstreamStatus{
					{Ref: "ok-upstream", Phase: v1.ExternalEndpointUpstreamPhaseReady},
					{Ref: "", Kind: v1.ExternalEndpointUpstreamKindExternal, Phase: v1.ExternalEndpointUpstreamPhaseFailed},
				}, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("http://serve-url", nil)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil &&
						ee.Status.Phase == v1.ExternalEndpointPhaseDEGRADED &&
						strings.Contains(ee.Status.ErrorMessage, "upstream #2") &&
						!strings.HasSuffix(ee.Status.ErrorMessage, ": ")
				})).Return(nil)
			},
			wantErr: false,
		},
		{
			// The unavailable configuration was applied successfully; status still
			// reports Failed while periodic reconciliation waits for recovery.
			name: "total upstream failure stays Failed and keeps upstream detail",
			in:   ee(id, v1.ExternalEndpointPhaseRUNNING),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return([]v1.ExternalEndpointUpstreamStatus{{
					Ref:   "ep-deleted",
					Phase: v1.ExternalEndpointUpstreamPhaseFailed,
				}}, nil)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil &&
						ee.Status.Phase == v1.ExternalEndpointPhaseFAILED &&
						len(ee.Status.UpstreamStatuses) == 1
				})).Return(nil)
			},
			wantErr: false,
		},
		{
			// NEU-1004: removing the last model route to an upstream leaves the
			// entry in spec. It serves nothing, so its failure must not degrade
			// the endpoint, but its own status still reports the failure.
			name: "failed upstream without model routes keeps endpoint Running",
			in:   routedEE(id, []string{"tos", "gone"}, map[string]string{"fast": "tos"}),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return([]v1.ExternalEndpointUpstreamStatus{
					{Ref: "https://tos.example/v1", Models: []string{"fast"}, Phase: v1.ExternalEndpointUpstreamPhaseReady},
					{Ref: "ep-deleted", Phase: v1.ExternalEndpointUpstreamPhaseFailed, ErrorMessage: "not found"},
				}, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("http://serve-url", nil)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil &&
						ee.Status.Phase == v1.ExternalEndpointPhaseRUNNING &&
						ee.Status.ErrorMessage == "" &&
						len(ee.Status.UpstreamStatuses) == 2 &&
						ee.Status.UpstreamStatuses[1].Phase == v1.ExternalEndpointUpstreamPhaseFailed
				})).Return(nil)
			},
			wantErr: false,
		},
		{
			// A ready upstream that no route targets cannot serve traffic, so it
			// must not keep the endpoint out of Failed.
			name: "all routed upstreams failed is Failed despite a ready unrouted one",
			in:   routedEE(id, []string{"gone", "idle"}, map[string]string{"fast": "gone"}),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return([]v1.ExternalEndpointUpstreamStatus{
					{Ref: "ep-deleted", Models: []string{"fast"}, Phase: v1.ExternalEndpointUpstreamPhaseFailed},
					{Ref: "https://idle.example/v1", Phase: v1.ExternalEndpointUpstreamPhaseReady},
				}, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("http://serve-url", nil).Maybe()
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil &&
						ee.Status.Phase == v1.ExternalEndpointPhaseFAILED &&
						strings.Contains(ee.Status.ErrorMessage, "ep-deleted") &&
						!strings.Contains(ee.Status.ErrorMessage, "idle")
				})).Return(nil)
			},
			wantErr: false,
		},
		{
			name: "empty serve URL preserves existing serviceURL",
			in: func() *v1.ExternalEndpoint {
				e := ee(id, v1.ExternalEndpointPhasePENDING)
				e.Status = &v1.ExternalEndpointStatus{
					Phase:      v1.ExternalEndpointPhasePENDING,
					ServiceURL: "http://existing-url",
				}
				return e
			}(),
			setup: func(s *storagemocks.MockStorage, g *gatewaymocks.MockGateway) {
				g.On("SyncExternalEndpoint", mock.Anything).Return(nil, nil)
				g.On("GetExternalEndpointServeUrl", mock.Anything).Return("", nil)
				s.On("UpdateExternalEndpoint", strconv.Itoa(id), mock.MatchedBy(func(ee *v1.ExternalEndpoint) bool {
					return ee.Status != nil &&
						ee.Status.Phase == v1.ExternalEndpointPhaseRUNNING &&
						ee.Status.ServiceURL == "http://existing-url"
				})).Return(nil)
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ms := &storagemocks.MockStorage{}
			gw := &gatewaymocks.MockGateway{}
			tt.setup(ms, gw)
			c := newTestExternalEndpointController(ms, gw)
			err := c.sync(tt.in)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			ms.AssertExpectations(t)
			gw.AssertExpectations(t)
		})
	}
}
