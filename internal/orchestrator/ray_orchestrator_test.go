package orchestrator

import (
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.openly.dev/pointy"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	acceleratormocks "github.com/neutree-ai/neutree/internal/accelerator/mocks"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
	"github.com/neutree-ai/neutree/internal/model_registry"
	modelregistrymocks "github.com/neutree-ai/neutree/internal/model_registry/mocks"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
	dashboardmocks "github.com/neutree-ai/neutree/internal/ray/dashboard/mocks"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/accelerator"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func intPtr(i int) *int { return &i }

func stringPtr(v string) *string { return &v }

// customRayResourceConverter models accelerators that schedule through Ray
// custom resources instead of Ray's built-in num_gpus field.
type customRayResourceConverter struct{}

func (customRayResourceConverter) ConvertToRay(accelerator.ConvertInput) (*v1.RayResourceSpec, error) {
	return &v1.RayResourceSpec{
		Resources: map[string]float64{"custom_accelerator": 2},
	}, nil
}

func (customRayResourceConverter) ConvertToKubernetes(accelerator.ConvertInput) (*v1.KubernetesResourceSpec, error) {
	return &v1.KubernetesResourceSpec{}, nil
}

func endpointModelHashForTest(t *testing.T, endpoint *v1.Endpoint) string {
	t.Helper()

	hash, err := util.ComputeEndpointModelHash(endpoint)
	require.NoError(t, err)

	return hash
}

func newTestRayOrchestratorCtx(s *storagemocks.MockStorage, dashboardService *dashboardmocks.MockDashboardService, endpoint *v1.Endpoint, acceleratorMgr *acceleratormocks.MockManager) (*RayOrchestrator, *OrchestratorContext) {
	acceleratorType := string(v1.AcceleratorTypeNVIDIAGPU)

	cluster := &v1.Cluster{
		Metadata: &v1.Metadata{Name: "test-cluster"},
		Spec: &v1.ClusterSpec{
			Type: v1.SSHClusterType,
		},
		Status: &v1.ClusterStatus{
			DashboardURL:    "http://127.0.0.1:8265",
			Phase:           v1.ClusterPhaseRunning,
			AcceleratorType: &acceleratorType,
		},
	}

	engine := &v1.Engine{
		Metadata: &v1.Metadata{Name: "vllm"},
		Spec: &v1.EngineSpec{
			Versions: []*v1.EngineVersion{{
				Version: "0.5.0",
				Images: map[string]*v1.EngineImage{
					"nvidia_gpu": {ImageName: "neutree/engine-vllm", Tag: "v0.5.0-ray2.53.0"},
				},
			}},
		},
		Status: &v1.EngineStatus{Phase: v1.EnginePhaseCreated},
	}
	modelRegistry := &v1.ModelRegistry{
		Metadata: &v1.Metadata{Name: "test-registry"},
		Spec: &v1.ModelRegistrySpec{
			Type: v1.HuggingFaceModelRegistryType,
			Url:  "https://huggingface.co",
		},
		Status: &v1.ModelRegistryStatus{Phase: v1.ModelRegistryPhaseCONNECTED},
	}

	o := &RayOrchestrator{
		cluster:        cluster,
		storage:        s,
		acceleratorMgr: acceleratorMgr,
	}

	ctx := &OrchestratorContext{
		Cluster:       cluster,
		Engine:        engine,
		ModelRegistry: modelRegistry,
		Endpoint:      endpoint,
		rayService:    dashboardService,
		logger:        klog.LoggerWithValues(klog.Background(), "endpoint", endpoint.Metadata.WorkspaceName()),
	}

	return o, ctx

}

func TestRayOrchestrator_ApplicationNamingConsistency(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{
			Workspace: "production",
			Name:      "chat-model",
		},
		Spec: &v1.EndpointSpec{
			Cluster: "test-cluster",
			Engine: &v1.EndpointEngineSpec{
				Engine:  "vllm",
				Version: "0.5.0",
			},
			Model: &v1.ModelSpec{
				Registry: "test-registry",
				Name:     "test-model",
			},
			Resources: &v1.ResourceSpec{
				CPU:         pointy.String("1.0"),
				GPU:         pointy.String("1.0"),
				Accelerator: make(map[string]string),
			},
			Replicas: v1.ReplicaSpec{
				Num: pointy.Int(1),
			},
			DeploymentOptions: map[string]interface{}{},
			Variables:         map[string]interface{}{},
		},
	}

	expectedAppName := EndpointToServeApplicationName(endpoint)
	assert.Equal(t, "production_chat-model", expectedAppName)

	tests := []struct {
		name        string
		setupMock   func(*dashboardmocks.MockDashboardService, *storagemocks.MockStorage)
		testFunc    func(o *RayOrchestrator, ctx *OrchestratorContext) error
		expectError bool
	}{
		{
			name: "CreateEndpoint uses consistent app name",
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService, mockStorage *storagemocks.MockStorage) {

				// Mock dashboard service
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{},
				}, nil)
				mockDashboard.On("UpdateServeApplications", mock.MatchedBy(func(req dashboard.RayServeApplicationsRequest) bool {
					// Verify that the application name is consistent
					for _, app := range req.Applications {
						if app.Name == expectedAppName {
							return true
						}
					}
					return false
				})).Return(nil)
			},
			testFunc: func(o *RayOrchestrator, ctx *OrchestratorContext) error {
				err := o.createOrUpdate(ctx)
				return err
			},
			expectError: false,
		},
		{
			name: "DeleteEndpoint uses consistent app name",
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService, mockStorage *storagemocks.MockStorage) {
				// Mock dashboard service with existing application
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						expectedAppName: {
							Status: "RUNNING",
							DeployedAppConfig: &dashboard.RayServeApplication{
								Name: expectedAppName,
							},
						},
						"other_app": {
							Status: "RUNNING",
							DeployedAppConfig: &dashboard.RayServeApplication{
								Name: "other_app",
							},
						},
					},
				}, nil)
				// Verify that the deleted application is removed from the list
				mockDashboard.On("UpdateServeApplications", mock.MatchedBy(func(req dashboard.RayServeApplicationsRequest) bool {
					// Ensure the expected app name is not in the updated list
					for _, app := range req.Applications {
						if app.Name == expectedAppName {
							return false
						}
					}
					return true
				})).Return(nil)
			},
			testFunc: func(o *RayOrchestrator, ctx *OrchestratorContext) error {
				err := o.deleteEndpoint(ctx)
				return err
			},
			expectError: false,
		},
		{
			name: "GetEndpointStatus uses consistent app name",
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService, mockStorage *storagemocks.MockStorage) {
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						expectedAppName: {
							Status:  "RUNNING",
							Message: "Application is healthy",
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {
							Status: dashboard.ProxyStatusHealthy,
						},
					},
				}, nil)
			},
			testFunc: func(o *RayOrchestrator, ctx *OrchestratorContext) error {
				status, err := o.GetEndpointStatus(endpoint)
				if err != nil {
					return err
				}
				assert.Equal(t, v1.EndpointPhaseRUNNING, status.Phase)
				return nil
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockDashboard := dashboardmocks.NewMockDashboardService(t)
			mockStorage := storagemocks.NewMockStorage(t)

			if tt.setupMock != nil {
				tt.setupMock(mockDashboard, mockStorage)
			}
			mockStorage.On("ListStaticNode", mock.Anything).Return([]v1.StaticNode{}, nil).Maybe()

			dashboard.NewDashboardService = func(dashboardUrl string) dashboard.DashboardService {
				return mockDashboard
			}

			mockAcceleratorMgr := acceleratormocks.NewMockManager(t)
			mockAcceleratorMgr.EXPECT().GetEngineContainerRunOptions(mock.Anything).Return([]string{"--runtime=nvidia", "--gpus all"}, nil).Maybe()
			mockAcceleratorMgr.EXPECT().GetAllConverters().Return(map[string]plugin.ResourceConverter{}).Maybe()
			mockAcceleratorMgr.EXPECT().GetAllParsers().Return(map[string]resourceparser.ResourceParser{}).Maybe()

			o, ctx := newTestRayOrchestratorCtx(mockStorage, mockDashboard, endpoint, mockAcceleratorMgr)

			err := tt.testFunc(o, ctx)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			mockDashboard.AssertExpectations(t)
			mockStorage.AssertExpectations(t)
		})
	}
}

func TestServeActorStatesIncludesAllocatedTransitions(t *testing.T) {
	app := dashboard.RayServeApplicationStatus{Deployments: map[string]dashboard.Deployment{
		"Backend": {Replicas: []dashboard.Replica{
			{State: "STARTING"},
			{ActorID: "new", State: "STARTING"},
			{ActorID: "old", State: "STOPPING"},
		}},
	}}
	require.Equal(t, map[string]string{"new": "STARTING", "old": "STOPPING"}, serveActorStates(app))
}

func TestRayOrchestratorGetEndpointStatusBuildsEndpointResources(t *testing.T) {
	deviceOrder := 2
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{
			Workspace: "production",
			Name:      "chat-model",
		},
		Spec: &v1.EndpointSpec{
			Engine: &v1.EndpointEngineSpec{
				Engine: v1.EngineNameVLLM,
			},
			Model: &v1.ModelSpec{
				Registry: "test-registry",
				Name:     "test-model",
				Version:  "v1",
			},
			Resources: &v1.ResourceSpec{
				Accelerator: map[string]string{
					v1.AcceleratorProductKey: "NVIDIA-L20",
				},
			},
			Replicas: v1.ReplicaSpec{Num: pointy.Int(1)},
		},
	}

	mockDashboard := dashboardmocks.NewMockDashboardService(t)
	mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
		Applications: map[string]dashboard.RayServeApplicationStatus{
			EndpointToServeApplicationName(endpoint): {
				Status: dashboard.ApplicationStatusRunning,
				Deployments: map[string]dashboard.Deployment{
					"BACKEND": {
						Name: "BACKEND",
						Replicas: []dashboard.Replica{
							{
								ActorID:   "actor-1",
								ReplicaID: "replica-a",
								State:     dashboard.ApplicationStatusRunning,
							},
						},
					},
				},
			},
		},
		Proxies: map[string]dashboard.ProxyStatus{
			"proxy-actor": {
				Status: dashboard.ProxyStatusHealthy,
			},
		},
	}, nil)
	mockDashboard.On("GetActorLogHead", mock.Anything, "actor-1", "out", mock.Anything).
		Return("Model loading took 10.5 GiB\n", nil).Once()
	mockDashboard.On("GetActorLogHead", mock.Anything, "actor-1", "err", mock.Anything).
		Return("Available KV cache memory: 4.25 GiB\n", nil).Once()

	mockDashboard.On("ListActors", []dashboard.ActorFilter{{Key: "actor_id", Predicate: "=", Value: "actor-1"}}, true, 1).
		Return(&dashboard.ActorsResponse{Result: true, Data: dashboard.ActorsResponseData{Result: dashboard.ActorsListResult{
			Total: 1, NumAfterTruncation: 1, NumFiltered: 1,
			Result: []dashboard.Actor{{ActorID: "actor-1", State: "ALIVE", Name: "SERVE_REPLICA::production_chat-model#BACKEND#replica-a", ClassName: "ServeReplica:production_chat-model:BACKEND", NodeID: "ray-node", RequiredResources: map[string]float64{"CPU": 2, "memory": 4 * 1024 * 1024 * 1024, "GPU": 1}}},
		}}}, nil).Once()

	mockDashboard.On("ListNodes").Return([]v1.NodeSummary{{IP: "10.0.0.1", Raylet: v1.Raylet{NodeID: "ray-node", State: v1.AliveNodeState}}}, nil).Once()

	mockStorage := storagemocks.NewMockStorage(t)
	mockStorage.On("ListStaticNode", mock.Anything).Return([]v1.StaticNode{
		{
			Metadata: &v1.Metadata{Name: "head-0", Workspace: "production"},
			Spec: &v1.StaticNodeSpec{
				Cluster: "test-cluster",
				IP:      "10.0.0.1",
			},
			Status: &v1.StaticNodeStatus{
				Allocations: []v1.StaticNodeAllocationStatus{
					{
						Workspace: "production",
						Endpoint:  "chat-model",
						ReplicaID: "replica-a",
						RuntimeID: "actor-1",
						Devices: []v1.DeviceAllocation{
							{
								UUID:          "GPU-abc",
								Product:       "raw-device-product",
								MemoryMiB:     49152,
								UsedMemoryMiB: 2048,
								CoreUnits:     100,
							},
						},
					},
				},
			},
		},
	}, nil).Once()

	prevFactory := dashboard.NewDashboardService
	dashboard.NewDashboardService = func(string) dashboard.DashboardService {
		return mockDashboard
	}
	t.Cleanup(func() { dashboard.NewDashboardService = prevFactory })

	o := &RayOrchestrator{
		cluster: &v1.Cluster{
			Metadata: &v1.Metadata{Name: "test-cluster", Workspace: "production"},
			Spec:     &v1.ClusterSpec{Type: v1.SSHClusterType},
			Status: &v1.ClusterStatus{
				DashboardURL: "http://127.0.0.1:8265",
				ResourceInfo: &v1.ClusterResources{
					NodeResources: map[string]*v1.NodeResourceStatus{
						"10.0.0.1": {
							Devices: []*v1.DeviceResource{
								{UUID: "GPU-abc", Order: &deviceOrder},
							},
						},
					},
				},
			},
		},
		storage: mockStorage,
	}

	status, err := o.GetEndpointStatus(endpoint)

	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, v1.EndpointPhaseRUNNING, status.Phase)
	require.NotNil(t, status.Resources)
	require.Len(t, status.Resources.Replicas, 1)
	replica := status.Resources.Replicas[0]
	assert.Equal(t, "replica-a", replica.InstanceID)
	assert.Equal(t, "replica-a", replica.ReplicaID)
	assert.Equal(t, "10.0.0.1", replica.NodeID)
	assert.Equal(t, "actor-1", replica.ContainerID)
	require.NotNil(t, replica.ModelWeightsMiB)
	assert.InDelta(t, 10752.0, *replica.ModelWeightsMiB, 0.01)
	require.NotNil(t, replica.KVCacheCapacityMiB)
	assert.InDelta(t, 4352.0, *replica.KVCacheCapacityMiB, 0.01)
	require.Len(t, replica.Devices, 1)
	assert.Equal(t, "GPU-abc", replica.Devices[0].UUID)
	assert.Equal(t, "NVIDIA-L20", replica.Devices[0].Product)
	assert.Equal(t, "10.0.0.1", replica.Devices[0].NodeID)
	require.NotNil(t, replica.Devices[0].Order)
	assert.Equal(t, 2, *replica.Devices[0].Order)
	require.NotNil(t, status.Resources.Summary)
	assert.Equal(t, int64(49152), status.Resources.Summary.Products["NVIDIA-L20"].MemoryMiB)
	assert.Equal(t, int64(100), status.Resources.Summary.Products["NVIDIA-L20"].CoreUnits)

	mockDashboard.AssertExpectations(t)
	mockStorage.AssertExpectations(t)
}

func TestRayOrchestrator_createOrUpdateEndpoint_ApplicationNameConsistency(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{
			Workspace: "production",
			Name:      "chat-model",
		},
		Spec: &v1.EndpointSpec{
			Cluster: "test-cluster",
			Engine: &v1.EndpointEngineSpec{
				Engine:  "vllm",
				Version: "0.5.0",
			},
			Model: &v1.ModelSpec{
				Registry: "test-registry",
				Name:     "test-model",
			},
			Resources: &v1.ResourceSpec{
				CPU:         pointy.String("1.0"),
				GPU:         pointy.String("1.0"),
				Accelerator: make(map[string]string),
			},
			Replicas: v1.ReplicaSpec{
				Num: pointy.Int(1),
			},
			DeploymentOptions: map[string]interface{}{},
			Variables:         map[string]interface{}{},
		},
	}

	expectedAppName := EndpointToServeApplicationName(endpoint)
	assert.Equal(t, "production_chat-model", expectedAppName)

	tests := []struct {
		name        string
		setupMock   func(*dashboardmocks.MockDashboardService, *storagemocks.MockStorage)
		expectError bool
	}{
		{
			name: "CreateEndpoint with new application",
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService, mockStorage *storagemocks.MockStorage) {
				// Mock dashboard service - no existing applications
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{},
				}, nil)

				// Verify the application name is correct when creating new application
				mockDashboard.On("UpdateServeApplications", mock.MatchedBy(func(req dashboard.RayServeApplicationsRequest) bool {
					if len(req.Applications) != 1 {
						return false
					}
					return req.Applications[0].Name == expectedAppName
				})).Return(nil)
			},
			expectError: false,
		},
		{
			name: "CreateEndpoint with existing application update",
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService, mockStorage *storagemocks.MockStorage) {
				// Mock dashboard service - existing application with same name but different config
				existingApp := &dashboard.RayServeApplication{
					Name:        expectedAppName,
					RoutePrefix: "/old/prefix",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						expectedAppName: {
							Status:            "RUNNING",
							DeployedAppConfig: existingApp,
						},
					},
				}, nil)

				// Verify the application name remains consistent when updating
				mockDashboard.On("UpdateServeApplications", mock.MatchedBy(func(req dashboard.RayServeApplicationsRequest) bool {
					if len(req.Applications) != 1 {
						return false
					}
					return req.Applications[0].Name == expectedAppName
				})).Return(nil)
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockDashboard := dashboardmocks.NewMockDashboardService(t)
			mockStorage := storagemocks.NewMockStorage(t)

			if tt.setupMock != nil {
				tt.setupMock(mockDashboard, mockStorage)
			}

			mockAcceleratorMgr := acceleratormocks.NewMockManager(t)
			mockAcceleratorMgr.EXPECT().GetEngineContainerRunOptions(mock.Anything).Return([]string{"--runtime=nvidia", "--gpus all"}, nil).Maybe()
			mockAcceleratorMgr.EXPECT().GetAllConverters().Return(map[string]plugin.ResourceConverter{}).Maybe()
			mockAcceleratorMgr.EXPECT().GetAllParsers().Return(map[string]resourceparser.ResourceParser{}).Maybe()

			o, ctx := newTestRayOrchestratorCtx(mockStorage, mockDashboard, endpoint, mockAcceleratorMgr)

			err := o.createOrUpdate(ctx)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			mockDashboard.AssertExpectations(t)
			mockStorage.AssertExpectations(t)
		})
	}
}

