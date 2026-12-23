package dbtest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestClusterCordonPermissions(t *testing.T) {
	db := GetTestDB(t)
	const policy = `[{"name":"worker","disable":true,"cordon_devices":["GPU-a"]}]`
	for _, test := range []struct {
		name        string
		permissions []string
		delete      bool
		denied      bool
	}{
		{"editor can set and clear policies", []string{"cluster:read", "cluster:update"}, false, false},
		{"reader cannot change policies", []string{"cluster:read"}, false, true},
		{"editor cannot delete", []string{"cluster:read", "cluster:update"}, true, true},
		{"delete permission covers a cordoned cluster", []string{"cluster:read", "cluster:delete"}, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			user := rawUser(t, db, "cordon")
			role := customRole(t, db, test.permissions...)
			var id int
			err := asUser(t, db, user, func(tx *sql.Tx) {
				_, err := insertRoleAssignment(tx, roleAssignment{UserID: user, Workspace: "default", Role: role, SubjectKind: "User"})
				require.NoError(t, err)
				require.NoError(t, tx.QueryRow(`INSERT INTO api.clusters (api_version, kind, metadata, spec)
					VALUES ('v1', 'Cluster', json_populate_record(NULL::api.metadata, json_build_object('name',$1::text,'workspace','default')),
						json_populate_record(NULL::api.cluster_spec, '{"type":"kubernetes","image_registry":"registry","version":"v1.4.0",
							"config":{"kubernetes_config":{"kubeconfig":"xxxx","router":{"replicas":1,"resources":{"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}},
							"accelerator_virtualization":{"enabled":true}}'))
					RETURNING id`, newOrgName("worker")).Scan(&id))
				if test.delete {
					mustTxExec(t, tx, `UPDATE api.clusters SET spec.nodes = $1 WHERE id = $2`, policy, id)
				}
			}, func(tx *sql.Tx) error {
				if test.delete {
					var deleted bool
					err := tx.QueryRow(`UPDATE api.clusters SET metadata.deletion_timestamp = now()
						WHERE id = $1 RETURNING (metadata).deletion_timestamp IS NOT NULL`, id).Scan(&deleted)
					if err == nil {
						require.True(t, deleted)
					}
					return err
				}
				for _, nodes := range []string{policy, `[]`} {
					var stored string
					if err := tx.QueryRow(`UPDATE api.clusters SET spec.nodes = $1 WHERE id = $2 RETURNING (spec).nodes`, nodes, id).Scan(&stored); err != nil {
						return err
					}
					require.JSONEq(t, nodes, stored)
				}
				return nil
			})
			if test.denied {
				var dbErr *pq.Error
				require.ErrorAs(t, err, &dbErr)
				require.Equal(t, pq.ErrorCode("42501"), dbErr.Code)
				require.Contains(t, dbErr.Message, "row-level security")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestClusterCordonSpecReplacement(t *testing.T) {
	ctx := context.Background()
	tx, err := GetTestDB(t).BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx, `CREATE TEMP TABLE cordon_updates (spec api.cluster_spec);
		CREATE TRIGGER preserve_cluster_nodes BEFORE UPDATE OF spec ON cordon_updates
		FOR EACH ROW EXECUTE FUNCTION api.preserve_cluster_nodes();
		INSERT INTO cordon_updates SELECT json_populate_record(NULL::api.cluster_spec,
			'{"nodes":[{"name":"worker","cordon_devices":["GPU-a"]}]}'::json)`)
	require.NoError(t, err)

	for _, test := range []struct{ spec, expected string }{
		{`{"version":"v1.3.2"}`, `[{"name":"worker","cordon_devices":["GPU-a"]}]`},
		{`{"version":"v1.3.2","nodes":null}`, `[{"name":"worker","cordon_devices":["GPU-a"]}]`},
		{`{"version":"v1.3.2","nodes":[]}`, `[]`},
	} {
		var nodes, version string
		err = tx.QueryRowContext(ctx, `UPDATE cordon_updates
			SET spec=json_populate_record(NULL::api.cluster_spec, $1::json)
			RETURNING (spec).nodes, (spec).version`, test.spec).Scan(&nodes, &version)
		require.NoError(t, err)
		require.JSONEq(t, test.expected, nodes)
		require.Equal(t, "v1.3.2", version)
	}
}
