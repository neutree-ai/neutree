package deploy

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestKubernetesDeployer_Apply(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	tests := []struct {
		name          string
		resourceName  string
		componentName string
		objects       *unstructured.UnstructuredList
		labels        map[string]string
		wantError     bool
	}{
		{
			name:          "apply without objects",
			resourceName:  "test-cluster",
			componentName: "router",
			objects:       nil,
			wantError:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			ctx := context.Background()

			applier := NewKubernetesDeployer(fakeClient, "default", tt.resourceName, tt.componentName)

			if tt.objects != nil {
				applier.WithNewObjects(tt.objects)
			}
			if tt.labels != nil {
				applier.WithLabels(tt.labels)
			}
			applier.WithLogger(klog.Background())

			_, err := applier.Apply(ctx)

			if tt.wantError {
				if err == nil {
					t.Errorf("Apply() error = nil, want error")
				}
				return
			}

			if err != nil {
				t.Fatalf("Apply() error = %v", err)
			}
		})
	}
}

func TestKubernetesDeployer_ApplyTransitionsToEmptyDesiredState(t *testing.T) {
	scheme := runtime.NewScheme()
	assert.NoError(t, corev1.AddToScheme(scheme))
	ctx := context.Background()
	fakeClient := &fakeApplyClient{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}

	vmagent := createTestDeployment("vmagent", "default", 1)
	initialObjects := &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*vmagent}}
	initial := NewKubernetesDeployer(fakeClient, "default", "test-cluster", "metrics").WithNewObjects(initialObjects)
	count, err := initial.Apply(ctx)
	assert.NoError(t, err)
	assert.Equal(t, 1, count)

	emptyObjects := &unstructured.UnstructuredList{}
	transition := NewKubernetesDeployer(fakeClient, "default", "test-cluster", "metrics").WithNewObjects(emptyObjects)
	count, err = transition.Apply(ctx)
	assert.NoError(t, err)
	assert.Equal(t, 1, count)
	assert.True(t, apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "vmagent"}, createTestDeployment("vmagent", "default", 1))))

	count, err = NewKubernetesDeployer(fakeClient, "default", "test-cluster", "metrics").WithNewObjects(emptyObjects).Apply(ctx)
	assert.NoError(t, err)
	assert.Equal(t, 0, count)
}

func TestKubernetesDeployer_Delete(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx := context.Background()

	resourceName := "test-cluster"
	componentName := "router"

	applier := NewKubernetesDeployer(fakeClient, "default", resourceName, componentName).
		WithLogger(klog.Background())

	// Test Delete without applying first (should not error)
	deleteFinished, err := applier.Delete(ctx)
	if err != nil {
		t.Fatalf("Delete() error = %v", err)
	}

	if !deleteFinished {
		t.Errorf("Delete() finished = %v, want true", deleteFinished)
	}
}

func TestKubernetesDeployer_WithMethods(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	objects := &unstructured.UnstructuredList{
		Items: []unstructured.Unstructured{
			{
				Object: map[string]interface{}{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]interface{}{
						"name":      "test",
						"namespace": "default",
					},
				},
			},
		},
	}

	labels := map[string]string{
		"app": "test",
	}

	logger := klog.Background()

	applier := NewKubernetesDeployer(fakeClient, "default", "resource", "component").
		WithNewObjects(objects).
		WithLabels(labels).
		WithLogger(logger)

	// Verify chain returns self
	if applier.newObjects != objects {
		t.Errorf("WithNewObjects() did not set objects")
	}
	if applier.labels["app"] != "test" {
		t.Errorf("WithLabels() did not set labels")
	}
	if applier.logger.GetSink() != logger.GetSink() {
		t.Errorf("WithLogger() did not set logger")
	}
}

func TestKubernetesDeployer_WithMutate(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	mutateCalled := false
	mutateFunc := func(obj *unstructured.Unstructured) error {
		mutateCalled = true
		// Add a custom annotation
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		annotations["custom"] = "value"
		obj.SetAnnotations(annotations)
		return nil
	}

	applier := NewKubernetesDeployer(fakeClient, "default", "resource", "component").
		WithMutate(mutateFunc)

	if applier.mutates == nil {
		t.Error("WithMutate() did not set mutates function")
	}

	// Test the mutate function
	testObj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata": map[string]interface{}{
				"name": "test-service",
			},
		},
	}

	err := applier.mutates[0](testObj)
	if err != nil {
		t.Fatalf("mutate() error = %v", err)
	}

	if !mutateCalled {
		t.Error("mutate function was not called")
	}

	annotations := testObj.GetAnnotations()
	if annotations["custom"] != "value" {
		t.Errorf("mutate function did not add annotation, got %v", annotations)
	}
}

