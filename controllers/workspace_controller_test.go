package controllers

import (
	"strconv"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/dataset/builtin"
	"github.com/neutree-ai/neutree/pkg/storage"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

// newTestWorkspaceController is a helper to create a WorkspaceController with mocked storage for testing.
func newTestWorkspaceController(storage *storagemocks.MockStorage, engines []*v1.Engine) *WorkspaceController {
	c, _ := NewWorkspaceController(&WorkspaceControllerOption{
		Storage:         storage,
		BuiltinEngines:  func() ([]*v1.Engine, error) { return engines, nil },
		BuiltinDatasets: func() ([]builtin.Dataset, error) { return nil, nil },
	})

	return c
}

// testWorkspace is a helper to create a basic Workspace object for tests.
func testWorkspace(id int, phase v1.WorkspacePhase) *v1.Workspace {
	workspace := &v1.Workspace{
		ID: id,
		Metadata: &v1.Metadata{
			Name: "test-workspace-" + strconv.Itoa(id),
		},
		// Spec is not defined in the provided type, so omit it.
	}
	if phase != "" { // Only set status if phase is provided.
		workspace.Status = &v1.WorkspaceStatus{Phase: phase}
	}
	return workspace
}

// testWorkspaceWithDeletionTimestamp is a helper to create a Workspace object marked for deletion.
func testWorkspaceWithDeletionTimestamp(id int, phase v1.WorkspacePhase) *v1.Workspace {
	workspace := testWorkspace(id, phase)
	workspace.Metadata.DeletionTimestamp = time.Now().Format(time.RFC3339Nano)
	return workspace
}

// --- Tests for the 'sync' method ---

func TestWorkspaceController_Sync_Deletion(t *testing.T) {
	workspaceID := 1
	workspaceIDStr := strconv.Itoa(workspaceID)

	tests := []struct {
		name      string
		input     *v1.Workspace
		mockSetup func(*storagemocks.MockStorage)
		wantErr   bool
	}{
		{
			name:  "Deleting (Phase=DELETED) -> Deleted (DB delete success)",
			input: testWorkspaceWithDeletionTimestamp(workspaceID, v1.WorkspacePhaseDELETED),
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("CallDatabaseFunction", "delete_workspace_gateway_policies", map[string]any{"p_workspace": "test-workspace-1"}, nil).Return(nil).Once()
				s.On("DeleteWorkspace", workspaceIDStr).Return(nil).Once()
			},
			wantErr: false,
		},
		{
			name:  "Deleting (Phase=DELETED) -> Error (DB delete failed)",
			input: testWorkspaceWithDeletionTimestamp(workspaceID, v1.WorkspacePhaseDELETED),
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("CallDatabaseFunction", "delete_workspace_gateway_policies", map[string]any{"p_workspace": "test-workspace-1"}, nil).Return(nil).Once()
				s.On("DeleteWorkspace", workspaceIDStr).Return(assert.AnError).Once()
			},
			wantErr: true,
		},
		{
			name:  "Deleting (Phase=DELETED) -> Already Deleted (DB delete returns NotFound)",
			input: testWorkspaceWithDeletionTimestamp(workspaceID, v1.WorkspacePhaseDELETED),
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("CallDatabaseFunction", "delete_workspace_gateway_policies", map[string]any{"p_workspace": "test-workspace-1"}, nil).Return(nil).Once()
				s.On("DeleteWorkspace", workspaceIDStr).Return(storage.ErrResourceNotFound).Once()
			},
			wantErr: false, // ErrResourceNotFound during delete is not an error for the controller
		},
		{
			name:  "Deleting (Phase=CREATED) -> Set Phase=DELETED (Update success)",
			input: testWorkspaceWithDeletionTimestamp(workspaceID, v1.WorkspacePhaseCREATED),
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("ListEngine", mock.Anything).Return(nil, nil)
				// Teardown also removes the model registries the control plane
				// provisioned into this workspace.
				s.On("ListModelRegistry", mock.Anything).Return(nil, nil)
				s.On("ListBenchmark", mock.Anything).Return(nil, nil)
				s.On("ListJob", mock.Anything).Return(nil, nil)
				s.On("ListDataset", mock.Anything).Return(nil, nil)
				s.On("UpdateWorkspace", workspaceIDStr, mock.MatchedBy(func(r *v1.Workspace) bool {
					return r.Status != nil && r.Status.Phase == v1.WorkspacePhaseDELETED && r.Status.ErrorMessage == ""
				})).Return(nil).Once()
			},
			wantErr: false,
		},
		{
			name:  "Deleting (Phase=PENDING) -> Set Phase=DELETED (Update failed)",
			input: testWorkspaceWithDeletionTimestamp(workspaceID, v1.WorkspacePhasePENDING),
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("ListEngine", mock.Anything).Return(nil, nil)
				// Teardown also removes the model registries the control plane
				// provisioned into this workspace.
				s.On("ListModelRegistry", mock.Anything).Return(nil, nil)
				s.On("ListBenchmark", mock.Anything).Return(nil, nil)
				s.On("ListJob", mock.Anything).Return(nil, nil)
				s.On("ListDataset", mock.Anything).Return(nil, nil)
				s.On("UpdateWorkspace", workspaceIDStr, mock.MatchedBy(func(r *v1.Workspace) bool {
					return r.Status != nil && r.Status.Phase == v1.WorkspacePhaseDELETED
				})).Return(assert.AnError).Once()
			},
			wantErr: true,
		},
		{
			name:  "Deleting (No Status) -> Set Phase=DELETED (Update success)",
			input: testWorkspaceWithDeletionTimestamp(workspaceID, ""), // No initial status
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("ListEngine", mock.Anything).Return(nil, nil)
				// Teardown also removes the model registries the control plane
				// provisioned into this workspace.
				s.On("ListModelRegistry", mock.Anything).Return(nil, nil)
				s.On("ListBenchmark", mock.Anything).Return(nil, nil)
				s.On("ListJob", mock.Anything).Return(nil, nil)
				s.On("ListDataset", mock.Anything).Return(nil, nil)
				s.On("UpdateWorkspace", workspaceIDStr, mock.MatchedBy(func(r *v1.Workspace) bool {
					return r.Status != nil && r.Status.Phase == v1.WorkspacePhaseDELETED && r.Status.ErrorMessage == ""
				})).Return(nil).Once()
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockStorage := &storagemocks.MockStorage{}
			tt.mockSetup(mockStorage)
			c := newTestWorkspaceController(mockStorage, nil)

			err := c.sync(tt.input) // Test sync directly.

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			mockStorage.AssertExpectations(t)
		})
	}
}

