package dbtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func TestKubernetesClusterConfigValidation(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	t.Run("cluster kubeconfig is empty - error code 10021", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster with empty kubeconfig
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: kubeconfig is required for Kubernetes clusters")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10021"`) {
			t.Fatalf("expected error code 10021, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10021: %v", err)
	})

	t.Run("cluster router.replicas less than 1 - error code 10027", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster with router.replicas < 1
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes','{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 0, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: router.replicas must be at least 1")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10027"`) {
			t.Fatalf("expected error code 10027, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10027: %v", err)
	})

	t.Run("cluster router.replicas is not int - error code 10028", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster with router.replicas as string
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": "two", "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: router.replicas must be an integer")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10028"`) {
			t.Fatalf("expected error code 10027, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10028: %v", err)
	})

	t.Run("cluster router.resources missing - error code 10029", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster without router.resources
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "access_mode":"LoadBalancer"}}}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-resources', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: router.resources is required for Kubernetes clusters")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10029"`) {
			t.Fatalf("expected error code 10029, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10029: %v", err)
	})

	t.Run("cluster router.resources.cpu is missing - error code 10025", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster without router.resources.cpu
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"memory":"1Gi"}, "access_mode":"LoadBalancer"}}}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-resources', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: router.resources is required for Kubernetes clusters")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10025"`) {
			t.Fatalf("expected error code 10025, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10025: %v", err)
	})

	t.Run("cluster router.resources.cpu invalid - error code 10115", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster with router.resources.memory invalid
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1xxxx", "memory":"1Gi"}, "access_mode":"LoadBalancer"}}}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-resources', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: router.resources is required for Kubernetes clusters")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10115"`) {
			t.Fatalf("expected error code 10115, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10115: %v", err)
	})

	t.Run("cluster router.resources.memory is missing - error code 10026", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster without router.resources.memory
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1"}, "access_mode":"LoadBalancer"}}}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-resources', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: router.resources is required for Kubernetes clusters")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10026"`) {
			t.Fatalf("expected error code 10026, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10026: %v", err)
	})

	t.Run("cluster router.resources.memory invalid - error code 10114", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster with router.resources.memory invalid
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1", "memory":"1XXXX"}, "access_mode":"LoadBalancer"}}}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-resources', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: router.resources is required for Kubernetes clusters")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10114"`) {
			t.Fatalf("expected error code 10114, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10114: %v", err)
	})

	t.Run("cluster router.access_mode is missing - error code 10023", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster without router.access_mode
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"}}}}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-access-mode', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: router.access_mode is required for Kubernetes clusters")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10023"`) {
			t.Fatalf("expected error code 10023, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10023: %v", err)
	})

	t.Run("cluster modelcaches is not json array - error code 10201", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster with invalid modelcaches type
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}, "model_caches": "invalid_type"}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-modelcache', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: model_caches must be a JSON array")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10201"`) {
			t.Fatalf("expected error code 10201, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10201: %v", err)
	})

	t.Run("cluster modelcaches now only can config one - error code 10202", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster with multiple modelcaches
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}, "model_caches": [{"name": "cache1"}, {"name": "cache2"}]}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-modelcache', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: only one model_caches configuration is allowed")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10202"`) {
			t.Fatalf("expected error code 10202, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10202: %v", err)
	})

	t.Run("cluster modelcaches.name is required - error code 10203", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster with modelcaches.name missing
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}, "model_caches": [{}]}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-modelcache', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: model_caches.name is required")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10203"`) {
			t.Fatalf("expected error code 10203, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10203: %v", err)
	})

	t.Run("cluster modelcaches.name is 'default' - error code 10204", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster with modelcaches.name as 'default'
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}, "model_caches": [{"name": "default"}]}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-modelcache', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: model_caches.name must not be 'default'")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10204"`) {
			t.Fatalf("expected error code 10204, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10204: %v", err)
	})

	t.Run("cluster modelcaches.name with invalid characters - error code 10205", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert cluster with modelcaches.name having invalid characters
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}, "model_caches": [{"name": "Invalid_Name!"}]}'::jsonb, 'test-imageregistry', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-modelcache', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: model_caches.name contains invalid characters")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10205"`) {
			t.Fatalf("expected error code 10205, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10205: %v", err)
	})

	t.Run("cluster modelcaches.name cannot be modified - error code 10206", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Insert cluster with modelcaches
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}, "model_caches": [{"name": "cache-name-1"}]}'::jsonb, 'test-imageregistry-modelcache-update', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-modelcache-update', NULL, 'test-workspace-modelcache-update', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)
		if err != nil {
			t.Fatalf("failed to create test cluster: %v", err)
		}

		// Try to update the cluster with a different modelcaches.name
		_, err = tx.ExecContext(ctx, `
			UPDATE api.clusters
			SET spec = ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}, "model_caches": [{"name": "cache-name-2"}]}'::jsonb, 'test-imageregistry-modelcache-update', '', NULL::json, NULL::json)::api.cluster_spec
			WHERE (metadata).name = 'test-cluster-modelcache-update'
		`)

		if err == nil {
			t.Fatal("expected validation error: model_caches.name cannot be modified")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10206"`) {
			t.Fatalf("expected error code 10206, got: %v", err)
		}

		t.Logf("validation correctly blocked update with error code 10206: %v", err)
	})

	t.Run("cluster modelcaches.pvc.storageClassName cannot be modified - error code 10207", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Insert cluster with modelcaches having PVC storageClassName
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.clusters (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Cluster',
				ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}, "model_caches": [{"name": "cache-pvc", "pvc": {"storageClassName": "fast-storage", "resources": {"requests": {"storage": "10Gi"}}}}]}'::jsonb, 'test-imageregistry-pvc-update', '', NULL::json, NULL::json)::api.cluster_spec,
				ROW('test-cluster-pvc-update', NULL, 'test-workspace-pvc-update', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)
		if err != nil {
			t.Fatalf("failed to create test cluster: %v", err)
		}

		// Try to update the cluster with a different storageClassName
		_, err = tx.ExecContext(ctx, `
			UPDATE api.clusters
			SET spec = ROW('kubernetes', '{"kubernetes_config": {"kubeconfig":"xxxx", "router": {"replicas": 2, "resources": {"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}, "model_caches": [{"name": "cache-pvc", "pvc": {"storageClassName": "slow-storage", "resources": {"requests": {"storage": "10Gi"}}}}]}'::jsonb, 'test-imageregistry-pvc-update', '', NULL::json, NULL::json)::api.cluster_spec
			WHERE (metadata).name = 'test-cluster-pvc-update'
		`)

		if err == nil {
			t.Fatal("expected validation error: model_caches.pvc.storageClassName cannot be modified")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10207"`) {
			t.Fatalf("expected error code 10207, got: %v", err)
		}

		t.Logf("validation correctly blocked update with error code 10207: %v", err)
	})

}