func TestRayOrchestrator_deleteEndpoint(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{
			Workspace: "production",
			Name:      "chat-model",
		},
		Spec: &v1.EndpointSpec{
			Cluster: "test-cluster",
			Engine: &v1.EndpointEngineSpec{
				Engine:  "vllm",
				Version: "0.5.0",
			},
			Model: &v1.ModelSpec{
				Registry: "test-registry",
				Name:     "test-model",
			},
			Resources: &v1.ResourceSpec{
				CPU:         pointy.String("1.0"),
				GPU:         pointy.String("1.0"),
				Accelerator: make(map[string]string),
			},
			Replicas: v1.ReplicaSpec{
				Num: pointy.Int(0),
			},
			DeploymentOptions: map[string]interface{}{},
			Variables:         map[string]interface{}{},
		},
	}

	tests := []struct {
		name        string
		setupMock   func(*dashboardmocks.MockDashboardService, *storagemocks.MockStorage)
		expectError bool
	}{
		{
			name: "deleteEndpoint with no existing application",
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService, mockStorage *storagemocks.MockStorage) {
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{},
				}, nil)
			},
			expectError: false,
		},
		{
			name: "deleteEndpoint with existing application",
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService, mockStorage *storagemocks.MockStorage) {
				appName := EndpointToServeApplicationName(endpoint)
				// Mock dashboard service - existing application with same name but different config
				existingApp := &dashboard.RayServeApplication{
					Name:        appName,
					RoutePrefix: "/old/prefix",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						appName: {
							Status:            "RUNNING",
							DeployedAppConfig: existingApp,
						},
					},
				}, nil)
				// Verify the application name remains consistent when updating
				mockDashboard.On("UpdateServeApplications", mock.MatchedBy(func(req dashboard.RayServeApplicationsRequest) bool {
					return len(req.Applications) == 0
				})).Return(nil)
			},
			expectError: false,
		},
		{
			name: "UpdateServeApplications should ignore the application which deployedConfig is nil",
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService, mockStorage *storagemocks.MockStorage) {
				appName := EndpointToServeApplicationName(endpoint)
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						appName: {
							Status: "RUNNING",
						},
						"test": {
							Status: "DELETING",
						},
					},
				}, nil)
				mockDashboard.On("UpdateServeApplications", mock.MatchedBy(func(req dashboard.RayServeApplicationsRequest) bool {
					return len(req.Applications) == 0
				})).Return(nil)
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockDashboard := dashboardmocks.NewMockDashboardService(t)
			mockStorage := storagemocks.NewMockStorage(t)

			if tt.setupMock != nil {
				tt.setupMock(mockDashboard, mockStorage)
			}

			mockAcceleratorMgr := acceleratormocks.NewMockManager(t)
			mockAcceleratorMgr.EXPECT().GetEngineContainerRunOptions(mock.Anything).Return([]string{"--runtime=nvidia", "--gpus all"}, nil).Maybe()
			mockAcceleratorMgr.EXPECT().GetAllConverters().Return(map[string]plugin.ResourceConverter{}).Maybe()
			mockAcceleratorMgr.EXPECT().GetAllParsers().Return(map[string]resourceparser.ResourceParser{}).Maybe()

			o, ctx := newTestRayOrchestratorCtx(mockStorage, mockDashboard, endpoint, mockAcceleratorMgr)

			err := o.deleteEndpoint(ctx)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			mockDashboard.AssertExpectations(t)
			mockStorage.AssertExpectations(t)
		})
	}
}

func TestEndpointToServeApplicationName(t *testing.T) {
	tests := []struct {
		name     string
		endpoint *v1.Endpoint
		expected string
	}{
		{
			name: "basic endpoint with workspace and name",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "production",
					Name:      "chat-model",
				},
			},
			expected: "production_chat-model",
		},
		{
			name: "default workspace",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "test-endpoint",
				},
			},
			expected: "default_test-endpoint",
		},
		{
			name: "workspace with special characters",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "dev-test",
					Name:      "model-v1",
				},
			},
			expected: "dev-test_model-v1",
		},
		{
			name: "empty workspace",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "",
					Name:      "endpoint",
				},
			},
			expected: "_endpoint",
		},
		{
			name: "empty name",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "workspace",
					Name:      "",
				},
			},
			expected: "workspace_",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := EndpointToServeApplicationName(tt.endpoint)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestEndpointToApplication_ApplicationNameConsistency(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{
			Workspace: "production",
			Name:      "chat-model",
		},
		Spec: &v1.EndpointSpec{
			Engine: &v1.EndpointEngineSpec{
				Engine:  "vllm",
				Version: "0.5.0",
			},
			Resources: &v1.ResourceSpec{
				Accelerator: map[string]string{},
			},
			DeploymentOptions: map[string]interface{}{},
			Model: &v1.ModelSpec{
				Name: "test-model",
			},
		},
	}

	modelRegistry := &v1.ModelRegistry{
		Spec: &v1.ModelRegistrySpec{
			Type: v1.HuggingFaceModelRegistryType,
		},
	}

	deployedCluster := &v1.Cluster{}

	mgr := &acceleratormocks.MockManager{}

	app, err := EndpointToApplication(endpoint, deployedCluster, modelRegistry, nil, nil, mgr)
	assert.NoError(t, err)
	// Verify that the application name matches the naming function
	expectedName := EndpointToServeApplicationName(endpoint)
	assert.Equal(t, expectedName, app.Name)
	assert.Equal(t, "production_chat-model", app.Name)
}

func TestEndpointToApplication_NilDeploymentOptions(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{
			Workspace: "production",
			Name:      "chat-model",
		},
		Spec: &v1.EndpointSpec{
			Engine: &v1.EndpointEngineSpec{
				Engine:  "vllm",
				Version: "0.5.0",
			},
			Resources: &v1.ResourceSpec{
				Accelerator: map[string]string{},
			},
			Replicas: v1.ReplicaSpec{
				Num: pointy.Int(1),
			},
			DeploymentOptions: nil,
			Model: &v1.ModelSpec{
				Name: "test-model",
			},
		},
	}

	modelRegistry := &v1.ModelRegistry{
		Spec: &v1.ModelRegistrySpec{
			Type: v1.HuggingFaceModelRegistryType,
		},
	}

	deployedCluster := &v1.Cluster{}
	mgr := &acceleratormocks.MockManager{}

	app, err := EndpointToApplication(endpoint, deployedCluster, modelRegistry, nil, nil, mgr)
	assert.NoError(t, err)
	assert.Equal(t, "production_chat-model", app.Name)

	// Verify deployment_options was populated correctly despite nil input
	deploymentOptions, ok := app.Args["deployment_options"].(map[string]interface{})
	assert.True(t, ok)
	assert.NotNil(t, deploymentOptions["backend"])
	assert.NotNil(t, deploymentOptions["controller"])
}

func TestEndpointToApplication_RouteConsistency(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{
			Workspace: "production",
			Name:      "chat-model",
		},
		Spec: &v1.EndpointSpec{
			Engine: &v1.EndpointEngineSpec{
				Engine:  "vllm",
				Version: "0.5.0",
			},
			Resources: &v1.ResourceSpec{
				Accelerator: map[string]string{},
			},
			DeploymentOptions: map[string]interface{}{},
			Model: &v1.ModelSpec{
				Name: "test-model",
			},
		},
	}

	modelRegistry := &v1.ModelRegistry{
		Spec: &v1.ModelRegistrySpec{
			Type: v1.HuggingFaceModelRegistryType,
		},
	}

	app, err := EndpointToApplication(endpoint, &v1.Cluster{}, modelRegistry, nil, nil, nil)
	assert.NoError(t, err)

	// Verify that the route prefix includes workspace
	assert.Equal(t, "/production/chat-model", app.RoutePrefix)
}

func TestEndpointToApplication_ImportPathStripsVariantSuffix(t *testing.T) {
	tests := []struct {
		name               string
		engineVersion      string
		expectedImportPath string
	}{
		{
			name:               "plain version",
			engineVersion:      "v0.24.0",
			expectedImportPath: "serve.vllm.v0_24_0.app:app_builder",
		},
		{
			name:               "new plain version",
			engineVersion:      "v0.32.0",
			expectedImportPath: "serve.vllm.v0_32_0.app:app_builder",
		},
		{
			name:               "cuda variant stripped",
			engineVersion:      "v0.24.0-cu130",
			expectedImportPath: "serve.vllm.v0_24_0.app:app_builder",
		},
		{
			name:               "rocm variant stripped",
			engineVersion:      "v0.24.0-rocm60",
			expectedImportPath: "serve.vllm.v0_24_0.app:app_builder",
		},
		{
			name:               "non-semver version used as-is",
			engineVersion:      "gemma4",
			expectedImportPath: "serve.vllm.gemma4.app:app_builder",
		},
		{
			name:               "non-semver hyphenated version sanitized",
			engineVersion:      "gemma-4",
			expectedImportPath: "serve.vllm.gemma_4.app:app_builder",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "ws",
					Name:      "ep",
				},
				Spec: &v1.EndpointSpec{
					Engine: &v1.EndpointEngineSpec{
						Engine:  "vllm",
						Version: tt.engineVersion,
					},
					Resources: &v1.ResourceSpec{
						Accelerator: map[string]string{},
					},
					DeploymentOptions: map[string]interface{}{},
					Model: &v1.ModelSpec{
						Name: "test-model",
					},
				},
			}

			modelRegistry := &v1.ModelRegistry{
				Spec: &v1.ModelRegistrySpec{
					Type: v1.HuggingFaceModelRegistryType,
				},
			}

			app, err := EndpointToApplication(endpoint, &v1.Cluster{}, modelRegistry, nil, nil, nil)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedImportPath, app.ImportPath)
		})
	}
}

func TestEndpointToApplication_SchedulerAliasRoundrobinToPow2(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{
			Name:      "ep",
			Workspace: "ws",
		},
		Spec: &v1.EndpointSpec{
			Engine: &v1.EndpointEngineSpec{
				Engine:  "vllm",
				Version: "v0.8.5",
			},
			Model: &v1.ModelSpec{
				Name:    "m",
				Version: "v1",
				Task:    "text-generation",
			},
			Resources: &v1.ResourceSpec{},
			Replicas:  v1.ReplicaSpec{Num: intPtr(1)},
			DeploymentOptions: map[string]interface{}{
				"scheduler": map[string]interface{}{
					"type": "roundrobin",
				},
			},
			Env: map[string]string{},
		},
	}

	cluster := &v1.Cluster{}
	modelRegistry := &v1.ModelRegistry{
		Spec: &v1.ModelRegistrySpec{
			Type: v1.BentoMLModelRegistryType,
			Url:  "",
		},
	}

	app, err := EndpointToApplication(endpoint, cluster, modelRegistry, nil, nil, nil)
	assert.NoError(t, err)

	deploymentOptions := app.Args["deployment_options"].(map[string]interface{})
	scheduler := deploymentOptions["scheduler"].(map[string]interface{})
	assert.Equal(t, "pow2", scheduler["type"])
}

func TestEndpointToApplication_ResourceNameNormalization(t *testing.T) {
	makeEndpoint := func(product string) *v1.Endpoint {
		gpu := "2"
		ep := &v1.Endpoint{
			Metadata: &v1.Metadata{
				Name:      "ep",
				Workspace: "ws",
			},
			Spec: &v1.EndpointSpec{
				Engine: &v1.EndpointEngineSpec{
					Engine:  "vllm",
					Version: "v0.11.2",
				},
				Model: &v1.ModelSpec{
					Name:    "m",
					Version: "v1",
					Task:    "text-generation",
				},
				Resources: &v1.ResourceSpec{
					GPU: &gpu,
				},
				Replicas:          v1.ReplicaSpec{Num: intPtr(1)},
				DeploymentOptions: map[string]interface{}{},
				Env:               map[string]string{},
			},
		}
		ep.Spec.Resources.SetAcceleratorType(string(v1.AcceleratorTypeNVIDIAGPU))
		ep.Spec.Resources.SetAcceleratorProduct(product)
		return ep
	}

	modelRegistry := &v1.ModelRegistry{
		Spec: &v1.ModelRegistrySpec{
			Type: v1.BentoMLModelRegistryType,
		},
	}

	nvidiaGPU := string(v1.AcceleratorTypeNVIDIAGPU)

	engine := &v1.Engine{
		Metadata: &v1.Metadata{Name: "vllm"},
		Spec: &v1.EngineSpec{
			Versions: []*v1.EngineVersion{
				{
					Version: "v0.11.2",
					Images: map[string]*v1.EngineImage{
						"nvidia_gpu": {ImageName: "neutree/engine-vllm", Tag: "v0.11.2-ray2.53.0"},
					},
				},
			},
		},
	}

	tests := []struct {
		name           string
		product        string
		clusterVersion string
		expectedResKey string
	}{
		{
			name:           "v1.0.1 preserves underscored resource name",
			product:        "NVIDIA_L20",
			clusterVersion: "v1.0.1",
			expectedResKey: "NVIDIA_L20",
		},
		{
			name:           "v1.0.0 preserves underscored resource name",
			product:        "NVIDIA_L20",
			clusterVersion: "v1.0.0",
			expectedResKey: "NVIDIA_L20",
		},
		{
			name:           "v1.0.1 no-op for name without underscore",
			product:        "NVIDIAL20",
			clusterVersion: "v1.0.1",
			expectedResKey: "NVIDIAL20",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := acceleratormocks.NewMockManager(t)
			mgr.EXPECT().GetConverter(nvidiaGPU).
				Return(plugin.NewGPUConverter(), true)
			mgr.EXPECT().GetEngineContainerRunOptions(nvidiaGPU).
				Return([]string{"--runtime=nvidia", "--gpus all"}, nil).Maybe()

			cluster := &v1.Cluster{
				Spec: &v1.ClusterSpec{
					Version: tt.clusterVersion,
				},
				Status: &v1.ClusterStatus{
					AcceleratorType: &nvidiaGPU,
				},
			}

			app, err := EndpointToApplication(makeEndpoint(tt.product), cluster, modelRegistry, engine, nil, mgr)
			assert.NoError(t, err)

			deploymentOptions := app.Args["deployment_options"].(map[string]interface{})
			backend := deploymentOptions["backend"].(map[string]interface{})
			resources := backend["resources"].(map[string]float64)

			_, exists := resources[tt.expectedResKey]
			assert.True(t, exists, "expected resource key %q in resources: %v", tt.expectedResKey, resources)
		})
	}
}