func TestWorkspaceController_Sync_CreateOrUpdate(t *testing.T) {
	workspaceID := 1
	workspaceIDStr := strconv.Itoa(workspaceID)

	testEngines := []*v1.Engine{{
		Metadata: &v1.Metadata{
			Name: "test-engine",
		},
		Spec: &v1.EngineSpec{},
	}}

	tests := []struct {
		name      string
		input     *v1.Workspace
		engines   []*v1.Engine
		mockSetup func(*storagemocks.MockStorage)
		wantErr   bool
	}{
		{
			name:    "No Status -> Set Phase=CREATED (Update success)",
			input:   testWorkspace(workspaceID, ""),
			engines: nil,
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("UpdateWorkspace", workspaceIDStr, mock.MatchedBy(func(r *v1.Workspace) bool {
					return r.Status != nil && r.Status.Phase == v1.WorkspacePhaseCREATED && r.Status.ErrorMessage == ""
				})).Return(nil).Once()
			},
			wantErr: false,
		},
		{
			name:    "Phase=PENDING -> Set Phase=CREATED (Update success)",
			input:   testWorkspace(workspaceID, v1.WorkspacePhasePENDING),
			engines: nil,
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("UpdateWorkspace", workspaceIDStr, mock.MatchedBy(func(r *v1.Workspace) bool {
					return r.Status != nil && r.Status.Phase == v1.WorkspacePhaseCREATED && r.Status.ErrorMessage == ""
				})).Return(nil).Once()
			},
			wantErr: false,
		},
		{
			name:    "Phase=PENDING -> Set Phase=CREATED (Update failed)",
			input:   testWorkspace(workspaceID, v1.WorkspacePhasePENDING),
			engines: nil,
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("UpdateWorkspace", workspaceIDStr, mock.MatchedBy(func(r *v1.Workspace) bool {
					return r.Status != nil && r.Status.Phase == v1.WorkspacePhaseCREATED
				})).Return(assert.AnError).Once()
			},
			wantErr: true,
		},
		{
			name:    "Phase=CREATED -> Create missing built-in engine",
			input:   testWorkspace(workspaceID, v1.WorkspacePhaseCREATED),
			engines: testEngines,
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("ListEngine", mock.Anything).Return(nil, nil)
				s.On("CreateEngine", mock.Anything).Return(nil)
			},
			wantErr: false,
		},
		{
			name:    "Phase=DELETED (no deletionTimestamp) -> No Change",
			input:   testWorkspace(workspaceID, v1.WorkspacePhaseDELETED),
			engines: nil,
			mockSetup: func(s *storagemocks.MockStorage) {
				// Expect no calls to UpdateWorkspace or DeleteWorkspace.
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockStorage := &storagemocks.MockStorage{}
			tt.mockSetup(mockStorage)
			c := newTestWorkspaceController(mockStorage, tt.engines)

			err := c.sync(tt.input) // Test sync directly.

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			mockStorage.AssertExpectations(t)
		})
	}
}