func TestModelRegistryValidation(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	t.Run("model registry url required - error code 10035", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert model registry without URL
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.model_registries (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'ModelRegistry',
				ROW('hugging-face', NULL, NULL)::api.model_registry_spec,
				ROW('test-registry', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: spec.url is required")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10035"`) {
			t.Fatalf("expected error code 10035, got: %v", err)
		}

		if !strings.Contains(err.Error(), "spec.url is required") {
			t.Fatalf("expected error message 'spec.url is required', got: %v", err)
		}

		t.Logf("validation correctly blocked insert with error code 10035: %v", err)
	})

	t.Run("model registry url empty string - error code 10035", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Try to insert model registry with empty URL
		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.model_registries (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'ModelRegistry',
				ROW('hugging-face', '', NULL)::api.model_registry_spec,
				ROW('test-registry-empty', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`)

		if err == nil {
			t.Fatal("expected validation error: spec.url is required")
		}

		// Check that the error message contains the correct error code
		if !strings.Contains(err.Error(), `"code": "10035"`) {
			t.Fatalf("expected error code 10035, got: %v", err)
		}

		t.Logf("validation correctly blocked insert with empty URL: %v", err)
	})

	t.Run("model registry url valid - success", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Insert model registry with valid URL
		var registryID int
		err = tx.QueryRowContext(ctx, `
			INSERT INTO api.model_registries (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'ModelRegistry',
				ROW('hugging-face', 'https://registry.example.com', NULL)::api.model_registry_spec,
				ROW('test-registry-valid', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
			RETURNING id
		`).Scan(&registryID)

		if err != nil {
			t.Fatalf("failed to insert valid model registry: %v", err)
		}

		t.Logf("successfully inserted model registry with ID: %d", registryID)
	})
}