func TestEndpointToApplication_setModelArgs(t *testing.T) {
	tests := []struct {
		name              string
		endpoint          *v1.Endpoint
		modelRegistry     *v1.ModelRegistry
		cluster           *v1.Cluster
		expectedModelArgs map[string]string
		expectedEnvs      map[string]string
		wantErr           bool
	}{
		{
			name: "BentoML modelRegistry - specific version",
			modelRegistry: &v1.ModelRegistry{
				Metadata: &v1.Metadata{
					Name: "bentoml-registry",
				},
				Spec: &v1.ModelRegistrySpec{
					Type: v1.BentoMLModelRegistryType,
					Url:  "nfs://192.168.1.100/bentoml",
				},
			},
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "llama-endpoint",
				},
				Spec: &v1.EndpointSpec{
					Model: &v1.ModelSpec{
						Name:    "llama-2-7b",
						Version: "v1.0",
						File:    "model.safetensors",
						Task:    v1.TextGenerationModelTask,
					},
					Resources:         &v1.ResourceSpec{},
					Engine:            &v1.EndpointEngineSpec{Engine: v1.EngineNameVLLM},
					DeploymentOptions: map[string]interface{}{},
				},
			},
			cluster: &v1.Cluster{},
			expectedModelArgs: map[string]string{
				"registry_type": "bentoml",
				"name":          "llama-2-7b",
				"version":       "v1.0",
				"file":          "model.safetensors",
				"task":          v1.TextGenerationModelTask,
				"serve_name":    "llama-2-7b:v1.0",
				"path":          filepath.Join(v1.DefaultSSHClusterModelCacheMountPath, v1.DefaultModelCacheRelativePath, "llama-2-7b", "v1.0"),
				"registry_path": filepath.Join("/mnt", "default", "llama-endpoint", "models", "llama-2-7b", "v1.0"),
			},
			expectedEnvs: map[string]string{userCodeThreadEnv: "0"},
			wantErr:      false,
		},
		{
			name: "BentoML modelRegistry - specific version - with cluster model cache",
			modelRegistry: &v1.ModelRegistry{
				Metadata: &v1.Metadata{
					Name: "bentoml-registry",
				},
				Spec: &v1.ModelRegistrySpec{
					Type: v1.BentoMLModelRegistryType,
					Url:  "nfs://192.168.1.100/bentoml",
				},
			},
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "llama-endpoint",
				},
				Spec: &v1.EndpointSpec{
					Model: &v1.ModelSpec{
						Name:    "llama-2-7b",
						Version: "v1.0",
						File:    "model.safetensors",
						Task:    v1.TextGenerationModelTask,
					},
					Resources:         &v1.ResourceSpec{},
					Engine:            &v1.EndpointEngineSpec{},
					DeploymentOptions: map[string]interface{}{},
				},
			},
			cluster: &v1.Cluster{
				Spec: &v1.ClusterSpec{
					Config: &v1.ClusterConfig{
						KubernetesConfig: &v1.KubernetesClusterConfig{},
						ModelCaches: []v1.ModelCache{
							{
								Name:     "test-cache",
								HostPath: &corev1.HostPathVolumeSource{},
							},
						},
					},
				},
			},
			expectedModelArgs: map[string]string{
				"registry_type": "bentoml",
				"name":          "llama-2-7b",
				"version":       "v1.0",
				"file":          "model.safetensors",
				"task":          v1.TextGenerationModelTask,
				"serve_name":    "llama-2-7b:v1.0",
				"path":          filepath.Join(v1.DefaultSSHClusterModelCacheMountPath, "test-cache", "llama-2-7b", "v1.0"),
				"registry_path": filepath.Join("/mnt", "default", "llama-endpoint", "models", "llama-2-7b", "v1.0"),
			},
			expectedEnvs: map[string]string{},
			wantErr:      false,
		},
		{
			name: "BentoML modelRegistry - specific version - with cluster multi model cache - only use the first one",
			modelRegistry: &v1.ModelRegistry{
				Metadata: &v1.Metadata{
					Name: "bentoml-registry",
				},
				Spec: &v1.ModelRegistrySpec{
					Type: v1.BentoMLModelRegistryType,
					Url:  "nfs://192.168.1.100/bentoml",
				},
			},
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "llama-endpoint",
				},
				Spec: &v1.EndpointSpec{
					Model: &v1.ModelSpec{
						Name:    "llama-2-7b",
						Version: "v1.0",
						File:    "model.safetensors",
						Task:    v1.TextGenerationModelTask,
					},
					Resources:         &v1.ResourceSpec{},
					Engine:            &v1.EndpointEngineSpec{},
					DeploymentOptions: map[string]interface{}{},
				},
			},
			cluster: &v1.Cluster{
				Spec: &v1.ClusterSpec{
					Config: &v1.ClusterConfig{
						KubernetesConfig: &v1.KubernetesClusterConfig{},
						ModelCaches: []v1.ModelCache{
							{
								Name:     "test-cache-1",
								HostPath: &corev1.HostPathVolumeSource{},
							},
							{
								Name:     "test-cache-2",
								HostPath: &corev1.HostPathVolumeSource{},
							},
						},
					},
				},
			},
			expectedModelArgs: map[string]string{
				"registry_type": "bentoml",
				"name":          "llama-2-7b",
				"version":       "v1.0",
				"file":          "model.safetensors",
				"task":          v1.TextGenerationModelTask,
				"serve_name":    "llama-2-7b:v1.0",
				"path":          filepath.Join(v1.DefaultSSHClusterModelCacheMountPath, "test-cache-1", "llama-2-7b", "v1.0"),
				"registry_path": filepath.Join("/mnt", "default", "llama-endpoint", "models", "llama-2-7b", "v1.0"),
			},
			expectedEnvs: map[string]string{},
			wantErr:      false,
		},
		{
			name: "HuggingFace modelRegistry - specific version",
			modelRegistry: &v1.ModelRegistry{
				Metadata: &v1.Metadata{
					Name: "huggingface-registry",
				},
				Spec: &v1.ModelRegistrySpec{
					Type:        v1.HuggingFaceModelRegistryType,
					Url:         "https://huggingface.co",
					Credentials: "test-token",
				},
			},
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "llama-endpoint",
				},
				Spec: &v1.EndpointSpec{
					Model: &v1.ModelSpec{
						Name:    "llama-2-7b",
						Version: "v1.0",
						File:    "model.safetensors",
						Task:    v1.TextGenerationModelTask,
					},
					Resources:         &v1.ResourceSpec{},
					Engine:            &v1.EndpointEngineSpec{},
					DeploymentOptions: map[string]interface{}{},
				},
			},
			cluster: &v1.Cluster{},
			expectedModelArgs: map[string]string{
				"registry_type": "hugging-face",
				"name":          "llama-2-7b",
				"version":       "v1.0",
				"file":          "model.safetensors",
				"task":          v1.TextGenerationModelTask,
				"serve_name":    "llama-2-7b",
				"path":          filepath.Join(v1.DefaultSSHClusterModelCacheMountPath, v1.DefaultModelCacheRelativePath, "llama-2-7b", "v1.0"),
				"registry_path": "llama-2-7b",
			},
			expectedEnvs: map[string]string{
				v1.HFEndpoint: "https://huggingface.co",
				v1.HFTokenEnv: "test-token",
			},
			wantErr: false,
		},
		{
			name: "SGLang BentoML modelRegistry - specific version omits version from serve_name",
			modelRegistry: &v1.ModelRegistry{
				Metadata: &v1.Metadata{
					Name: "bentoml-registry",
				},
				Spec: &v1.ModelRegistrySpec{
					Type: v1.BentoMLModelRegistryType,
					Url:  "nfs://192.168.1.100/bentoml",
				},
			},
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "sglang-endpoint",
				},
				Spec: &v1.EndpointSpec{
					Model: &v1.ModelSpec{
						Name:    "qwen",
						Version: "v1.0",
						Task:    v1.TextGenerationModelTask,
					},
					Resources: &v1.ResourceSpec{},
					Engine: &v1.EndpointEngineSpec{
						Engine: v1.EngineNameSGLang,
					},
					DeploymentOptions: map[string]interface{}{},
				},
			},
			cluster: &v1.Cluster{},
			expectedModelArgs: map[string]string{
				"registry_type": "bentoml",
				"name":          "qwen",
				"version":       "v1.0",
				"file":          "",
				"task":          v1.TextGenerationModelTask,
				"serve_name":    "qwen",
				"path":          filepath.Join(v1.DefaultSSHClusterModelCacheMountPath, v1.DefaultModelCacheRelativePath, "qwen", "v1.0"),
				"registry_path": filepath.Join("/mnt", "default", "sglang-endpoint", "models", "qwen", "v1.0"),
			},
			expectedEnvs: map[string]string{userCodeThreadEnv: "0"},
			wantErr:      false,
		},
		{
			name: "HuggingFace modelRegistry - without specific version",
			modelRegistry: &v1.ModelRegistry{
				Metadata: &v1.Metadata{
					Name: "huggingface-registry",
				},
				Spec: &v1.ModelRegistrySpec{
					Type:        v1.HuggingFaceModelRegistryType,
					Url:         "https://huggingface.co",
					Credentials: "test-token",
				},
			},
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "llama-endpoint",
				},
				Spec: &v1.EndpointSpec{
					Model: &v1.ModelSpec{
						Name: "llama-2-7b",
						File: "model.safetensors",
						Task: v1.TextGenerationModelTask,
					},
					Resources:         &v1.ResourceSpec{},
					Engine:            &v1.EndpointEngineSpec{},
					DeploymentOptions: map[string]interface{}{},
				},
			},
			cluster: &v1.Cluster{},
			expectedModelArgs: map[string]string{
				"registry_type": "hugging-face",
				"name":          "llama-2-7b",
				"version":       "", // Empty version for HuggingFace to use default branch
				"file":          "model.safetensors",
				"task":          v1.TextGenerationModelTask,
				"serve_name":    "llama-2-7b",
				"path":          filepath.Join(v1.DefaultSSHClusterModelCacheMountPath, v1.DefaultModelCacheRelativePath, "llama-2-7b"),
				"registry_path": "llama-2-7b",
			},
			expectedEnvs: map[string]string{
				v1.HFEndpoint: "https://huggingface.co",
				v1.HFTokenEnv: "test-token",
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, err := EndpointToApplication(tt.endpoint, tt.cluster, tt.modelRegistry, nil, nil, nil)
			if tt.wantErr {
				assert.Error(t, err)
				return
			} else {
				assert.NoError(t, err)
				modelArgs := app.Args["model"].(map[string]interface{})
				eq, _, err := util.JsonEqual(tt.expectedModelArgs, modelArgs)
				assert.NoError(t, err)
				if !eq {
					t.Errorf("Model args do not match expected.\nGot: %+v\nExpected: %+v", modelArgs, tt.expectedModelArgs)
				}

				envs := app.RuntimeEnv["env_vars"].(map[string]string)
				eq, _, err = util.JsonEqual(tt.expectedEnvs, envs)
				assert.NoError(t, err)
				if !eq {
					t.Errorf("Envs do not match expected.\nGot: %+v\nExpected: %+v", envs, tt.expectedEnvs)
				}
			}
		})
	}
}