func TestWorkspaceController_DisabledBuiltinEnginesStillSyncsDatasets(t *testing.T) {
	store := storagemocks.NewMockStorage(t)
	c, err := NewWorkspaceController(&WorkspaceControllerOption{
		Storage:               store,
		DisableBuiltinEngines: true,
		BuiltinEngines: func() ([]*v1.Engine, error) {
			t.Fatal("disabled engine sync must skip loading built-in definitions")
			return nil, nil
		},
		BuiltinDatasets: func() ([]builtin.Dataset, error) {
			return []builtin.Dataset{{Name: "sample"}}, nil
		},
	})
	assert.NoError(t, err)

	workspace := testWorkspace(1, v1.WorkspacePhaseCREATED)
	store.On("ListDataset", mock.Anything).Return(nil, nil).Once()
	store.On("CreateDataset", mock.MatchedBy(func(d *v1.Dataset) bool {
		return d.Metadata.Workspace == workspace.Metadata.Name && d.Metadata.Name == "sample"
	})).Return(nil).Once()

	assert.NoError(t, c.Reconcile(workspace))
}

// --- Test for Reconcile ---

func TestWorkspaceController_Reconcile(t *testing.T) {
	workspaceID := 1
	failedWorkspaceID := 2
	workspaceIDStr := strconv.Itoa(workspaceID)
	// mockSyncHandler provides a controllable sync function for Reconcile tests.
	mockSyncHandler := func(obj *v1.Workspace) error {
		// Check for a condition to simulate failure.
		if obj != nil && obj.ID == failedWorkspaceID {
			return errors.New("mock sync failed")
		}
		// Simulate successful sync.
		return nil
	}

	testEngines := []*v1.Engine{{
		Metadata: &v1.Metadata{
			Name: "test-engine",
		},
		Spec: &v1.EngineSpec{},
	}}

	tests := []struct {
		name          string
		inputKey      interface{}
		engines       []*v1.Engine
		mockSetup     func(*storagemocks.MockStorage)
		useMockSync   bool  // Flag to indicate if the mock syncHandler should be used.
		expectedError error // Expected contained error string for specific checks.
		wantErr       bool
	}{
		{
			name:     "Reconcile success (real sync, no status change)", // Test scenario using default sync handler.
			inputKey: testWorkspace(workspaceID, v1.WorkspacePhaseCREATED),
			engines:  testEngines,
			mockSetup: func(s *storagemocks.MockStorage) {
				s.On("ListEngine", mock.Anything).Return(nil, nil)
				s.On("CreateEngine", mock.Anything).Return(nil)
			},
			useMockSync: false, // Use the default c.sync via syncHandler.
			wantErr:     false,
		},
		{
			name:     "Reconcile success (real sync, status updated)", // Test scenario using default sync handler.
			inputKey: testWorkspace(workspaceID, v1.WorkspacePhasePENDING),
			engines:  nil,
			mockSetup: func(s *storagemocks.MockStorage) {
				// The real 'sync' method expects UpdateWorkspace to be called.
				s.On("UpdateWorkspace", workspaceIDStr, mock.MatchedBy(func(r *v1.Workspace) bool {
					return r.Status != nil && r.Status.Phase == v1.WorkspacePhaseCREATED
				})).Return(nil).Once()
			},
			useMockSync: false, // Use the default c.sync via syncHandler.
			wantErr:     false,
		},
		{
			name:     "Reconcile success (mock sync)", // Test Reconcile isolation using mock handler.
			inputKey: testWorkspace(workspaceID, v1.WorkspacePhaseCREATED),
			engines:  nil,
			mockSetup: func(s *storagemocks.MockStorage) {
			},
			useMockSync: true, // Override with mockSyncHandler.
			wantErr:     false,
		},
		{
			name:     "Invalid key type",
			inputKey: "not-an-obj",
			engines:  nil,
			mockSetup: func(s *storagemocks.MockStorage) {
				// No storage calls expected.
			},
			useMockSync:   false, // Fails before sync handler.
			wantErr:       true,
			expectedError: errors.New("failed to assert obj to *v1.Workspace"),
		},
		{
			name:     "Sync handler returns error (mock sync)",
			inputKey: testWorkspace(failedWorkspaceID, v1.WorkspacePhaseCREATED),
			engines:  nil,
			mockSetup: func(s *storagemocks.MockStorage) {
			},
			useMockSync: true, // Use the mock handler.
			wantErr:     true, // Expect error from mock sync handler to be propagated.
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockStorage := &storagemocks.MockStorage{}
			if tt.mockSetup != nil {
				tt.mockSetup(mockStorage)
			}

			// Create controller using the helper.
			c := newTestWorkspaceController(mockStorage, tt.engines)

			// Override syncHandler if the test case requires the mock.
			if tt.useMockSync {
				c.syncHandler = mockSyncHandler
			}

			// Directly call the Reconcile method.
			err := c.Reconcile(tt.inputKey)

			// Assertions.
			if tt.wantErr {
				assert.Error(t, err)
				if tt.expectedError != nil {
					// Use Contains for checking wrapped errors, Is for specific errors.
					if errors.Is(tt.expectedError, storage.ErrResourceNotFound) {
						assert.ErrorIs(t, err, tt.expectedError)
					} else {
						assert.Contains(t, err.Error(), tt.expectedError.Error())
					}
				}
			} else {
				assert.NoError(t, err)
			}
			// Verify mock expectations.
			mockStorage.AssertExpectations(t)
		})
	}
}

func TestWorkspaceControllerSoftDeletesBenchmarks(t *testing.T) {
	store := storagemocks.NewMockStorage(t)
	c := newTestWorkspaceController(store, nil)

	store.On("ListBenchmark", mock.Anything).Return([]v1.Benchmark{
		{ID: 1, Metadata: &v1.Metadata{Name: "running"}, Status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseRUNNING}},
		{ID: 2, Metadata: &v1.Metadata{Name: "finished"}, Status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseSUCCEEDED}},
		{ID: 3, Metadata: &v1.Metadata{Name: "deleted", DeletionTimestamp: "2026-12-22T00:00:00Z"}},
	}, nil)

	for _, id := range []string{"1", "2"} {
		store.On("UpdateBenchmark", id, mock.MatchedBy(func(b *v1.Benchmark) bool {
			return b.Metadata.DeletionTimestamp != "" && b.Metadata.Name != "" && b.Spec == nil && b.Status == nil
		})).Return(nil).Once()
	}

	assert.NoError(t, c.softDeleteBenchmarks(testWorkspace(1, v1.WorkspacePhaseCREATED)))
}