func TestEndpointAcceleratorValidation(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	// Helper to build endpoint INSERT with a given accelerator JSON literal
	buildInsert := func(acceleratorLiteral string) string {
		return fmt.Sprintf(`
			INSERT INTO api.endpoints (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Endpoint',
				ROW(
					'test-cluster',
					ROW('test-registry', 'test-model', '', 'v1', '', NULL)::api.model_spec,
					ROW('vllm', 'v0.11.2')::api.endpoint_engine_spec,
					ROW('4', '2', %s, '16')::api.resource_spec,
					ROW(1)::api.replica_spec,
					NULL,
					NULL,
					NULL,
					NULL
				)::api.endpoint_spec,
				ROW('test-ep-accel', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`, acceleratorLiteral)
	}

	t.Run("accelerator with nested object value - error code 10108", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		_, err = tx.ExecContext(ctx, buildInsert(`'{"type": "nvidia_gpu", "product_groups": {"Tesla-V100": 1, "Tesla-A100": 1}}'::json`))

		if err == nil {
			t.Fatal("expected validation error for nested object value in accelerator")
		}

		if !strings.Contains(err.Error(), `"code": "10108"`) {
			t.Fatalf("expected error code 10108, got: %v", err)
		}

		t.Logf("validation correctly blocked nested object: %v", err)
	})

	t.Run("accelerator with array value - error code 10108", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		_, err = tx.ExecContext(ctx, buildInsert(`'{"type": "nvidia_gpu", "products": ["Tesla-V100", "Tesla-A100"]}'::json`))

		if err == nil {
			t.Fatal("expected validation error for array value in accelerator")
		}

		if !strings.Contains(err.Error(), `"code": "10108"`) {
			t.Fatalf("expected error code 10108, got: %v", err)
		}

		t.Logf("validation correctly blocked array value: %v", err)
	})

	t.Run("accelerator with number value - error code 10108", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		_, err = tx.ExecContext(ctx, buildInsert(`'{"type": "nvidia_gpu", "count": 4}'::json`))

		if err == nil {
			t.Fatal("expected validation error for number value in accelerator")
		}

		if !strings.Contains(err.Error(), `"code": "10108"`) {
			t.Fatalf("expected error code 10108, got: %v", err)
		}

		t.Logf("validation correctly blocked number value: %v", err)
	})

	t.Run("accelerator is not a JSON object (array) - error code 10108", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		_, err = tx.ExecContext(ctx, buildInsert(`'["nvidia_gpu", "Tesla-V100"]'::json`))

		if err == nil {
			t.Fatal("expected validation error for array accelerator")
		}

		if !strings.Contains(err.Error(), `"code": "10108"`) {
			t.Fatalf("expected error code 10108, got: %v", err)
		}

		t.Logf("validation correctly blocked non-object accelerator: %v", err)
	})

	t.Run("accelerator with valid string values - success", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		_, err = tx.ExecContext(ctx, buildInsert(`'{"type": "nvidia_gpu", "product": "Tesla-V100"}'::json`))

		if err != nil {
			t.Fatalf("expected success for valid accelerator, got: %v", err)
		}

		t.Log("valid accelerator accepted successfully")
	})

	t.Run("accelerator is NULL - success", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		_, err = tx.ExecContext(ctx, buildInsert("NULL"))

		if err != nil {
			t.Fatalf("expected success for NULL accelerator, got: %v", err)
		}

		t.Log("NULL accelerator accepted successfully")
	})
}

// The database no longer requires spec.model.registry. Whether an
// endpoint needs one is decided by the API, not here.
func TestEndpointModelRegistryOptional(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	insert := func(registry string, name string) string {
		return fmt.Sprintf(`
			INSERT INTO api.endpoints (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Endpoint',
				ROW(
					'test-cluster',
					ROW('%s', '%s', '', 'v1', '', NULL)::api.model_spec,
					ROW('flex', 'v1')::api.endpoint_engine_spec,
					ROW('4', '2', NULL, '16')::api.resource_spec,
					ROW(1)::api.replica_spec,
					NULL,
					NULL,
					NULL,
					NULL
				)::api.endpoint_spec,
				ROW('test-ep-%s', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`, registry, name, name)
	}

	t.Run("endpoint without a model registry is accepted", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		if _, err = tx.ExecContext(ctx, insert("", "builtin-model")); err != nil {
			t.Fatalf("expected registry-less endpoint to be accepted, got: %v", err)
		}
	})

	t.Run("endpoint with a model registry is still accepted", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		if _, err = tx.ExecContext(ctx, insert("test-registry", "registry-model")); err != nil {
			t.Fatalf("expected registry-backed endpoint to be accepted, got: %v", err)
		}
	})
}