func TestBuildEngineContainerConfigs(t *testing.T) {
	defaultImageRegistry := &v1.ImageRegistry{
		Spec: &v1.ImageRegistrySpec{
			URL: "http://registry.example.com",
		},
	}

	nvidiaGPU := string(v1.AcceleratorTypeNVIDIAGPU)

	defaultEngine := &v1.Engine{
		Metadata: &v1.Metadata{Name: "vllm"},
		Spec: &v1.EngineSpec{
			Versions: []*v1.EngineVersion{
				{
					Version: "v0.12.0",
					Images: map[string]*v1.EngineImage{
						"nvidia_gpu": {
							ImageName: "neutree/engine-vllm",
							Tag:       "v0.12.0-ray2.53.0",
						},
					},
				},
			},
		},
	}

	cpuEngine := &v1.Engine{
		Metadata: &v1.Metadata{Name: "llama-cpp"},
		Spec: &v1.EngineSpec{
			Versions: []*v1.EngineVersion{
				{
					Version: "v0.3.7",
					Images: map[string]*v1.EngineImage{
						"cpu": {ImageName: "neutree/engine-llama-cpp", Tag: "v0.3.7-ray2.53.0"},
					},
				},
			},
		},
	}

	gpuEndpoint := func(engineVersion string) *v1.Endpoint {
		return &v1.Endpoint{
			Spec: &v1.EndpointSpec{
				Engine: &v1.EndpointEngineSpec{Engine: "vllm", Version: engineVersion},
				Resources: &v1.ResourceSpec{
					Accelerator: map[string]string{
						v1.AcceleratorTypeKey: nvidiaGPU,
					},
				},
			},
		}
	}

	cpuEndpoint := &v1.Endpoint{
		Spec: &v1.EndpointSpec{
			Engine:    &v1.EndpointEngineSpec{Engine: "llama-cpp", Version: "v0.3.7"},
			Resources: &v1.ResourceSpec{},
		},
	}

	tests := []struct {
		name                   string
		endpoint               *v1.Endpoint
		engine                 *v1.Engine
		imageRegistry          *v1.ImageRegistry
		modelCaches            []v1.ModelCache
		modelRegistry          *v1.ModelRegistry
		setupMgr               func(t *testing.T) *acceleratormocks.MockManager
		setupModelRegistry     func(t *testing.T)
		expectErr              bool
		expectErrMsg           string
		expectedImage          string
		expectedBaseOptions    []string
		expectedBackendOptions []string
	}{
		{
			name:          "GPU endpoint with registry generates split container configs",
			endpoint:      gpuEndpoint("v0.12.0"),
			engine:        defaultEngine,
			imageRegistry: defaultImageRegistry,
			expectedImage: "registry.example.com/neutree/engine-vllm:v0.12.0-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--runtime=nvidia",
				"--gpus all",
				"--rm",
			},
		},
		{
			name:          "model caches included only in backend config",
			endpoint:      gpuEndpoint("v0.12.0"),
			engine:        defaultEngine,
			imageRegistry: defaultImageRegistry,
			modelCaches: []v1.ModelCache{
				{
					Name:     "default",
					HostPath: &corev1.HostPathVolumeSource{Path: "/data/models"},
				},
			},
			expectedImage: "registry.example.com/neutree/engine-vllm:v0.12.0-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--runtime=nvidia",
				"--gpus all",
				"-v /data/models:" + filepath.Join(v1.DefaultSSHClusterModelCacheMountPath, "default"),
				"--rm",
			},
		},
		{
			name:          "model cache without HostPath is skipped",
			endpoint:      gpuEndpoint("v0.12.0"),
			engine:        defaultEngine,
			imageRegistry: defaultImageRegistry,
			modelCaches: []v1.ModelCache{
				{Name: "nfs-cache"},
			},
			expectedImage: "registry.example.com/neutree/engine-vllm:v0.12.0-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--runtime=nvidia",
				"--gpus all",
				"--rm",
			},
		},
		{
			name:     "registry with custom repository",
			endpoint: gpuEndpoint("v0.12.0"),
			engine:   defaultEngine,
			imageRegistry: &v1.ImageRegistry{
				Spec: &v1.ImageRegistrySpec{
					URL:        "http://registry.example.com",
					Repository: "custom-repo",
				},
			},
			expectedImage: "registry.example.com/custom-repo/neutree/engine-vllm:v0.12.0-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--runtime=nvidia",
				"--gpus all",
				"--rm",
			},
		},
		{
			name:          "CPU endpoint produces only --rm in backend",
			endpoint:      cpuEndpoint,
			engine:        cpuEngine,
			expectedImage: "neutree/engine-llama-cpp:v0.3.7-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--rm",
			},
		},
		{
			name:          "nil imageRegistry omits registry prefix",
			endpoint:      gpuEndpoint("v0.12.0"),
			engine:        defaultEngine,
			imageRegistry: nil,
			expectedImage: "neutree/engine-vllm:v0.12.0-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--runtime=nvidia",
				"--gpus all",
				"--rm",
			},
		},
		{
			name:     "multiple model caches with mixed HostPath",
			endpoint: cpuEndpoint,
			engine:   cpuEngine,
			modelCaches: []v1.ModelCache{
				{Name: "cache-1", HostPath: &corev1.HostPathVolumeSource{Path: "/data/cache1"}},
				{Name: "cache-2", HostPath: &corev1.HostPathVolumeSource{Path: "/data/cache2"}},
				{Name: "nfs-cache"}, // No HostPath, should be skipped
			},
			expectedImage: "neutree/engine-llama-cpp:v0.3.7-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"-v /data/cache1:" + filepath.Join(v1.DefaultSSHClusterModelCacheMountPath, "cache-1"),
				"-v /data/cache2:" + filepath.Join(v1.DefaultSSHClusterModelCacheMountPath, "cache-2"),
				"--rm",
			},
		},
		// NFS mount cases
		{
			name: "NFS nfs4 type uses type=nfs with nfsvers=4",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{Workspace: "ws", Name: "ep"},
				Spec: &v1.EndpointSpec{
					Engine:    &v1.EndpointEngineSpec{Engine: "vllm", Version: "v0.12.0"},
					Resources: &v1.ResourceSpec{Accelerator: map[string]string{v1.AcceleratorTypeKey: nvidiaGPU}},
				},
			},
			engine:        defaultEngine,
			imageRegistry: defaultImageRegistry,
			modelRegistry: &v1.ModelRegistry{
				Spec: &v1.ModelRegistrySpec{
					Type: v1.BentoMLModelRegistryType,
					Url:  "nfs://10.0.0.1:/models",
				},
			},
			setupMgr: func(t *testing.T) *acceleratormocks.MockManager {
				mgr := acceleratormocks.NewMockManager(t)
				mgr.EXPECT().GetEngineContainerRunOptions(nvidiaGPU).Return([]string{"--runtime=nvidia", "--gpus all"}, nil)
				return mgr
			},
			setupModelRegistry: func(t *testing.T) {
				mockRegistry := modelregistrymocks.NewMockModelRegistry(t)
				mockRegistry.EXPECT().GetNFSVersion().Return("4.1", nil)
				model_registry.NewModelRegistry = func(_ *v1.ModelRegistry) (model_registry.ModelRegistry, error) {
					return mockRegistry, nil
				}
			},
			expectedImage: "registry.example.com/neutree/engine-vllm:v0.12.0-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--runtime=nvidia",
				"--gpus all",
				`--mount 'type=volume,dst=/mnt/ws/ep,volume-opt=type=nfs,"volume-opt=o=addr=10.0.0.1,nfsvers=4.1",volume-opt=device=:/models'`,
				"--rm",
			},
		},
		{
			name: "NFS v3 uses type=nfs without nfsvers",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{Workspace: "ws", Name: "ep"},
				Spec: &v1.EndpointSpec{
					Engine:    &v1.EndpointEngineSpec{Engine: "vllm", Version: "v0.12.0"},
					Resources: &v1.ResourceSpec{Accelerator: map[string]string{v1.AcceleratorTypeKey: nvidiaGPU}},
				},
			},
			engine:        defaultEngine,
			imageRegistry: defaultImageRegistry,
			modelRegistry: &v1.ModelRegistry{
				Spec: &v1.ModelRegistrySpec{
					Type: v1.BentoMLModelRegistryType,
					Url:  "nfs://10.0.0.1:/models",
				},
			},
			setupMgr: func(t *testing.T) *acceleratormocks.MockManager {
				mgr := acceleratormocks.NewMockManager(t)
				mgr.EXPECT().GetEngineContainerRunOptions(nvidiaGPU).Return([]string{"--runtime=nvidia", "--gpus all"}, nil)
				return mgr
			},
			setupModelRegistry: func(t *testing.T) {
				mockRegistry := modelregistrymocks.NewMockModelRegistry(t)
				mockRegistry.EXPECT().GetNFSVersion().Return("3", nil)
				model_registry.NewModelRegistry = func(_ *v1.ModelRegistry) (model_registry.ModelRegistry, error) {
					return mockRegistry, nil
				}
			},
			expectedImage: "registry.example.com/neutree/engine-vllm:v0.12.0-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--runtime=nvidia",
				"--gpus all",
				"--mount 'type=volume,dst=/mnt/ws/ep,volume-opt=type=nfs,volume-opt=o=addr=10.0.0.1,volume-opt=device=:/models'",
				"--rm",
			},
		},
		// Error cases
		{
			name:         "nil endpoint",
			endpoint:     nil,
			engine:       &v1.Engine{Metadata: &v1.Metadata{Name: "vllm"}, Spec: &v1.EngineSpec{}},
			expectErr:    true,
			expectErrMsg: "endpoint with engine spec is required",
		},
		{
			name: "endpoint without engine spec",
			endpoint: &v1.Endpoint{
				Spec: &v1.EndpointSpec{},
			},
			engine:       &v1.Engine{Metadata: &v1.Metadata{Name: "vllm"}, Spec: &v1.EngineSpec{}},
			expectErr:    true,
			expectErrMsg: "endpoint with engine spec is required",
		},
		{
			name: "nil engine",
			endpoint: &v1.Endpoint{
				Spec: &v1.EndpointSpec{
					Engine: &v1.EndpointEngineSpec{Engine: "vllm", Version: "v0.12.0"},
				},
			},
			engine:       nil,
			expectErr:    true,
			expectErrMsg: "engine is required",
		},
		{
			name: "version not found in engine",
			endpoint: &v1.Endpoint{
				Spec: &v1.EndpointSpec{
					Engine:    &v1.EndpointEngineSpec{Engine: "vllm", Version: "v99.0.0"},
					Resources: &v1.ResourceSpec{},
				},
			},
			engine: &v1.Engine{
				Metadata: &v1.Metadata{Name: "vllm"},
				Spec: &v1.EngineSpec{
					Versions: []*v1.EngineVersion{
						{Version: "v0.12.0"},
					},
				},
			},
			expectErr:    true,
			expectErrMsg: "engine version v99.0.0 not found",
		},
		{
			name:     "engine version without image returns error",
			endpoint: gpuEndpoint("v0.8.5"),
			engine: &v1.Engine{
				Metadata: &v1.Metadata{Name: "vllm"},
				Spec: &v1.EngineSpec{
					Versions: []*v1.EngineVersion{
						{Version: "v0.8.5"},
					},
				},
			},
			imageRegistry: defaultImageRegistry,
			expectErr:     true,
			expectErrMsg:  "no engine image configured for accelerator",
		},
		{
			name:     "SSH image key takes priority over generic key",
			endpoint: gpuEndpoint("v0.11.2"),
			engine: &v1.Engine{
				Metadata: &v1.Metadata{Name: "vllm"},
				Spec: &v1.EngineSpec{
					Versions: []*v1.EngineVersion{
						{
							Version: "v0.11.2",
							Images: map[string]*v1.EngineImage{
								"nvidia_gpu": {
									ImageName: "vllm/vllm-openai",
									Tag:       "v0.11.2",
								},
								v1.SSHImageKeyPrefix + "nvidia_gpu": {
									ImageName: "neutree/engine-vllm",
									Tag:       "v0.11.2-ray2.53.0",
								},
							},
						},
					},
				},
			},
			imageRegistry: defaultImageRegistry,
			expectedImage: "registry.example.com/neutree/engine-vllm:v0.11.2-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--runtime=nvidia",
				"--gpus all",
				"--rm",
			},
		},
		{
			name:     "SSH CPU image key takes priority over generic CPU key",
			endpoint: cpuEndpoint,
			engine: &v1.Engine{
				Metadata: &v1.Metadata{Name: "llama-cpp"},
				Spec: &v1.EngineSpec{
					Versions: []*v1.EngineVersion{
						{
							Version: "v0.3.7",
							Images: map[string]*v1.EngineImage{
								"cpu": {
									ImageName: "neutree/llama-cpp-python",
									Tag:       "v0.3.7",
								},
								v1.SSHImageKeyPrefix + "cpu": {
									ImageName: "neutree/engine-llama-cpp",
									Tag:       "v0.3.7-ray2.53.0",
								},
							},
						},
					},
				},
			},
			imageRegistry: defaultImageRegistry,
			expectedImage: "registry.example.com/neutree/engine-llama-cpp:v0.3.7-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--rm",
			},
		},
		{
			name:          "falls back to generic key when SSH key missing",
			endpoint:      gpuEndpoint("v0.12.0"),
			engine:        defaultEngine,
			imageRegistry: defaultImageRegistry,
			expectedImage: "registry.example.com/neutree/engine-vllm:v0.12.0-ray2.53.0",
			expectedBaseOptions: []string{
				"--rm",
			},
			expectedBackendOptions: []string{
				"--runtime=nvidia",
				"--gpus all",
				"--rm",
			},
		},
		{
			name:     "accelerator manager error propagates",
			endpoint: gpuEndpoint("v0.12.0"),
			engine:   defaultEngine,
			setupMgr: func(t *testing.T) *acceleratormocks.MockManager {
				mgr := acceleratormocks.NewMockManager(t)
				mgr.EXPECT().GetEngineContainerRunOptions(nvidiaGPU).Return(nil, assert.AnError)
				return mgr
			},
			expectErr:    true,
			expectErrMsg: "failed to get engine container run options",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setupModelRegistry != nil {
				origNewModelRegistry := model_registry.NewModelRegistry
				tt.setupModelRegistry(t)
				defer func() { model_registry.NewModelRegistry = origNewModelRegistry }()
			}

			var mgr *acceleratormocks.MockManager
			if tt.setupMgr != nil {
				mgr = tt.setupMgr(t)
			} else {
				mgr = acceleratormocks.NewMockManager(t)
				mgr.EXPECT().GetEngineContainerRunOptions(nvidiaGPU).Return([]string{"--runtime=nvidia", "--gpus all"}, nil).Maybe()
			}

			baseConfig, backendConfig, err := buildEngineContainerConfigs(tt.endpoint, tt.engine, tt.imageRegistry, mgr, tt.modelCaches, tt.modelRegistry)

			if tt.expectErr {
				assert.Error(t, err)
				if tt.expectErrMsg != "" {
					assert.Contains(t, err.Error(), tt.expectErrMsg)
				}
				assert.Nil(t, baseConfig)
				assert.Nil(t, backendConfig)
				return
			}

			assert.NoError(t, err)
			assert.NotNil(t, baseConfig)
			assert.NotNil(t, backendConfig)

			assert.Equal(t, tt.expectedImage, baseConfig["image"])
			baseOptions, ok := baseConfig["run_options"].([]string)
			assert.True(t, ok)
			assert.Equal(t, tt.expectedBaseOptions, baseOptions)

			assert.Equal(t, tt.expectedImage, backendConfig["image"])
			backendOptions, ok := backendConfig["run_options"].([]string)
			assert.True(t, ok)
			assert.Equal(t, tt.expectedBackendOptions, backendOptions)
		})
	}
}

func TestEndpointToApplication_ContainerConfig(t *testing.T) {
	nvidiaGPU := string(v1.AcceleratorTypeNVIDIAGPU)

	hfModelRegistry := &v1.ModelRegistry{
		Spec: &v1.ModelRegistrySpec{
			Type: v1.HuggingFaceModelRegistryType,
			Url:  "https://huggingface.co",
		},
	}

	defaultImageRegistry := &v1.ImageRegistry{
		Spec: &v1.ImageRegistrySpec{
			URL: "http://registry.example.com",
		},
	}

	vllmEngine := &v1.Engine{
		Metadata: &v1.Metadata{Name: "vllm"},
		Spec: &v1.EngineSpec{
			Versions: []*v1.EngineVersion{
				{
					Version: "v0.12.0",
					Images: map[string]*v1.EngineImage{
						"nvidia_gpu": {ImageName: "neutree/engine-vllm", Tag: "v0.12.0-ray2.53.0"},
					},
				},
			},
		},
	}

	cpuEngine := &v1.Engine{
		Metadata: &v1.Metadata{Name: "llama-cpp"},
		Spec: &v1.EngineSpec{
			Versions: []*v1.EngineVersion{
				{
					Version: "v0.3.7",
					Images: map[string]*v1.EngineImage{
						"cpu": {ImageName: "neutree/engine-llama-cpp", Tag: "v0.3.7-ray2.53.0"},
					},
				},
			},
		},
	}

	tests := []struct {
		name                      string
		endpoint                  *v1.Endpoint
		cluster                   *v1.Cluster
		engine                    *v1.Engine
		imageRegistry             *v1.ImageRegistry
		setupMgr                  func(t *testing.T) *acceleratormocks.MockManager
		expectContainer           bool
		expectedContainerImage    string
		expectedBaseRunOptions    []string
		expectedBackendRunOptions []string
		expectedEngineName        string
		expectedEngineVersion     string
	}{
		{
			name: "new GPU cluster generates container and backend_container",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{Workspace: "default", Name: "test-ep"},
				Spec: &v1.EndpointSpec{
					Engine: &v1.EndpointEngineSpec{Engine: "vllm", Version: "v0.12.0"},
					Model:  &v1.ModelSpec{Name: "test-model", Task: v1.TextGenerationModelTask},
					Resources: &v1.ResourceSpec{
						Accelerator: map[string]string{v1.AcceleratorTypeKey: nvidiaGPU},
					},
					DeploymentOptions: map[string]interface{}{},
				},
			},
			cluster: &v1.Cluster{
				Spec: &v1.ClusterSpec{
					Version: "v1.0.1",
					Config: &v1.ClusterConfig{
						ModelCaches: []v1.ModelCache{
							{Name: "default", HostPath: &corev1.HostPathVolumeSource{Path: "/data/models"}},
						},
					},
				},
				Status: &v1.ClusterStatus{AcceleratorType: &nvidiaGPU},
			},
			engine:        vllmEngine,
			imageRegistry: defaultImageRegistry,
			setupMgr: func(t *testing.T) *acceleratormocks.MockManager {
				mgr := acceleratormocks.NewMockManager(t)
				mgr.EXPECT().GetConverter(nvidiaGPU).Return(plugin.NewGPUConverter(), true)
				mgr.EXPECT().GetEngineContainerRunOptions(nvidiaGPU).Return([]string{"--runtime=nvidia", "--gpus all"}, nil)
				return mgr
			},
			expectContainer:        true,
			expectedContainerImage: "registry.example.com/neutree/engine-vllm:v0.12.0-ray2.53.0",
			expectedBaseRunOptions: []string{"--rm"},
			expectedBackendRunOptions: []string{
				"--runtime=nvidia", "--gpus all",
				"-v /data/models:" + filepath.Join(v1.DefaultSSHClusterModelCacheMountPath, "default"),
				"--rm",
			},
			expectedEngineName:    "vllm",
			expectedEngineVersion: "v0.12.0",
		},
		{
			name: "old cluster (v1.0.0) does not generate container config",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{Workspace: "default", Name: "test-ep"},
				Spec: &v1.EndpointSpec{
					Engine:            &v1.EndpointEngineSpec{Engine: "vllm", Version: "v0.12.0"},
					Model:             &v1.ModelSpec{Name: "test-model", Task: v1.TextGenerationModelTask},
					Resources:         &v1.ResourceSpec{Accelerator: map[string]string{v1.AcceleratorTypeKey: nvidiaGPU}},
					DeploymentOptions: map[string]interface{}{},
				},
			},
			cluster: &v1.Cluster{
				Spec:   &v1.ClusterSpec{Version: "v1.0.0"},
				Status: &v1.ClusterStatus{AcceleratorType: &nvidiaGPU},
			},
			engine: vllmEngine,
			setupMgr: func(t *testing.T) *acceleratormocks.MockManager {
				mgr := acceleratormocks.NewMockManager(t)
				mgr.EXPECT().GetConverter(nvidiaGPU).Return(plugin.NewGPUConverter(), true)
				return mgr
			},
			expectContainer:       false,
			expectedEngineName:    "",
			expectedEngineVersion: "",
		},
		{
			name: "empty cluster version treated as old cluster",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{Workspace: "default", Name: "test-ep"},
				Spec: &v1.EndpointSpec{
					Engine:            &v1.EndpointEngineSpec{Engine: "vllm", Version: "v0.12.0"},
					Model:             &v1.ModelSpec{Name: "test-model", Task: v1.TextGenerationModelTask},
					Resources:         &v1.ResourceSpec{},
					DeploymentOptions: map[string]interface{}{},
				},
			},
			cluster:               &v1.Cluster{},
			expectContainer:       false,
			expectedEngineName:    "",
			expectedEngineVersion: "",
		},
		{
			name: "CPU endpoint on new cluster generates container without GPU options",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{Workspace: "default", Name: "cpu-ep"},
				Spec: &v1.EndpointSpec{
					Engine:            &v1.EndpointEngineSpec{Engine: "llama-cpp", Version: "v0.3.7"},
					Model:             &v1.ModelSpec{Name: "test-model", Task: v1.TextGenerationModelTask},
					Resources:         &v1.ResourceSpec{},
					DeploymentOptions: map[string]interface{}{},
				},
			},
			cluster: &v1.Cluster{
				Spec: &v1.ClusterSpec{Version: "v1.0.1"},
			},
			engine:                    cpuEngine,
			imageRegistry:             defaultImageRegistry,
			expectContainer:           true,
			expectedContainerImage:    "registry.example.com/neutree/engine-llama-cpp:v0.3.7-ray2.53.0",
			expectedBaseRunOptions:    []string{"--rm"},
			expectedBackendRunOptions: []string{"--rm"},
			expectedEngineName:        "llama-cpp",
			expectedEngineVersion:     "v0.3.7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mgr *acceleratormocks.MockManager
			if tt.setupMgr != nil {
				mgr = tt.setupMgr(t)
			}

			app, err := EndpointToApplication(tt.endpoint, tt.cluster, hfModelRegistry, tt.engine, tt.imageRegistry, mgr)
			assert.NoError(t, err)

			// Verify ENGINE_NAME / ENGINE_VERSION env vars
			envs := app.RuntimeEnv["env_vars"].(map[string]string)
			assert.Equal(t, tt.expectedEngineName, envs["ENGINE_NAME"])
			assert.Equal(t, tt.expectedEngineVersion, envs["ENGINE_VERSION"])

			if !tt.expectContainer {
				_, hasContainer := app.RuntimeEnv["container"]
				assert.False(t, hasContainer, "should not have runtime_env.container")
				_, hasBackend := app.Args["backend_container"]
				assert.False(t, hasBackend, "should not have backend_container")
				return
			}

			// Verify base container config
			container, ok := app.RuntimeEnv["container"].(map[string]interface{})
			assert.True(t, ok, "runtime_env should have 'container'")
			assert.Equal(t, tt.expectedContainerImage, container["image"])

			baseOpts, ok := container["run_options"].([]string)
			assert.True(t, ok)
			assert.Equal(t, tt.expectedBaseRunOptions, baseOpts)

			// Verify backend container config
			backendContainer, ok := app.Args["backend_container"].(map[string]interface{})
			assert.True(t, ok, "args should have 'backend_container'")
			assert.Equal(t, tt.expectedContainerImage, backendContainer["image"])

			backendOpts, ok := backendContainer["run_options"].([]string)
			assert.True(t, ok)
			assert.Equal(t, tt.expectedBackendRunOptions, backendOpts)
		})
	}
}