func TestKubernetesDeployer_LabelsAppliedToObjects(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	objects := &unstructured.UnstructuredList{
		Items: []unstructured.Unstructured{
			{
				Object: map[string]interface{}{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]interface{}{
						"name":      "test-config",
						"namespace": "default",
					},
					"data": map[string]interface{}{
						"key": "value",
					},
				},
			},
		},
	}

	labels := map[string]string{
		"app":       "test-app",
		"component": "router",
	}

	applier := NewKubernetesDeployer(fakeClient, "default", "test-cluster", "router").
		WithNewObjects(objects).
		WithLabels(labels).
		WithLogger(klog.Background())

	// Verify mutate function was created
	if applier.mutates == nil {
		t.Error("WithLabels() did not create mutate function")
	}

	// Test mutate function
	testObj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata": map[string]interface{}{
				"name": "test-service",
			},
		},
	}

	err := applier.mutates[0](testObj)
	if err != nil {
		t.Fatalf("mutate() error = %v", err)
	}

	objLabels := testObj.GetLabels()
	for k, v := range labels {
		if objLabels[k] != v {
			t.Errorf("Object missing label %s=%s, got %v", k, v, objLabels)
		}
	}
}

func TestDeleteOwnedPreservesReplacementAndSnapshot(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	store := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx := context.Background()
	owner := map[string]string{"endpoint": "chat"}
	deployer := NewKubernetesDeployer(store, "default", "chat", "deployment")
	snapshot := `[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"settings","namespace":"default"}}]`
	require.NoError(t, deployer.configStore.Set(ctx, "default", "chat", "deployment", snapshot, map[string]string{"endpoint": "chat"}))
	replacement := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "settings", Namespace: "default", Labels: map[string]string{"endpoint": "other"},
	}}
	require.NoError(t, store.Create(ctx, replacement))
	deployer.WithOwnerLabels(owner)
	_, err := deployer.WithNewObjects(&unstructured.UnstructuredList{}).Apply(ctx)
	require.ErrorContains(t, err, "ownership label")
	finished, err := deployer.Delete(ctx)
	require.ErrorContains(t, err, "ownership label")
	require.False(t, finished)
	require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(replacement), &corev1.ConfigMap{}))
	stored, err := deployer.configStore.Get(ctx, "default", "chat", "deployment")
	require.NoError(t, err)
	require.Equal(t, snapshot, stored)
}

func TestKubernetesDeployer_DeleteCleansConfigMapOnSecondPass(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx := context.Background()

	resourceName := "test-endpoint"
	componentName := "deployment"

	// Pre-create a manifest ConfigMap (simulating prior Apply)
	store := NewConfigStore(fakeClient)
	testConfig := `[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"endpoint-cm","namespace":"default"},"data":{"key":"value"}}]`
	err := store.Set(ctx, "default", resourceName, componentName, testConfig, nil)
	if err != nil {
		t.Fatalf("Set() error = %v", err)
	}

	// Create the referenced resource so Delete finds it on first pass
	referencedCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "endpoint-cm", Namespace: "default"},
		Data:       map[string]string{"key": "value"},
	}
	if err := fakeClient.Create(ctx, referencedCM); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	applier := NewKubernetesDeployer(fakeClient, "default", resourceName, componentName).
		WithLogger(klog.Background())

	// First pass: resource exists at Get time → deleteFinished=false, CM not cleaned
	deleteFinished, err := applier.Delete(ctx)
	if err != nil {
		t.Fatalf("First Delete() error = %v", err)
	}
	if deleteFinished {
		t.Errorf("First Delete() finished = true, want false (resource existed at check time)")
	}

	// Second pass: resource is gone → deleteFinished=true, CM cleaned
	deleteFinished, err = applier.Delete(ctx)
	if err != nil {
		t.Fatalf("Second Delete() error = %v", err)
	}
	if !deleteFinished {
		t.Errorf("Second Delete() finished = false, want true")
	}

	// Verify the manifest ConfigMap was cleaned up
	cm := &corev1.ConfigMap{}
	err = fakeClient.Get(ctx, client.ObjectKey{
		Namespace: "default",
		Name:      "neutree-" + resourceName + "-" + componentName + "-config",
	}, cm)
	if !apierrors.IsNotFound(err) {
		t.Errorf("Expected NotFound error for deleted ConfigMap, got: %v", err)
	}
}

func TestKubernetesDeployer_ConfigSaved(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx := context.Background()

	resourceName := "test-cluster"
	componentName := "router"

	// Directly save a config using ConfigStore
	store := NewConfigStore(fakeClient)
	testConfig := `[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test-config","namespace":"default"}}]`
	err := store.Set(ctx, "default", resourceName, componentName, testConfig, nil)
	if err != nil {
		t.Fatalf("Set() error = %v", err)
	}

	// Verify config was saved
	savedConfig, err := store.Get(ctx, "default", resourceName, componentName)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	if savedConfig != testConfig {
		t.Errorf("Config not saved correctly, got %v, want %v", savedConfig, testConfig)
	}

	// Verify saved config is valid JSON
	var items []map[string]interface{}
	err = json.Unmarshal([]byte(savedConfig), &items)
	if err != nil {
		t.Errorf("Saved config is not valid JSON: %v", err)
	}

	if len(items) != 1 {
		t.Errorf("Saved config has %d items, want 1", len(items))
	}
}