// Model name and version follow the registry out of the database.
// The name *format* stays here -- it does not depend on the engine.
func TestEndpointModelNameAndVersionOptional(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	insert := func(name, version, suffix string) string {
		return fmt.Sprintf(`
			INSERT INTO api.endpoints (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'Endpoint',
				ROW(
					'test-cluster',
					ROW('', '%s', '', '%s', '', NULL)::api.model_spec,
					ROW('flex', 'v1')::api.endpoint_engine_spec,
					ROW('4', '2', NULL, '16')::api.resource_spec,
					ROW(1)::api.replica_spec,
					NULL,
					NULL,
					NULL,
					NULL
				)::api.endpoint_spec,
				ROW('test-ep-%s', NULL, 'test-workspace', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
			)
		`, name, version, suffix)
	}

	run := func(t *testing.T, stmt string) error {
		t.Helper()

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		_, err = tx.ExecContext(ctx, stmt)

		return err
	}

	t.Run("endpoint with no model name or version is accepted", func(t *testing.T) {
		if err := run(t, insert("", "", "no-model")); err != nil {
			t.Fatalf("expected an endpoint without model name/version to be accepted, got: %v", err)
		}
	})

	t.Run("a name that is given is still format-checked - error code 10105", func(t *testing.T) {
		err := run(t, insert("Not A Valid Name", "", "bad-name"))
		if err == nil {
			t.Fatal("expected a format error for an invalid model name")
		}

		if !strings.Contains(err.Error(), `"code": "10105"`) {
			t.Fatalf("expected error code 10105, got: %v", err)
		}
	})

	t.Run("a well-formed name is accepted", func(t *testing.T) {
		if err := run(t, insert("Qwen/Qwen3-8B", "v1", "good-name")); err != nil {
			t.Fatalf("expected a well-formed model name to be accepted, got: %v", err)
		}
	})
}

func TestJobMetadataValidation(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	insert := func(name, workspace string) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.jobs (api_version, kind, spec, metadata)
			VALUES ('v1', 'Job',
				ROW('c1', 'busybox', ARRAY['true'], NULL, NULL, NULL, FALSE)::api.job_spec,
				ROW(NULLIF($1, ''), NULL, NULLIF($2, ''), NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata)
		`, name, workspace)

		return err
	}

	cases := []struct {
		name      string
		jobName   string
		workspace string
		wantCode  string
	}{
		{"valid", "job-valid", "test-workspace", ""},
		{"name missing", "", "test-workspace", "10001"},
		{"workspace missing", "job-no-ws", "", "10002"},
		{"name has uppercase", "Job-Upper", "test-workspace", "10003"},
		{"workspace has uppercase", "job-bad-ws", "Test-Workspace", "10005"},
		{"name too long", strings.Repeat("a", 64), "test-workspace", "10004"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := insert(tc.jobName, tc.workspace)

			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("expected success, got %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tc.wantCode) {
				t.Fatalf("expected error code %s, got %v", tc.wantCode, err)
			}
		})
	}

	t.Run("name is unique within a workspace only", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		createJob(t, tx, "job-unique", "job-uniq-a")
		createJob(t, tx, "job-unique", "job-uniq-b")

		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.jobs (api_version, kind, spec, metadata)
			VALUES ('v1', 'Job',
				ROW('c1', 'busybox', ARRAY['true'], NULL, NULL, NULL, FALSE)::api.job_spec,
				ROW('job-unique', NULL, 'job-uniq-a', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata)
		`)
		if err == nil || !strings.Contains(err.Error(), "jobs_name_workspace_unique_idx") {
			t.Fatalf("expected unique violation, got %v", err)
		}
	})
}