func TestEndpointToApplication_TensorParallelSize(t *testing.T) {
	nvidiaGPU := string(v1.AcceleratorTypeNVIDIAGPU)

	modelRegistry := &v1.ModelRegistry{
		Spec: &v1.ModelRegistrySpec{
			Type: v1.HuggingFaceModelRegistryType,
		},
	}
	deployedCluster := &v1.Cluster{}

	makeEndpoint := func(engineName, engineVersion, gpu string, variables map[string]interface{}) *v1.Endpoint {
		ep := &v1.Endpoint{
			Metadata: &v1.Metadata{
				Workspace: "test",
				Name:      "test-endpoint",
			},
			Spec: &v1.EndpointSpec{
				Engine: &v1.EndpointEngineSpec{
					Engine:  engineName,
					Version: engineVersion,
				},
				Resources: &v1.ResourceSpec{
					GPU: &gpu,
				},
				Replicas: v1.ReplicaSpec{
					Num: pointy.Int(1),
				},
				Variables: variables,
				Model: &v1.ModelSpec{
					Name: "test-model",
				},
			},
		}
		ep.Spec.Resources.SetAcceleratorType(nvidiaGPU)
		return ep
	}

	tests := []struct {
		name                    string
		engineName              string
		engineVersion           string
		tpKey                   string
		gpu                     string
		variables               map[string]interface{}
		expectedTensorParallel  interface{}
		expectEngineArgsPresent bool
	}{
		// vLLM cases
		{
			name:                    "vllm GPU=4 should auto-set tensor_parallel_size=4",
			engineName:              v1.EngineNameVLLM,
			engineVersion:           "v0.11.2",
			tpKey:                   "tensor_parallel_size",
			gpu:                     "4",
			variables:               nil,
			expectedTensorParallel:  4,
			expectEngineArgsPresent: true,
		},
		{
			name:                    "vllm GPU=2 should auto-set tensor_parallel_size=2",
			engineName:              v1.EngineNameVLLM,
			engineVersion:           "v0.11.2",
			tpKey:                   "tensor_parallel_size",
			gpu:                     "2",
			variables:               nil,
			expectedTensorParallel:  2,
			expectEngineArgsPresent: true,
		},
		{
			name:                    "vllm GPU=1 should not set tensor_parallel_size",
			engineName:              v1.EngineNameVLLM,
			engineVersion:           "v0.11.2",
			tpKey:                   "tensor_parallel_size",
			gpu:                     "1",
			variables:               nil,
			expectEngineArgsPresent: false,
		},
		{
			name:                    "vllm fractional GPU should not set tensor_parallel_size",
			engineName:              v1.EngineNameVLLM,
			engineVersion:           "v0.11.2",
			tpKey:                   "tensor_parallel_size",
			gpu:                     "2.5",
			variables:               nil,
			expectEngineArgsPresent: false,
		},
		{
			name:          "vllm user-provided tensor_parallel_size should not be overridden",
			engineName:    v1.EngineNameVLLM,
			engineVersion: "v0.11.2",
			tpKey:         "tensor_parallel_size",
			gpu:           "4",
			variables: map[string]interface{}{
				"engine_args": map[string]interface{}{
					"tensor_parallel_size": 2,
				},
			},
			expectedTensorParallel:  2,
			expectEngineArgsPresent: true,
		},
		// SGLang cases — ServerArgs dataclass field is `tp_size` (not vLLM's
		// `tensor_parallel_size`), see engineTPArgKey in ray_orchestrator.go.
		{
			name:                    "sglang GPU=4 should auto-set tp_size=4",
			engineName:              v1.EngineNameSGLang,
			engineVersion:           "v0.5.10",
			tpKey:                   "tp_size",
			gpu:                     "4",
			variables:               nil,
			expectedTensorParallel:  4,
			expectEngineArgsPresent: true,
		},
		{
			name:                    "sglang GPU=2 should auto-set tp_size=2",
			engineName:              v1.EngineNameSGLang,
			engineVersion:           "v0.5.10",
			tpKey:                   "tp_size",
			gpu:                     "2",
			variables:               nil,
			expectedTensorParallel:  2,
			expectEngineArgsPresent: true,
		},
		{
			name:                    "sglang GPU=1 should not set tp_size",
			engineName:              v1.EngineNameSGLang,
			engineVersion:           "v0.5.10",
			tpKey:                   "tp_size",
			gpu:                     "1",
			variables:               nil,
			expectEngineArgsPresent: false,
		},
		{
			name:                    "sglang fractional GPU should not set tp_size",
			engineName:              v1.EngineNameSGLang,
			engineVersion:           "v0.5.10",
			tpKey:                   "tp_size",
			gpu:                     "2.5",
			variables:               nil,
			expectEngineArgsPresent: false,
		},
		{
			name:          "sglang user-provided tp_size should not be overridden",
			engineName:    v1.EngineNameSGLang,
			engineVersion: "v0.5.10",
			tpKey:         "tp_size",
			gpu:           "4",
			variables: map[string]interface{}{
				"engine_args": map[string]interface{}{
					"tp_size": 2,
				},
			},
			expectedTensorParallel:  2,
			expectEngineArgsPresent: true,
		},
		{
			name:          "vllm user-provided kebab tensor-parallel-size should not be overridden",
			engineName:    v1.EngineNameVLLM,
			engineVersion: "v0.11.2",
			tpKey:         "tensor-parallel-size",
			gpu:           "4",
			variables: map[string]interface{}{
				"engine_args": map[string]interface{}{
					"tensor-parallel-size": 2,
				},
			},
			expectedTensorParallel:  2,
			expectEngineArgsPresent: true,
		},
		{
			name:          "sglang user-provided kebab tp-size should not be overridden",
			engineName:    v1.EngineNameSGLang,
			engineVersion: "v0.5.10",
			tpKey:         "tp-size",
			gpu:           "4",
			variables: map[string]interface{}{
				"engine_args": map[string]interface{}{
					"tp-size": 2,
				},
			},
			expectedTensorParallel:  2,
			expectEngineArgsPresent: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := acceleratormocks.NewMockManager(t)
			mgr.EXPECT().GetConverter(nvidiaGPU).
				Return(plugin.NewGPUConverter(), true)

			app, err := EndpointToApplication(makeEndpoint(tt.engineName, tt.engineVersion, tt.gpu, tt.variables),
				deployedCluster, modelRegistry, nil, nil, mgr)
			assert.NoError(t, err)

			engineArgs, hasEngineArgs := app.Args["engine_args"].(map[string]interface{})
			if tt.expectEngineArgsPresent {
				assert.True(t, hasEngineArgs, "engine_args should be present")
				assert.Equal(t, tt.expectedTensorParallel, engineArgs[tt.tpKey])
			} else {
				if hasEngineArgs {
					_, hasTensorParallel := engineArgs[tt.tpKey]
					assert.False(t, hasTensorParallel, "%s should not be set", tt.tpKey)
				}
			}
		})
	}
}

func TestEndpointToApplication_NormalizesKVCacheWithoutMutatingEndpoint(t *testing.T) {
	originalArgs := map[string]interface{}{"kv_cache_memory_bytes": "8G"}
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{Workspace: "test", Name: "test-endpoint"},
		Spec: &v1.EndpointSpec{
			Engine: &v1.EndpointEngineSpec{Engine: v1.EngineNameVLLM, Version: "v0.24.0"},
			Resources: &v1.ResourceSpec{
				Accelerator: map[string]string{},
			},
			Replicas:  v1.ReplicaSpec{Num: pointy.Int(1)},
			Variables: map[string]interface{}{"engine_args": originalArgs},
			Model:     &v1.ModelSpec{Name: "test-model"},
		},
	}
	modelRegistry := &v1.ModelRegistry{Spec: &v1.ModelRegistrySpec{
		Type: v1.HuggingFaceModelRegistryType,
	}}

	app, err := EndpointToApplication(
		endpoint,
		&v1.Cluster{},
		modelRegistry,
		nil,
		nil,
		&acceleratormocks.MockManager{},
	)
	require.NoError(t, err)

	runtimeArgs := app.Args["engine_args"].(map[string]interface{})
	assert.Equal(t, int64(8589934592), runtimeArgs["kv_cache_memory_bytes"])
	assert.Equal(t, "8G", originalArgs["kv_cache_memory_bytes"])
	assert.Equal(t, "8G", endpoint.Spec.Variables["engine_args"].(map[string]interface{})["kv_cache_memory_bytes"])
}

func TestEndpointToApplication_TensorParallelSizeUsesRequestedGPUCount(t *testing.T) {
	const customAcceleratorType = "custom_accelerator"

	modelRegistry := &v1.ModelRegistry{
		Spec: &v1.ModelRegistrySpec{Type: v1.HuggingFaceModelRegistryType},
	}
	deployedCluster := &v1.Cluster{}

	tests := []struct {
		name       string
		engineName string
		engineVer  string
		tpKey      string
	}{
		{
			name:       "vllm",
			engineName: v1.EngineNameVLLM,
			engineVer:  "v0.11.2",
			tpKey:      "tensor_parallel_size",
		},
		{
			name:       "sglang",
			engineName: v1.EngineNameSGLang,
			engineVer:  "v0.5.10",
			tpKey:      "tp_size",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gpu := "2"
			endpoint := &v1.Endpoint{
				Metadata: &v1.Metadata{Workspace: "test", Name: "test-endpoint"},
				Spec: &v1.EndpointSpec{
					Engine:    &v1.EndpointEngineSpec{Engine: tt.engineName, Version: tt.engineVer},
					Resources: &v1.ResourceSpec{GPU: &gpu},
					Replicas:  v1.ReplicaSpec{Num: pointy.Int(1)},
					Model:     &v1.ModelSpec{Name: "test-model"},
				},
			}
			endpoint.Spec.Resources.SetAcceleratorType(customAcceleratorType)

			mgr := acceleratormocks.NewMockManager(t)
			mgr.EXPECT().GetConverter(customAcceleratorType).
				Return(customRayResourceConverter{}, true)

			app, err := EndpointToApplication(endpoint, deployedCluster, modelRegistry, nil, nil, mgr)
			require.NoError(t, err)

			engineArgs, ok := app.Args["engine_args"].(map[string]interface{})
			require.True(t, ok)
			assert.Equal(t, 2, engineArgs[tt.tpKey])

			deploymentOptions, ok := app.Args["deployment_options"].(map[string]interface{})
			require.True(t, ok)
			backend, ok := deploymentOptions["backend"].(map[string]interface{})
			require.True(t, ok)
			assert.Equal(t, float64(0), backend["num_gpus"])
			assert.Equal(t, map[string]float64{"custom_accelerator": 2}, backend["resources"])
		})
	}
}

func TestEndpointToApplication_EngineObservability(t *testing.T) {
	nvidiaGPU := string(v1.AcceleratorTypeNVIDIAGPU)

	modelRegistry := &v1.ModelRegistry{
		Spec: &v1.ModelRegistrySpec{
			Type: v1.HuggingFaceModelRegistryType,
		},
	}
	makeEndpoint := func(engineName, version string, args map[string]interface{}) *v1.Endpoint {
		ep := &v1.Endpoint{
			Metadata: &v1.Metadata{
				Workspace: "test",
				Name:      "test-endpoint",
			},
			Spec: &v1.EndpointSpec{
				Engine: &v1.EndpointEngineSpec{
					Engine:  engineName,
					Version: version,
				},
				Resources: &v1.ResourceSpec{
					GPU: pointy.String("1"),
				},
				Replicas: v1.ReplicaSpec{
					Num: pointy.Int(1),
				},
				Model: &v1.ModelSpec{
					Name: "test-model",
				},
			},
		}
		if args != nil {
			ep.Spec.Variables = map[string]interface{}{"engine_args": args}
		}
		ep.Spec.Resources.SetAcceleratorType(nvidiaGPU)

		return ep
	}

	tests := []struct {
		name         string
		engineName   string
		version      string
		legacy       bool
		args         map[string]interface{}
		expectedArgs map[string]interface{}
	}{
		{
			name:       "sglang defaults",
			engineName: v1.EngineNameSGLang,
			version:    "v0.5.10-p4",
			expectedArgs: map[string]interface{}{
				"enable_metrics":                        true,
				"stream_response_default_include_usage": true,
				"enable_cache_report":                   true,
			},
		},
		{
			name:       "sglang explicit flags reach ServerArgs as booleans",
			engineName: v1.EngineNameSGLang,
			version:    "v0.5.10-p4",
			args: map[string]interface{}{
				"enable-metrics":                        false,
				"stream-response-default-include-usage": "false",
			},
			expectedArgs: map[string]interface{}{
				"enable_metrics":                        false,
				"stream_response_default_include_usage": false,
				"enable_cache_report":                   true,
			},
		},
		{
			name:       "vllm defaults without engine args",
			engineName: v1.EngineNameVLLM,
			version:    "v0.24.0-p3",
			expectedArgs: map[string]interface{}{
				"enable_force_include_usage":   true,
				"enable_prompt_tokens_details": true,
				"kv_cache_metrics":             true,
				"kv_cache_metrics_sample":      0.01,
			},
		},
		{
			name:       "vllm preserves custom sampling and explicit opt-out",
			engineName: v1.EngineNameVLLM,
			version:    "v0.32.0-p1",
			args: map[string]interface{}{
				"enable_force_include_usage": "false",
				"kv-cache-metrics-sample":    0.25,
			},
			expectedArgs: map[string]interface{}{
				"enable_force_include_usage":   false,
				"enable_prompt_tokens_details": true,
				"kv_cache_metrics":             true,
				"kv_cache_metrics_sample":      0.25,
			},
		},
		{
			name:         "legacy sglang preserves hyphenated metrics",
			engineName:   v1.EngineNameSGLang,
			version:      "v0.5.10-p4",
			legacy:       true,
			args:         map[string]interface{}{"enable-metrics": false},
			expectedArgs: map[string]interface{}{"enable-metrics": false},
		},
		{
			name:       "legacy vllm keeps engine args absent",
			engineName: v1.EngineNameVLLM,
			version:    "v0.24.0-p3",
			legacy:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := acceleratormocks.NewMockManager(t)
			mgr.EXPECT().GetConverter(nvidiaGPU).
				Return(plugin.NewGPUConverter(), true)

			deployedCluster := &v1.Cluster{Spec: &v1.ClusterSpec{Version: "v1.3.0"}}
			if tt.legacy {
				deployedCluster.Spec.Version = "v1.0.0"
			} else {
				mgr.EXPECT().GetEngineContainerRunOptions(nvidiaGPU).Return(nil, nil)
			}

			endpoint := makeEndpoint(tt.engineName, tt.version, maps.Clone(tt.args))
			app, err := EndpointToApplication(endpoint, deployedCluster, modelRegistry, builtinEngineForTest(t, tt.engineName), nil, mgr)
			require.NoError(t, err)

			engineArgs, _ := app.Args["engine_args"].(map[string]interface{})
			assert.Equal(t, tt.expectedArgs, engineArgs)
			originalArgs, _ := endpoint.Spec.Variables["engine_args"].(map[string]interface{})
			assert.Equal(t, tt.args, originalArgs)
		})
	}
}