// status, id, name and workspace of a job select the object on the cluster, so
// only the control plane may set them. Runs through PostgREST because the
// trigger depends on the role PostgREST switches to.
func TestJobControlPlaneFields(t *testing.T) {
	db := GetTestDB(t)
	s := NewTestStorage(t)

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	token := tokenOf(t, createUserWithPermissions(t, tx, "job-fields", "job-fields@example.com",
		[]string{"job:read", "job:create", "job:update", "job:delete"}))

	if err = tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	one := func(t *testing.T, code int, body string) v1.Job {
		t.Helper()

		var jobs []v1.Job
		if code >= http.StatusBadRequest {
			t.Fatalf("request failed: %d %s", code, body)
		}

		if err := json.Unmarshal([]byte(body), &jobs); err != nil || len(jobs) != 1 {
			t.Fatalf("want one job, got %s (%v)", body, err)
		}

		return jobs[0]
	}

	const (
		spec    = `{"cluster": "c1", "image": "busybox", "command": ["true"]}`
		running = `"status": {"phase": "Running", "runtime_ref": "job-1"}`
	)

	create := func(t *testing.T, name, extra string) v1.Job {
		t.Helper()

		code, body := postgrestAs(t, token, http.MethodPost, "/jobs",
			`{"api_version": "v1", "kind": "Job", "metadata": {"name": "`+name+`", "workspace": "job-fields"}, "spec": `+spec+extra+`}`)

		return one(t, code, body)
	}
	path := func(job v1.Job) string { return "/jobs?id=eq." + strconv.Itoa(job.ID) }
	patch := func(job v1.Job, body string) (int, string) {
		return postgrestAs(t, token, http.MethodPatch, path(job), body)
	}

	t.Run("create ignores status and id", func(t *testing.T) {
		job := create(t, "job-fields-create", `, "id": 987654, `+running)

		if job.ID == 987654 || job.Status != nil && *job.Status != (v1.JobStatus{}) {
			t.Errorf("got id %d, status %+v", job.ID, job.Status)
		}
	})

	t.Run("update", func(t *testing.T) {
		job := create(t, "job-fields-update", "")

		stored := v1.JobStatus{Phase: v1.JobPhaseRUNNING, RuntimeRef: "job-" + strconv.Itoa(job.ID)}
		if err := s.UpdateJob(strconv.Itoa(job.ID), &v1.Job{Status: &stored}); err != nil {
			t.Fatalf("the control plane must be able to write status: %v", err)
		}

		code, body := patch(job, `{"status": {"phase": "Succeeded", "runtime_ref": "job-1"}}`)
		if got := one(t, code, body); got.Status == nil || *got.Status != stored {
			t.Errorf("a user write changed status: %+v", got.Status)
		}

		for name, body := range map[string]string{
			"id":        `{"id": 987655}`,
			"name":      `{"metadata": {"name": "job-fields-other", "workspace": "job-fields"}}`,
			"workspace": `{"metadata": {"name": "job-fields-update", "workspace": "job-fields-other"}}`,
		} {
			if code, resp := patch(job, body); code != http.StatusBadRequest || !strings.Contains(resp, "10346") {
				t.Errorf("changing %s: got %d %s", name, code, resp)
			}
		}

		// A client that sends back the whole object, with a status that is out
		// of date by now, can still cancel, relabel and delete.
		code, body = patch(job, `{"id": `+strconv.Itoa(job.ID)+`, "status": null,
			"metadata": {"name": "job-fields-update", "workspace": "job-fields", "labels": {"a": "b"}},
			"spec": {"cluster": "c1", "image": "busybox", "command": ["true"], "cancel": true}}`)
		if got := one(t, code, body); !got.Spec.Cancel || got.Metadata.Labels["a"] != "b" || got.Status == nil || *got.Status != stored {
			t.Errorf("cancel with the whole object: %s", body)
		}

		code, body = patch(job, `{"status": null, "metadata": {"name": "job-fields-update", "workspace": "job-fields",
			"deletion_timestamp": "2026-12-01T00:00:00Z", "annotations": {"neutree.ai/force-delete": "true"}}}`)
		if got := one(t, code, body); got.GetDeletionTimestamp() == "" || !v1.IsForceDelete(got.Metadata.Annotations) || *got.Status != stored {
			t.Errorf("force delete: %s", body)
		}

		// The rest of the delete flow is the controller's.
		stored.Phase = v1.JobPhaseDELETED
		if err := s.UpdateJob(strconv.Itoa(job.ID), &v1.Job{Status: &stored}); err != nil {
			t.Fatalf("mark deleted: %v", err)
		}

		if err := s.DeleteJob(strconv.Itoa(job.ID)); err != nil {
			t.Fatalf("delete: %v", err)
		}
	})
}