func TestEndpointToApplication_setEngineSpecialEnv(t *testing.T) {
	tests := []struct {
		name            string
		endpoint        *v1.Endpoint
		deployedCluster *v1.Cluster
		expectedEnvs    map[string]string
	}{
		{
			name: "endpoint with nil engine",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "llama-endpoint",
				},
				Spec: &v1.EndpointSpec{},
			},
			deployedCluster: &v1.Cluster{Spec: &v1.ClusterSpec{Version: "v1.0.0"}},
			expectedEnvs:    map[string]string{},
		},
		{
			name: "endpoint with llama-cpp engine",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "llama-endpoint",
				},
				Spec: &v1.EndpointSpec{
					Engine: &v1.EndpointEngineSpec{
						Engine: "llama-cpp",
					},
				},
			},
			deployedCluster: &v1.Cluster{Spec: &v1.ClusterSpec{Version: "v1.0.0"}},
			expectedEnvs:    map[string]string{},
		},
		{
			name: "vllm engine on old cluster sets VLLM_SKIP_P2P_CHECK",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "vllm-endpoint",
				},
				Spec: &v1.EndpointSpec{
					Engine: &v1.EndpointEngineSpec{
						Engine: "vllm",
					},
				},
			},
			deployedCluster: &v1.Cluster{Spec: &v1.ClusterSpec{Version: "v1.0.0"}},
			expectedEnvs: map[string]string{
				"VLLM_SKIP_P2P_CHECK": "1",
				userCodeThreadEnv:     "0",
			},
		},
		{
			name: "vllm engine on new cluster does not set VLLM_SKIP_P2P_CHECK",
			endpoint: &v1.Endpoint{
				Metadata: &v1.Metadata{
					Workspace: "default",
					Name:      "vllm-endpoint",
				},
				Spec: &v1.EndpointSpec{
					Engine: &v1.EndpointEngineSpec{
						Engine: "vllm",
					},
				},
			},
			deployedCluster: &v1.Cluster{Spec: &v1.ClusterSpec{Version: "v1.0.1"}},
			expectedEnvs:    map[string]string{userCodeThreadEnv: "0"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			applicationEnvs := map[string]string{}
			setEngineSpecialEnv(tt.endpoint, tt.deployedCluster, applicationEnvs)
			assert.Equal(t, tt.expectedEnvs, applicationEnvs)
		})
	}
}

func TestSetEngineSpecialEnv_UserCodeThread(t *testing.T) {
	tests := []struct {
		name   string
		engine string
		env    map[string]string
		want   map[string]string
	}{
		{name: "vllm", engine: v1.EngineNameVLLM, want: map[string]string{userCodeThreadEnv: "0"}},
		{name: "sglang", engine: v1.EngineNameSGLang, want: map[string]string{userCodeThreadEnv: "0"}},
		{name: "llama-cpp", engine: v1.EngineNameLlamaCpp, want: map[string]string{}},
		{name: "unknown engine", engine: "flex", want: map[string]string{}},
		{
			name:   "user value wins",
			engine: v1.EngineNameVLLM,
			env:    map[string]string{userCodeThreadEnv: "1"},
			want:   map[string]string{userCodeThreadEnv: "1"},
		},
		{
			name:   "empty user value wins",
			engine: v1.EngineNameVLLM,
			env:    map[string]string{userCodeThreadEnv: ""},
			want:   map[string]string{userCodeThreadEnv: ""},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{}
			maps.Copy(env, tt.env)

			setEngineSpecialEnv(&v1.Endpoint{Spec: &v1.EndpointSpec{
				Engine: &v1.EndpointEngineSpec{Engine: tt.engine},
			}}, &v1.Cluster{Spec: &v1.ClusterSpec{Version: "v1.3.0"}}, env)

			assert.Equal(t, tt.want, env)
		})
	}
}

func TestRayOrchestrator_createOrUpdate_UserCodeThreadDefault(t *testing.T) {
	const removed = "<removed>"

	makeEndpoint := func(name, value string) *v1.Endpoint {
		env := map[string]string{"KEEP": "me"}
		if value != removed {
			env[userCodeThreadEnv] = value
		}

		return &v1.Endpoint{
			Metadata: &v1.Metadata{Workspace: "default", Name: name},
			Spec: &v1.EndpointSpec{
				Engine:    &v1.EndpointEngineSpec{Engine: v1.EngineNameVLLM, Version: "0.5.0"},
				Model:     &v1.ModelSpec{Registry: "test-registry", Name: "test-model"},
				Resources: &v1.ResourceSpec{CPU: pointy.String("1"), GPU: pointy.String("1")},
				Replicas:  v1.ReplicaSpec{Num: pointy.Int(1)},
				Env:       env,
			},
		}
	}

	newManager := func(t *testing.T) *acceleratormocks.MockManager {
		mgr := acceleratormocks.NewMockManager(t)
		mgr.EXPECT().GetEngineContainerRunOptions(mock.Anything).Return([]string{"--gpus all"}, nil).Maybe()
		mgr.EXPECT().GetAllConverters().Return(map[string]plugin.ResourceConverter{}).Maybe()
		mgr.EXPECT().GetAllParsers().Return(map[string]resourceparser.ResourceParser{}).Maybe()

		return mgr
	}

	// deploy returns the app as Ray echoes it: JSON-decoded, with the thread
	// variable forced to value or absent.
	deploy := func(t *testing.T, endpoint *v1.Endpoint, value string) *dashboard.RayServeApplication {
		o, ctx := newTestRayOrchestratorCtx(storagemocks.NewMockStorage(t), nil, endpoint, newManager(t))

		app, err := EndpointToApplication(endpoint, ctx.Cluster, ctx.ModelRegistry, ctx.Engine, nil, o.acceleratorMgr)
		require.NoError(t, err)

		data, err := json.Marshal(app)
		require.NoError(t, err)

		deployed := &dashboard.RayServeApplication{}
		require.NoError(t, json.Unmarshal(data, deployed))

		env := deployed.RuntimeEnv["env_vars"].(map[string]interface{})
		delete(env, userCodeThreadEnv)

		if value != removed {
			env[userCodeThreadEnv] = value
		}

		return deployed
	}

	// apply reconciles endpoint against the deployed apps and returns the PUT
	// apps by name, or nil when nothing was sent.
	apply := func(t *testing.T, endpoint *v1.Endpoint, deployed ...*dashboard.RayServeApplication) map[string]dashboard.RayServeApplication {
		apps := map[string]dashboard.RayServeApplicationStatus{}
		for _, app := range deployed {
			apps[app.Name] = dashboard.RayServeApplicationStatus{DeployedAppConfig: app}
		}

		var sent map[string]dashboard.RayServeApplication

		svc := dashboardmocks.NewMockDashboardService(t)
		svc.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{Applications: apps}, nil)
		svc.On("UpdateServeApplications", mock.Anything).Run(func(args mock.Arguments) {
			sent = map[string]dashboard.RayServeApplication{}
			for _, app := range args.Get(0).(dashboard.RayServeApplicationsRequest).Applications {
				sent[app.Name] = app
			}
		}).Return(nil).Maybe()

		o, ctx := newTestRayOrchestratorCtx(storagemocks.NewMockStorage(t), svc, endpoint, newManager(t))
		require.NoError(t, o.createOrUpdate(ctx))

		return sent
	}

	threadValue := func(app dashboard.RayServeApplication) string {
		value, ok := app.RuntimeEnv["env_vars"].(map[string]string)[userCodeThreadEnv]
		if !ok {
			return removed
		}

		return value
	}

	tests := []struct {
		name     string
		deployed string
		spec     string
		change   func(*v1.Endpoint)
		// want is the value sent to Ray; empty means no update.
		want string
	}{
		{name: "app from before the default is left alone", deployed: removed, spec: removed},
		{name: "default already deployed does not flap", deployed: "0", spec: removed},
		{name: "explicit 1 on an app without the variable", deployed: removed, spec: "1", want: "1"},
		{name: "explicit 0 on an app without the variable", deployed: removed, spec: "0", want: "0"},
		{name: "explicit 1 over the default", deployed: "0", spec: "1", want: "1"},
		{name: "explicit value already deployed", deployed: "1", spec: "1"},
		{name: "explicit 1 removed returns to the default", deployed: "1", spec: removed, want: "0"},
		{name: "explicit 0 removed equals the default", deployed: "0", spec: removed},
		{
			name: "replica change picks up the default", deployed: removed, spec: removed, want: "0",
			change: func(e *v1.Endpoint) { e.Spec.Replicas.Num = pointy.Int(2) },
		},
		{
			name: "other env change picks up the default", deployed: removed, spec: removed, want: "0",
			change: func(e *v1.Endpoint) { e.Spec.Env["KEEP"] = "changed" },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := makeEndpoint("chat", tt.spec)
			deployed := deploy(t, endpoint, tt.deployed)

			if tt.change != nil {
				tt.change(endpoint)
			}

			sent := apply(t, endpoint, deployed)
			if tt.want == "" {
				assert.Nil(t, sent)
				return
			}

			require.Contains(t, sent, deployed.Name)
			assert.Equal(t, tt.want, threadValue(sent[deployed.Name]))
		})
	}

	t.Run("resume after pause gets the default", func(t *testing.T) {
		sent := apply(t, makeEndpoint("chat", removed))
		assert.Equal(t, "0", threadValue(sent["default_chat"]))
	})

	t.Run("another endpoint's update sends the old app as deployed", func(t *testing.T) {
		old := deploy(t, makeEndpoint("old", removed), removed)
		want, err := json.Marshal(old)
		require.NoError(t, err)

		sent := apply(t, makeEndpoint("new", removed), old)
		require.Len(t, sent, 2)
		assert.Equal(t, "0", threadValue(sent["default_new"]))

		got, err := json.Marshal(sent["default_old"])
		require.NoError(t, err)
		assert.Equal(t, string(want), string(got))
	})
}

func TestRayOrchestrator_GetEndpointStatus(t *testing.T) {
	expectLogHead := func(client *dashboardmocks.MockDashboardService, actorID, suffix string) *mock.Call {
		return client.On("GetActorLogHead", mock.Anything, actorID, suffix, int64(2*1024*1024))
	}

	newEndpoint := func() *v1.Endpoint {
		return &v1.Endpoint{
			Metadata: &v1.Metadata{
				Workspace: "production",
				Name:      "chat-model",
			},
			Spec: &v1.EndpointSpec{
				Engine: &v1.EndpointEngineSpec{
					Engine: v1.EngineNameVLLM,
				},
				Model: &v1.ModelSpec{
					Registry: "test-registry",
					Name:     "test-model",
					Version:  "v1",
				},
				Replicas: v1.ReplicaSpec{
					Num: pointy.Int(1),
				},
			},
		}
	}

	applicationName := "production_chat-model"

	tests := []struct {
		name                         string
		inputEndpoint                func() *v1.Endpoint
		setupMock                    func(*dashboardmocks.MockDashboardService)
		expectedPhase                v1.EndpointPhase
		expectCurrentModelHash       bool
		expectedModelDownloadHash    *string
		expectModelDownloadHashEmpty bool
		expectModelDownloadHashNil   bool
		expectEmptyErrorMsg          bool
		expectErrorMsg               string
		expectError                  bool
	}{
		{
			name: "return error if application fetch fails",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{},
				}, assert.AnError)
			},
			expectError: true,
		},
		{
			name: "return Deleted for non-existing application",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Metadata.DeletionTimestamp = time.Now().Format(time.RFC3339Nano)
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{},
				}, nil)
			},
			expectedPhase: v1.EndpointPhaseDELETED,
			expectError:   false,
		},
		{
			name: "return Deleting for existing application when deletion timestamp is set",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Metadata.DeletionTimestamp = time.Now().Format(time.RFC3339Nano)
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "RUNNING",
							DeployedAppConfig: existingApp,
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseDELETING,
			expectErrorMsg: "Endpoint deleting in progress",
			expectError:    false,
		},
		{
			name: "return Deploying for endpoint with zero replicas but application still existing ",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Spec.Replicas.Num = pointy.Int(0)
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "RUNNING",
							DeployedAppConfig: existingApp,
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseDEPLOYING,
			expectErrorMsg: "Endpoint pausing in progress",
			expectError:    false,
		},
		{
			name: "return Paused for endpoint with zero replicas and application not existing ",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Spec.Replicas.Num = pointy.Int(0)
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{}, nil)
			},
			expectedPhase: v1.EndpointPhasePAUSED,
			expectError:   false,
		},
		{
			name: "return Deploying for none application",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{}, nil)
			},
			expectedPhase:  v1.EndpointPhaseDEPLOYING,
			expectErrorMsg: "Endpoint deploying in progress",
			expectError:    false,
		},
		{
			name: "return Deploying without downloader status for custom engine",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Spec.Engine.Engine = "custom-engine"
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            dashboard.ApplicationStatusDeploying,
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{{
										ActorID:   "actor-1",
										ReplicaID: "backend-replica-1",
									}},
								},
							},
						},
					},
				}, nil)
				// Any log inspection is an unexpected mock call.
			},
			expectedPhase:              v1.EndpointPhaseDEPLOYING,
			expectModelDownloadHashNil: true,
			expectEmptyErrorMsg:        true,
			expectError:                false,
		},
		{
			name: "return Running without downloader status for custom engine",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Spec.Engine.Engine = "custom-engine"
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            dashboard.ApplicationStatusRunning,
							DeployedAppConfig: existingApp,
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {Status: dashboard.ProxyStatusHealthy},
					},
				}, nil)
			},
			expectedPhase:              v1.EndpointPhaseRUNNING,
			expectModelDownloadHashNil: true,
			expectError:                false,
		},
		{
			name: "return ModelDownloading for application in DEPLOYING status before current model download completion",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseMODELDOWNLOADING,
			expectErrorMsg: "Ray Serve application status=DEPLOYING has no backend replicas yet; waiting for model download to start",
			expectError:    false,
		},
		{
			name: "return ModelDownloading for application in NOT_STARTED status before current model download completion",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "NOT_STARTED",
							DeployedAppConfig: existingApp,
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseMODELDOWNLOADING,
			expectErrorMsg: "Ray Serve application status=NOT_STARTED has no backend replicas yet; waiting for model download to start",
			expectError:    false,
		},
		{
			name: "return failed for application is in DEPLOY_FAILED status",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOY_FAILED",
							DeployedAppConfig: existingApp,
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseFAILED,
			expectErrorMsg: "Endpoint failed",
		},
		{
			name: "return failed for application is in UNHEALTHY status",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "UNHEALTHY",
							DeployedAppConfig: existingApp,
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseFAILED,
			expectErrorMsg: "Endpoint failed",
		},
		{
			name: "return Running for application is in Running status and proxy is healthy",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "RUNNING",
							DeployedAppConfig: existingApp,
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {
							Status: dashboard.ProxyStatusHealthy,
						},
					},
				}, nil)
			},
			expectedPhase: v1.EndpointPhaseRUNNING,
			expectError:   false,
		},
		{
			name: "return Deploying for application is in Running status but none proxy",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "RUNNING",
							DeployedAppConfig: existingApp,
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseDEPLOYING,
			expectErrorMsg: "Endpoint deploying in progress",
			expectError:    false,
		},
		{
			name: "return Deploying for application is in Running status but proxy is unhealthy",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "Running",
							DeployedAppConfig: existingApp,
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {
							Status: dashboard.ProxyStatusUnhealthy,
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseDEPLOYING,
			expectErrorMsg: "Endpoint deploying in progress",
			expectError:    false,
		},
		{
			name: "return Deploying for status not catched case",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "UNDEFINED_STATUS",
							DeployedAppConfig: existingApp,
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseDEPLOYING,
			expectErrorMsg: "Endpoint deploying in progress",
			expectError:    false,
		},
		{
			name: "return Failed when application is DEPLOYING but a deployment is UNHEALTHY",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:    "BACKEND",
									Status:  dashboard.DeploymentStatusUnhealthy,
									Message: "replica failed to start",
								},
							},
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseFAILED,
			expectErrorMsg: "Deployment BACKEND: replica failed to start",
			expectError:    false,
		},
		{
			name: "return Failed when application is NOT_STARTED but a deployment is UNHEALTHY",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "NOT_STARTED",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:    "BACKEND",
									Status:  dashboard.DeploymentStatusUnhealthy,
									Message: "image pull failed",
								},
							},
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseFAILED,
			expectErrorMsg: "Deployment BACKEND: image pull failed",
			expectError:    false,
		},
		{
			name: "return ModelDownloading when application is DEPLOYING and current model download is not completed",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: dashboard.DeploymentStatusHealthy,
								},
							},
						},
					},
				}, nil)
			},
			expectedPhase:                v1.EndpointPhaseMODELDOWNLOADING,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "Backend deployment BACKEND has no replica actors yet; waiting for model download to start",
			expectError:                  false,
		},
		{
			name: "return ModelDownloading when backend actor log contains active download marker",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").Return("NEUTREE_MODEL_DOWNLOAD_START\n", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Return("", nil)
			},
			expectedPhase:                v1.EndpointPhaseMODELDOWNLOADING,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "model download in progress",
			expectError:                  false,
		},
		{
			name: "return Deploying and mark model download completed when the done marker appears after 200 lines",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").
					Return("NEUTREE_MODEL_DOWNLOAD_START\n"+strings.Repeat("loading\n", 199)+"NEUTREE_MODEL_DOWNLOAD_DONE\n", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Return("", nil)
			},
			expectedPhase:          v1.EndpointPhaseDEPLOYING,
			expectCurrentModelHash: true,
			expectError:            false,
		},
		{
			name: "return Deploying and mark model download completed when backend actor log contains legacy done message",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").
					Return("[Backend] Model download completed.\n", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Return("", nil)
			},
			expectedPhase:          v1.EndpointPhaseDEPLOYING,
			expectCurrentModelHash: true,
			expectError:            false,
		},
		{
			name: "return Failed when backend actor log contains failed marker and legacy done message",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").
					Return("NEUTREE_MODEL_DOWNLOAD_FAILED\n[Backend] Model download completed.\n", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Maybe().Return("", nil)
			},
			expectedPhase:                v1.EndpointPhaseFAILED,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "model download failed",
			expectError:                  false,
		},
		{
			name: "return Deploying when backend actor is done even if controller actor has no download markers",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-backend",
											ReplicaID: "backend-replica-1",
										},
									},
								},
								"Controller": {
									Name:   "Controller",
									Status: "HEALTHY",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-controller",
											ReplicaID: "controller-replica-1",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-backend", "out").
					Return("NEUTREE_MODEL_DOWNLOAD_START\nNEUTREE_MODEL_DOWNLOAD_DONE\n", nil)
				expectLogHead(mockDashboard, "actor-backend", "err").Return("", nil)
				expectLogHead(mockDashboard, "actor-controller", "out").Maybe().Return("", nil)
				expectLogHead(mockDashboard, "actor-controller", "err").Maybe().Return("", nil)
			},
			expectedPhase:          v1.EndpointPhaseDEPLOYING,
			expectCurrentModelHash: true,
			expectError:            false,
		},
		{
			name: "return Deploying and mark model download completed when all backend replicas are done",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
										{
											ActorID:   "actor-2",
											ReplicaID: "backend-replica-2",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").
					Return("NEUTREE_MODEL_DOWNLOAD_START\nNEUTREE_MODEL_DOWNLOAD_DONE\n", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Return("", nil)
				expectLogHead(mockDashboard, "actor-2", "out").
					Return("NEUTREE_MODEL_DOWNLOAD_START\nNEUTREE_MODEL_DOWNLOAD_DONE\n", nil)
				expectLogHead(mockDashboard, "actor-2", "err").Return("", nil)
			},
			expectedPhase:          v1.EndpointPhaseDEPLOYING,
			expectCurrentModelHash: true,
			expectError:            false,
		},
		{
			name: "return ModelDownloading when one backend replica is still downloading even if another replica is done",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
										{
											ActorID:   "actor-2",
											ReplicaID: "backend-replica-2",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").
					Return("NEUTREE_MODEL_DOWNLOAD_START\nNEUTREE_MODEL_DOWNLOAD_DONE\n", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Return("", nil)
				expectLogHead(mockDashboard, "actor-2", "out").Return("NEUTREE_MODEL_DOWNLOAD_START\n", nil)
				expectLogHead(mockDashboard, "actor-2", "err").Return("", nil)
			},
			expectedPhase:                v1.EndpointPhaseMODELDOWNLOADING,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "model download in progress",
			expectError:                  false,
		},
		{
			name: "return ModelDownloading when one backend replica is done and another has no marker",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				currentHash := endpointModelHashForTest(t, ep)
				ep.Status = &v1.EndpointStatus{
					Phase:                      v1.EndpointPhaseDEPLOYING,
					ModelDownloadCompletedHash: stringPtr(currentHash),
				}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
										{
											ActorID:   "actor-2",
											ReplicaID: "backend-replica-2",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").
					Return("NEUTREE_MODEL_DOWNLOAD_START\nNEUTREE_MODEL_DOWNLOAD_DONE\n", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Return("", nil)
				expectLogHead(mockDashboard, "actor-2", "out").Return("", nil)
				expectLogHead(mockDashboard, "actor-2", "err").Return("", nil)
			},
			expectedPhase:                v1.EndpointPhaseMODELDOWNLOADING,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "has no model download marker yet",
			expectError:                  false,
		},
		{
			name: "return ModelDownloading when current model hash matches but actor has no done marker",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				currentHash := endpointModelHashForTest(t, ep)
				ep.Status = &v1.EndpointStatus{
					Phase:                      v1.EndpointPhaseDEPLOYING,
					ModelDownloadCompletedHash: stringPtr(currentHash),
				}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").Return("", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Return("", nil)
			},
			expectedPhase:                v1.EndpointPhaseMODELDOWNLOADING,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "has no model download marker yet",
			expectError:                  false,
		},
		{
			name: "return ModelDownloading and clear completed hash when current model hash matches but actor is downloading",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				currentHash := endpointModelHashForTest(t, ep)
				ep.Status = &v1.EndpointStatus{
					Phase:                      v1.EndpointPhaseDEPLOYING,
					ModelDownloadCompletedHash: stringPtr(currentHash),
				}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").Return("NEUTREE_MODEL_DOWNLOAD_START\n", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Return("", nil)
			},
			expectedPhase:                v1.EndpointPhaseMODELDOWNLOADING,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "model download in progress",
			expectError:                  false,
		},
		{
			name: "return ModelDownloading when stored model download hash does not match current model",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Status = &v1.EndpointStatus{
					Phase:                      v1.EndpointPhaseDEPLOYING,
					ModelDownloadCompletedHash: stringPtr("stale-model-hash"),
				}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").Return("", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Return("", nil)
			},
			expectedPhase:                v1.EndpointPhaseMODELDOWNLOADING,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "Deployment BACKEND replica backend-replica-1 has no model download marker yet",
			expectError:                  false,
		},
		{
			name: "prefer missing backend actor ID message over unrelated log probe failure",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ReplicaID: "backend-replica-no-actor",
										},
										{
											ActorID:   "actor-log-error",
											ReplicaID: "backend-replica-log-error",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-log-error", "out").Return("", assert.AnError)
				expectLogHead(mockDashboard, "actor-log-error", "err").Return("", assert.AnError)
			},
			expectedPhase:                v1.EndpointPhaseMODELDOWNLOADING,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "Deployment BACKEND replica backend-replica-no-actor has no actor ID yet",
			expectError:                  false,
		},
		{
			name: "return Failed when backend actor log contains failed download marker",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").Return("NEUTREE_MODEL_DOWNLOAD_START\n", nil)
				expectLogHead(mockDashboard, "actor-1", "err").Return("NEUTREE_MODEL_DOWNLOAD_FAILED\n", nil)
			},
			expectedPhase:                v1.EndpointPhaseFAILED,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "model download failed",
			expectError:                  false,
		},
		{
			name: "return ModelDownloading when actor log probing fails and current model download is not completed",
			inputEndpoint: func() *v1.Endpoint {
				return newEndpoint()
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:   "BACKEND",
									Status: "UPDATING",
									Replicas: []dashboard.Replica{
										{
											ActorID:   "actor-1",
											ReplicaID: "backend-replica-1",
										},
									},
								},
							},
						},
					},
				}, nil)
				expectLogHead(mockDashboard, "actor-1", "out").Return("", assert.AnError)
				expectLogHead(mockDashboard, "actor-1", "err").Return("", assert.AnError)
			},
			expectedPhase:                v1.EndpointPhaseMODELDOWNLOADING,
			expectModelDownloadHashEmpty: true,
			expectErrorMsg:               "failed to inspect backend actor logs",
			expectError:                  false,
		},
		{
			name: "should merge errormsgs from different checks when ray serve application is not in Running status",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {
									Name:    "BACKEND",
									Message: "backend deployment is error",
								},
							},
						},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseMODELDOWNLOADING,
			expectErrorMsg: "Deployment BACKEND: backend deployment is error",
			expectError:    false,
		},
		// Suppress transient DEPLOYING when previously Running and replicas remain Healthy.
		// Ray Serve PUT /api/serve/applications/ briefly flips status to DEPLOYING for every
		// application in the request — including unchanged ones — even though their deployments
		// are not actually restarted. See ray-project/ray#25381, #42974, #44226.
		{
			name: "suppress transient DEPLOYING when previously Running and all deployments Healthy",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Status = &v1.EndpointStatus{Phase: v1.EndpointPhaseRUNNING}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {Name: "BACKEND", Status: dashboard.DeploymentStatusHealthy},
								"WORKER":  {Name: "WORKER", Status: dashboard.DeploymentStatusHealthy},
							},
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {Status: dashboard.ProxyStatusHealthy},
					},
				}, nil)
			},
			expectedPhase: v1.EndpointPhaseRUNNING,
			expectError:   false,
		},
		{
			name: "do not suppress when this endpoint is actually rolling out (a deployment is UPDATING)",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Status = &v1.EndpointStatus{Phase: v1.EndpointPhaseRUNNING}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {Name: "BACKEND", Status: dashboard.DeploymentStatusHealthy},
								"WORKER":  {Name: "WORKER", Status: "UPDATING"},
							},
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {Status: dashboard.ProxyStatusHealthy},
					},
				}, nil)
			},
			expectedPhase: v1.EndpointPhaseMODELDOWNLOADING,
			expectError:   false,
		},
		{
			name: "do not suppress when previous status is nil (initial deploy)",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				// Status nil — endpoint has never reported a phase.
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {Name: "BACKEND", Status: dashboard.DeploymentStatusHealthy},
							},
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {Status: dashboard.ProxyStatusHealthy},
					},
				}, nil)
			},
			expectedPhase: v1.EndpointPhaseMODELDOWNLOADING,
			expectError:   false,
		},
		{
			name: "do not suppress when previous status is Failed (recovering from failure)",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Status = &v1.EndpointStatus{Phase: v1.EndpointPhaseFAILED}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {Name: "BACKEND", Status: dashboard.DeploymentStatusHealthy},
							},
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {Status: dashboard.ProxyStatusHealthy},
					},
				}, nil)
			},
			expectedPhase: v1.EndpointPhaseMODELDOWNLOADING,
			expectError:   false,
		},
		{
			name: "UNHEALTHY deployment still maps to Failed even if previously Running (failure precedence preserved)",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Status = &v1.EndpointStatus{Phase: v1.EndpointPhaseRUNNING}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {Name: "BACKEND", Status: dashboard.DeploymentStatusUnhealthy, Message: "OOM killed"},
							},
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {Status: dashboard.ProxyStatusHealthy},
					},
				}, nil)
			},
			expectedPhase:  v1.EndpointPhaseFAILED,
			expectErrorMsg: "Deployment BACKEND: OOM killed",
			expectError:    false,
		},
		{
			name: "do not suppress when Deployments map is empty (no replicas registered)",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Status = &v1.EndpointStatus{Phase: v1.EndpointPhaseRUNNING}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments:       map[string]dashboard.Deployment{},
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {Status: dashboard.ProxyStatusHealthy},
					},
				}, nil)
			},
			expectedPhase: v1.EndpointPhaseMODELDOWNLOADING,
			expectError:   false,
		},
		{
			name: "do not suppress NOT_STARTED (Ray app not present in state)",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Status = &v1.EndpointStatus{Phase: v1.EndpointPhaseRUNNING}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "NOT_STARTED",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {Name: "BACKEND", Status: dashboard.DeploymentStatusHealthy},
							},
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {Status: dashboard.ProxyStatusHealthy},
					},
				}, nil)
			},
			expectedPhase: v1.EndpointPhaseMODELDOWNLOADING,
			expectError:   false,
		},
		{
			name: "do not suppress when proxy is unhealthy (HTTP entry not serving)",
			inputEndpoint: func() *v1.Endpoint {
				ep := newEndpoint()
				ep.Status = &v1.EndpointStatus{Phase: v1.EndpointPhaseRUNNING}
				return ep
			},
			setupMock: func(mockDashboard *dashboardmocks.MockDashboardService) {
				existingApp := &dashboard.RayServeApplication{
					Name:        applicationName,
					RoutePrefix: "/production/chat-model",
					ImportPath:  "old.import.path",
					Args:        map[string]interface{}{"old": "config"},
				}

				mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
					Applications: map[string]dashboard.RayServeApplicationStatus{
						applicationName: {
							Status:            "DEPLOYING",
							DeployedAppConfig: existingApp,
							Deployments: map[string]dashboard.Deployment{
								"BACKEND": {Name: "BACKEND", Status: dashboard.DeploymentStatusHealthy},
							},
						},
					},
					Proxies: map[string]dashboard.ProxyStatus{
						"proxy-actor": {Status: dashboard.ProxyStatusUnhealthy},
					},
				}, nil)
			},
			expectedPhase: v1.EndpointPhaseMODELDOWNLOADING,
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockDashboard := dashboardmocks.NewMockDashboardService(t)
			if tt.setupMock != nil {
				tt.setupMock(mockDashboard)
			}

			dashboard.NewDashboardService = func(dashboardUrl string) dashboard.DashboardService {
				return mockDashboard
			}

			o := &RayOrchestrator{
				cluster: &v1.Cluster{
					Metadata: &v1.Metadata{Name: "test-cluster"},
					Spec: &v1.ClusterSpec{
						Version: "v1.0.0",
						Config:  &v1.ClusterConfig{},
					},
					Status: &v1.ClusterStatus{
						Initialized:  true,
						DashboardURL: "http://ray-dashboard.example.com:8265",
					},
				},
			}

			endpoint := tt.inputEndpoint()
			status, err := o.GetEndpointStatus(endpoint)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.Equal(t, tt.expectedPhase, status.Phase)
				if tt.expectCurrentModelHash {
					require.NotNil(t, status.ModelDownloadCompletedHash)
					assert.Equal(t, endpointModelHashForTest(t, endpoint), *status.ModelDownloadCompletedHash)
				}
				if tt.expectedModelDownloadHash != nil {
					require.NotNil(t, status.ModelDownloadCompletedHash)
					assert.Equal(t, *tt.expectedModelDownloadHash, *status.ModelDownloadCompletedHash)
				}
				if tt.expectModelDownloadHashEmpty {
					require.NotNil(t, status.ModelDownloadCompletedHash)
					assert.Empty(t, *status.ModelDownloadCompletedHash)
				}
				if tt.expectModelDownloadHashNil {
					assert.Nil(t, status.ModelDownloadCompletedHash)
				}
				if tt.expectEmptyErrorMsg {
					assert.Empty(t, status.ErrorMessage)
				}
				if tt.expectErrorMsg != "" {
					assert.Contains(t, status.ErrorMessage, tt.expectErrorMsg)
				}
				assert.NoError(t, err)
			}

			mockDashboard.AssertExpectations(t)
		})
	}
}

// TestRayOrchestrator_prepareOrchestratorContextForPauseDelete_ToleratesMissingDeps
// verifies that the lite preparation does NOT fetch engine/model-registry/
// image-registry from storage — this is what lets pause/delete on Ray
// succeed when the model registry has been removed.
func TestRayOrchestrator_prepareOrchestratorContextForPauseDelete_ToleratesMissingDeps(t *testing.T) {
	// dashboard.NewDashboardService is a package-level mockable factory other
	// tests in this package overwrite without restoration. Pin it for this
	// test so the result does not leak in from prior runs.
	prevFactory := dashboard.NewDashboardService
	mockDashboard := dashboardmocks.NewMockDashboardService(t)
	dashboard.NewDashboardService = func(string) dashboard.DashboardService { return mockDashboard }
	t.Cleanup(func() { dashboard.NewDashboardService = prevFactory })

	cluster := v1.Cluster{
		Metadata: &v1.Metadata{Name: "test-cluster"},
		Spec:     &v1.ClusterSpec{Type: v1.SSHClusterType, Version: "v1.1.0"},
		Status: &v1.ClusterStatus{
			Phase:        v1.ClusterPhaseRunning,
			DashboardURL: "http://127.0.0.1:8265",
		},
	}

	mockStorage := storagemocks.NewMockStorage(t)
	mockStorage.On("ListCluster", mock.Anything).Return([]v1.Cluster{cluster}, nil)
	// Intentionally do NOT mock ListEngine / ListModelRegistry / ListImageRegistry:
	// if the lite path calls them, mockery will fail the test on AssertExpectations.

	o := &RayOrchestrator{cluster: &cluster, storage: mockStorage}
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{Name: "ep1", Workspace: "default"},
		Spec: &v1.EndpointSpec{
			Cluster:  "test-cluster",
			Replicas: v1.ReplicaSpec{Num: pointy.Int(0)},
			Model:    &v1.ModelSpec{Registry: "removed-registry", Name: "anything"},
		},
	}

	ctx, err := o.prepareOrchestratorContextForPauseDelete(endpoint)
	require.NoError(t, err)
	require.NotNil(t, ctx)
	assert.NotNil(t, ctx.Cluster)
	assert.NotNil(t, ctx.rayService)
	assert.Nil(t, ctx.ModelRegistry, "lite path must not fetch ModelRegistry")
	assert.Nil(t, ctx.Engine, "lite path must not fetch Engine")
	assert.Nil(t, ctx.ImageRegistry, "lite path must not fetch ImageRegistry")

	// Negative assertions — confirm the unlisted methods were never called.
	mockStorage.AssertNotCalled(t, "ListEngine", mock.Anything)
	mockStorage.AssertNotCalled(t, "ListModelRegistry", mock.Anything)
	mockStorage.AssertNotCalled(t, "ListImageRegistry", mock.Anything)
}

func TestRayOrchestrator_prepareOrchestratorContextForPauseDelete_ClusterNotFound(t *testing.T) {
	mockStorage := storagemocks.NewMockStorage(t)
	mockStorage.On("ListCluster", mock.Anything).Return([]v1.Cluster{}, nil)

	o := &RayOrchestrator{storage: mockStorage}
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{Name: "ep1", Workspace: "default"},
		Spec:     &v1.EndpointSpec{Cluster: "missing-cluster"},
	}

	_, err := o.prepareOrchestratorContextForPauseDelete(endpoint)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deploy cluster")
}

func TestRayOrchestrator_prepareOrchestratorContextForPauseDelete_NoDashboardURL(t *testing.T) {
	cluster := v1.Cluster{
		Metadata: &v1.Metadata{Name: "test-cluster"},
		Spec:     &v1.ClusterSpec{Type: v1.SSHClusterType, Version: "v1.1.0"},
		Status:   &v1.ClusterStatus{Phase: v1.ClusterPhaseRunning, DashboardURL: ""},
	}
	mockStorage := storagemocks.NewMockStorage(t)
	mockStorage.On("ListCluster", mock.Anything).Return([]v1.Cluster{cluster}, nil)

	o := &RayOrchestrator{storage: mockStorage}
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{Name: "ep1", Workspace: "default"},
		Spec:     &v1.EndpointSpec{Cluster: "test-cluster"},
	}

	_, err := o.prepareOrchestratorContextForPauseDelete(endpoint)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dashboard URL")
}

// The API admits endpoints that name no model registry, so the deploy path has to
// render one. Every registry-shaped step below would otherwise nil-deref, leaving
// such an endpoint permanently stuck in reconcile.
func TestEndpointToApplication_WithoutModelRegistry(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{Workspace: "production", Name: "ocr"},
		Spec: &v1.EndpointSpec{
			Engine:            &v1.EndpointEngineSpec{Engine: "flex", Version: "1.0.0"},
			Resources:         &v1.ResourceSpec{Accelerator: map[string]string{}},
			DeploymentOptions: map[string]interface{}{},
			Model:             &v1.ModelSpec{Name: "packaged-ocr", Version: "v2"},
		},
	}

	app, err := EndpointToApplication(endpoint, &v1.Cluster{}, nil, nil, nil, &acceleratormocks.MockManager{})

	require.NoError(t, err)

	modelArgs, ok := app.Args["model"].(map[string]interface{})
	require.True(t, ok)

	assert.Equal(t, "packaged-ocr", modelArgs["name"])
	// No registry type to branch on, and no version suffix to disambiguate
	// against: the engine serves the bare name.
	assert.Equal(t, "", modelArgs["registry_type"])
	assert.Equal(t, "packaged-ocr", modelArgs["serve_name"])
	// Registry-specific placement never ran, so no path was invented.
	assert.NotContains(t, modelArgs, "registry_path")
}

// NEU-633: an Endpoint that omits spec.model entirely (not just an empty
// ModelSpec) for an engine that ships its own model, e.g. Flex. Before the
// fix EndpointToApplication panicked dereferencing endpoint.Spec.Model.
func TestEndpointToApplication_WithoutModel(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{Workspace: "production", Name: "flex-endpoint"},
		Spec: &v1.EndpointSpec{
			Engine:            &v1.EndpointEngineSpec{Engine: "flex", Version: "1.0.0"},
			Resources:         &v1.ResourceSpec{Accelerator: map[string]string{}},
			DeploymentOptions: map[string]interface{}{},
		},
	}

	app, err := EndpointToApplication(endpoint, &v1.Cluster{}, nil, nil, nil, &acceleratormocks.MockManager{})

	require.NoError(t, err)

	modelArgs, ok := app.Args["model"].(map[string]interface{})
	require.True(t, ok)

	assert.Equal(t, "", modelArgs["registry_type"])
	assert.NotContains(t, modelArgs, "name")
	assert.NotContains(t, modelArgs, "serve_name")
	assert.NotContains(t, modelArgs, "registry_path")
}

// The ModelScope deploy path through the Ray (SSH cluster) orchestrator. The
// Kubernetes orchestrator has the same test; both are here because the two
// build their model args independently and a fix applied to one has silently
// missed the other before.
func TestEndpointToApplication_ModelScope(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{Workspace: "default", Name: "ms-endpoint"},
		Spec: &v1.EndpointSpec{
			Engine:            &v1.EndpointEngineSpec{Engine: "llama-cpp", Version: "0.3.7"},
			Resources:         &v1.ResourceSpec{Accelerator: map[string]string{}},
			DeploymentOptions: map[string]interface{}{},
			Model: &v1.ModelSpec{
				Name:    "Qwen/Qwen2.5-0.5B-Instruct-GGUF",
				File:    "*q2_k.gguf",
				Version: v1.LatestVersion,
				Task:    "text-generation",
			},
		},
	}

	modelRegistry := &v1.ModelRegistry{
		Metadata: &v1.Metadata{Name: "public-model-scope"},
		Spec: &v1.ModelRegistrySpec{
			Type:        v1.ModelScopeModelRegistryType,
			Url:         "https://www.modelscope.cn/",
			Credentials: "ms-token",
		},
	}

	app, err := EndpointToApplication(endpoint, &v1.Cluster{}, modelRegistry, nil, nil,
		&acceleratormocks.MockManager{})
	require.NoError(t, err)

	modelArgs, ok := app.Args["model"].(map[string]interface{})
	require.True(t, ok, "the application must carry model args")

	// The repository the downloader will fetch. Before NEU-689 this path was
	// refused outright, and before the refusal existed it fell through the
	// switch leaving registry_path empty — an application with no model to load.
	assert.Equal(t, "Qwen/Qwen2.5-0.5B-Instruct-GGUF", modelArgs["registry_path"])
	// endpointModelRegistryType renders the kind as a bare string, which is what
	// the downloader's --registry_type is built from.
	assert.Equal(t, string(v1.ModelScopeModelRegistryType), modelArgs["registry_type"])
	// "latest" is normalised away so the downloader omits Revision and the hub
	// resolves its own default branch ("master", not "main").
	assert.Equal(t, "", modelArgs["version"])
	// The served model id carries no revision suffix, matching Hugging Face.
	assert.Equal(t, "Qwen/Qwen2.5-0.5B-Instruct-GGUF", modelArgs["serve_name"])

	env, ok := app.RuntimeEnv["env_vars"].(map[string]string)
	require.True(t, ok)
	assert.Equal(t, "https://www.modelscope.cn", env[v1.ModelScopeEndpointEnv])
	assert.Equal(t, "ms-token", env[v1.ModelScopeTokenEnv])
	// A ModelScope credential must never be presented as a Hugging Face one.
	assert.NotContains(t, env, v1.HFTokenEnv)
	assert.NotContains(t, env, v1.HFEndpoint)
}

// Hugging Face regression guard (acceptance criterion 3): adding the ModelScope
// case must not have changed anything on the path that already worked.
func TestEndpointToApplication_HuggingFaceUnchangedByModelScopeSupport(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{Workspace: "default", Name: "hf-endpoint"},
		Spec: &v1.EndpointSpec{
			Engine:            &v1.EndpointEngineSpec{Engine: "vllm", Version: "0.5.0"},
			Resources:         &v1.ResourceSpec{Accelerator: map[string]string{}},
			DeploymentOptions: map[string]interface{}{},
			Model:             &v1.ModelSpec{Name: "Qwen/Qwen3-8B", Version: "main"},
		},
	}

	modelRegistry := &v1.ModelRegistry{
		Metadata: &v1.Metadata{Name: "public-hugging-face"},
		Spec: &v1.ModelRegistrySpec{
			Type:        v1.HuggingFaceModelRegistryType,
			Url:         "https://huggingface.co/",
			Credentials: "hf-token",
		},
	}

	app, err := EndpointToApplication(endpoint, &v1.Cluster{}, modelRegistry, nil, nil,
		&acceleratormocks.MockManager{})
	require.NoError(t, err)

	modelArgs := app.Args["model"].(map[string]interface{})
	assert.Equal(t, "Qwen/Qwen3-8B", modelArgs["registry_path"])
	// Passed through verbatim, as before — HF does its own default-branch handling.
	assert.Equal(t, "main", modelArgs["version"])

	env := app.RuntimeEnv["env_vars"].(map[string]string)
	assert.Equal(t, "https://huggingface.co", env[v1.HFEndpoint])
	assert.Equal(t, "hf-token", env[v1.HFTokenEnv])
	assert.NotContains(t, env, v1.ModelScopeEndpointEnv)
	assert.NotContains(t, env, v1.ModelScopeTokenEnv)
}

func TestRayOrchestratorValidateDependenciesByClusterPhase(t *testing.T) {
	cases := []struct {
		phase        v1.ClusterPhase
		wantNotReady bool
	}{
		{phase: v1.ClusterPhaseRunning},
		{phase: v1.ClusterPhaseUpdating},
		{phase: v1.ClusterPhaseUpgrading, wantNotReady: true},
		{phase: v1.ClusterPhaseFailed, wantNotReady: true},
	}

	for _, tc := range cases {
		t.Run(string(tc.phase), func(t *testing.T) {
			endpoint := &v1.Endpoint{Metadata: &v1.Metadata{Name: "endpoint", Workspace: "workspace"}}
			o, ctx := newTestRayOrchestratorCtx(nil, nil, endpoint, nil)
			ctx.ImageRegistry = &v1.ImageRegistry{Status: &v1.ImageRegistryStatus{Phase: v1.ImageRegistryPhaseCONNECTED}}
			ctx.Cluster.Status.Phase = tc.phase

			err := o.validateDependencies(ctx)
			if tc.wantNotReady {
				require.Error(t, err)
				assert.True(t, isDependencyNotReady(err))
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestRayOrchestratorKeepDeployedOnUnreadyDependency(t *testing.T) {
	endpoint := &v1.Endpoint{Metadata: &v1.Metadata{Name: "chat-model", Workspace: "production"}}
	notReady := dependencyNotReadyf("model registry %s not ready", "production/registry")

	newContext := func(apps map[string]dashboard.RayServeApplicationStatus, getErr error) *OrchestratorContext {
		mockDashboard := &dashboardmocks.MockDashboardService{}
		mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
			Applications: apps,
		}, getErr)

		return &OrchestratorContext{
			Endpoint:   endpoint,
			rayService: mockDashboard,
			logger:     klog.Background(),
		}
	}
	deployed := map[string]dashboard.RayServeApplicationStatus{
		EndpointToServeApplicationName(endpoint): {Status: "RUNNING"},
	}

	t.Run("keeps an existing application while a dependency is not ready", func(t *testing.T) {
		assert.True(t, (&RayOrchestrator{}).keepDeployedOnUnreadyDependency(newContext(deployed, nil), notReady))
	})

	t.Run("fails an endpoint that was never deployed", func(t *testing.T) {
		assert.False(t, (&RayOrchestrator{}).keepDeployedOnUnreadyDependency(
			newContext(map[string]dashboard.RayServeApplicationStatus{}, nil), notReady))
	})

	t.Run("fails when the applications cannot be listed", func(t *testing.T) {
		assert.False(t, (&RayOrchestrator{}).keepDeployedOnUnreadyDependency(
			newContext(nil, errors.New("dashboard unreachable")), notReady))
	})

	t.Run("fails on a misconfiguration even when deployed", func(t *testing.T) {
		assert.False(t, (&RayOrchestrator{}).keepDeployedOnUnreadyDependency(
			newContext(deployed, nil), errors.New("deploy cluster is not ssh type")))
	})
}

func TestRayOrchestrator_EndpointReadyReplicas(t *testing.T) {
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{Workspace: "production", Name: "chat-model"},
		Spec: &v1.EndpointSpec{
			Model:    &v1.ModelSpec{Registry: "reg", Name: "m", Version: "v1"},
			Replicas: v1.ReplicaSpec{Num: pointy.Int(2)},
		},
	}
	appName := EndpointToServeApplicationName(endpoint)

	for _, tc := range []struct {
		name      string
		appStatus dashboard.RayServeApplicationStatus
		wantPhase v1.EndpointPhase
		wantReady int
	}{
		{
			name: "cold start with STARTING backend replica reports 0 ready",
			appStatus: dashboard.RayServeApplicationStatus{
				Status: dashboard.ApplicationStatusDeploying,
				Deployments: map[string]dashboard.Deployment{
					"Controller": {Status: dashboard.DeploymentStatusHealthy, Replicas: []dashboard.Replica{{ReplicaID: "c1", State: dashboard.ReplicaStateRunning}}},
					"Backend":    {Status: "UPDATING", Replicas: []dashboard.Replica{{ReplicaID: "b1", State: "STARTING"}}},
				},
			},
			wantPhase: v1.EndpointPhaseDEPLOYING,
			wantReady: 0,
		},
		{
			name: "scale up with 1 RUNNING and 1 STARTING backend replica reports 1 ready",
			appStatus: dashboard.RayServeApplicationStatus{
				Status: dashboard.ApplicationStatusDeploying,
				Deployments: map[string]dashboard.Deployment{
					"Controller": {Status: dashboard.DeploymentStatusHealthy, Replicas: []dashboard.Replica{{ReplicaID: "c1", State: dashboard.ReplicaStateRunning}}},
					"Backend": {Status: "UPDATING", Replicas: []dashboard.Replica{
						{ReplicaID: "b1", State: dashboard.ReplicaStateRunning},
						{ReplicaID: "b2", State: "STARTING"},
					}},
				},
			},
			wantPhase: v1.EndpointPhaseDEPLOYING,
			wantReady: 1,
		},
		{
			name: "running reports ready replicas",
			appStatus: dashboard.RayServeApplicationStatus{
				Status: dashboard.ApplicationStatusRunning,
				Deployments: map[string]dashboard.Deployment{
					"Controller": {Status: dashboard.DeploymentStatusHealthy, Replicas: []dashboard.Replica{{ReplicaID: "c1", State: dashboard.ReplicaStateRunning}}},
					"Backend": {Status: dashboard.DeploymentStatusHealthy, Replicas: []dashboard.Replica{
						{ReplicaID: "b1", State: dashboard.ReplicaStateRunning},
						{ReplicaID: "b2", State: dashboard.ReplicaStateRunning},
					}},
				},
			},
			wantPhase: v1.EndpointPhaseRUNNING,
			wantReady: 2,
		},
		{
			name: "failed application still reports observed ready replicas",
			appStatus: dashboard.RayServeApplicationStatus{
				Status: dashboard.ApplicationStatusDeployFailed,
				Deployments: map[string]dashboard.Deployment{
					"Controller": {Status: dashboard.DeploymentStatusHealthy, Replicas: []dashboard.Replica{{ReplicaID: "c1", State: dashboard.ReplicaStateRunning}}},
					"Backend": {Status: dashboard.DeploymentStatusHealthy, Replicas: []dashboard.Replica{
						{ReplicaID: "b1", State: dashboard.ReplicaStateRunning},
						{ReplicaID: "b2", State: dashboard.ReplicaStateRunning},
					}},
				},
			},
			wantPhase: v1.EndpointPhaseFAILED,
			wantReady: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockDashboard := dashboardmocks.NewMockDashboardService(t)
			mockDashboard.On("GetServeApplications").Return(&dashboard.RayServeApplicationsResponse{
				Applications: map[string]dashboard.RayServeApplicationStatus{appName: tc.appStatus},
				Proxies:      map[string]dashboard.ProxyStatus{"proxy": {Status: dashboard.ProxyStatusHealthy}},
			}, nil)
			prevFactory := dashboard.NewDashboardService
			dashboard.NewDashboardService = func(string) dashboard.DashboardService { return mockDashboard }
			t.Cleanup(func() { dashboard.NewDashboardService = prevFactory })

			o := &RayOrchestrator{
				cluster: &v1.Cluster{
					Metadata: &v1.Metadata{Name: "c", Workspace: "production"},
					Spec:     &v1.ClusterSpec{Type: v1.SSHClusterType},
					Status:   &v1.ClusterStatus{DashboardURL: "http://127.0.0.1:8265"},
				},
			}
			status, err := o.GetEndpointStatus(endpoint)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPhase, status.Phase)
			gotReady := 0
			if status.Resources != nil {
				gotReady = status.Resources.ReadyReplicas
			}
			assert.Equal(t, tc.wantReady, gotReady)
		})
	}
}
