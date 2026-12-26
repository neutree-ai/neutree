package dbtest

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestModelSource covers the NEU-782 model source.
//
// It is stored PER MODEL, in spec.model_sources keyed by the client-facing model
// name, and only on external endpoints. One external endpoint routinely fronts
// models of different origin (one upstream pointing at an internal endpoint,
// another at a public API), and a model may even have targets on several
// upstreams, so neither the endpoint nor the upstream resolves to one source
// per model.
//
// An internal endpoint's source is derived as 'self-hosted'. An external
// endpoint may store the same value for a model that fronts one, and derives it
// for a model reached through an endpoint_ref upstream.
func TestModelSource(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	const (
		ws          = "model-source-ws"
		ieName      = "ms-internal-ep"
		ieModel     = "ms-shared-model"
		eeMixed     = "ms-external-mixed"
		eeUnset     = "ms-external-unset"
		eeCustom    = "ms-external-custom"
		eeViaRef    = "ms-external-via-ref"
		eeViaRefSet = "ms-external-via-ref-set"

		refModel    = "ms-ref-model"
		refSetModel = "ms-ref-set-model"

		groupModel   = "ms-group-model"
		vendorModel  = "ms-vendor-model"
		groupSource  = "private-access"
		vendorSource = "third-party-public"
		customSource = "acme-research-lab"
	)

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DELETE FROM api.external_endpoints WHERE (metadata).workspace = $1", ws)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.endpoints WHERE (metadata).workspace = $1", ws)
	})

	if _, err := db.ExecContext(ctx, `
		INSERT INTO api.endpoints (api_version, kind, spec, metadata, status)
		VALUES (
			'v1',
			'Endpoint',
			ROW(
				'ms-cluster',
				ROW('ms-registry', $3::text, '', 'v1', '', NULL)::api.model_spec,
				ROW('vllm', 'v0.11.2')::api.endpoint_engine_spec,
				ROW('4', '2', NULL, '16')::api.resource_spec,
				ROW(1)::api.replica_spec,
				NULL, NULL, NULL, NULL,
				NULL
			)::api.endpoint_spec,
			ROW($1::text, NULL, $2::text, NULL, now(), now(), '{}'::json, '{}'::json)::api.metadata,
			jsonb_populate_record(NULL::api.endpoint_status, jsonb_build_object('served_models', jsonb_build_array($3::text)))
		)`, ieName, ws, ieModel); err != nil {
		t.Fatalf("insert internal endpoint: %v", err)
	}

	// insertEE registers an external endpoint exposing the given client-facing
	// models through one upstream, with the given spec.model_sources JSON.
	// endpointRef non-empty makes the upstream point at an internal endpoint
	// instead of a URL, which is what makes its models internal by construction.
	insertEEVia := func(name string, models []string, modelSources, endpointRef string) error {
		mapping := make([]string, 0, len(models))
		for _, m := range models {
			mapping = append(mapping, "'"+m+"', 'upstream-model'")
		}

		upstream := "ROW('https://upstream.example.com', NULL)::api.external_endpoint_upstream_spec, " +
			"ROW('bearer', 'cred')::api.external_endpoint_auth_spec"
		ref := "NULL"

		if endpointRef != "" {
			upstream = "NULL, NULL"
			ref = "'" + endpointRef + "'"
		}

		_, err := db.ExecContext(ctx, `
			INSERT INTO api.external_endpoints (api_version, kind, spec, metadata)
			VALUES (
				'v1',
				'ExternalEndpoint',
				ROW(
					ARRAY[
						ROW(
							`+upstream+`,
							jsonb_build_object(`+strings.Join(mapping, ", ")+`),
							`+ref+`,
							'up-1'
						)::api.external_endpoint_upstream_entry
					],
					30,
					NULL,
					$3::jsonb
				)::api.external_endpoint_spec,
				ROW($1::text, NULL, $2::text, NULL, now(), now(), '{}'::json, '{}'::json)::api.metadata
			)`, name, ws, modelSources)

		return err
	}

	insertEE := func(name string, models []string, modelSources string) error {
		return insertEEVia(name, models, modelSources, "")
	}

	// The headline case: ONE endpoint, TWO models, TWO different sources.
	if err := insertEE(eeMixed, []string{groupModel, vendorModel},
		`{"`+groupModel+`":"`+groupSource+`","`+vendorModel+`":"`+vendorSource+`"}`); err != nil {
		t.Fatalf("insert mixed-source external endpoint: %v", err)
	}

	if err := insertEE(eeUnset, []string{ieModel}, `{}`); err != nil {
		t.Fatalf("insert external endpoint without sources: %v", err)
	}

	// An upstream pointing at an internal endpoint: its models are internal by
	// construction, so the source is derived without the admin saying anything.
	if err := insertEEVia(eeViaRef, []string{refModel}, `{}`, ieName); err != nil {
		t.Fatalf("insert endpoint_ref-backed external endpoint: %v", err)
	}

	// ...and an explicit source still wins over that derivation.
	if err := insertEEVia(eeViaRefSet, []string{refSetModel},
		`{"`+refSetModel+`":"`+vendorSource+`"}`, ieName); err != nil {
		t.Fatalf("insert endpoint_ref-backed external endpoint with a source: %v", err)
	}

	// Extensibility: an unknown value must be accepted, since the enum is open
	// and a new source must not need a migration or a code change.
	if err := insertEE(eeCustom, []string{"ms-custom-model"},
		`{"ms-custom-model":"`+customSource+`"}`); err != nil {
		t.Fatalf("insert external endpoint with an unknown source: %v", err)
	}

	t.Run("self-hosted is accepted on an external endpoint", func(t *testing.T) {
		// An external endpoint can front a model this platform serves itself.
		if err := insertEE("ms-external-selfhosted", []string{"m"}, `{"m":"self-hosted"}`); err != nil {
			t.Fatalf("expected self-hosted to be accepted on an external endpoint, got %v", err)
		}
	})

	t.Run("a non-string source value is rejected", func(t *testing.T) {
		// The vocabulary is open, the TYPE is not: ->> renders 123 as text, so
		// without this the row stores and then fails to unmarshal into Go's
		// map[string]string on the next read.
		for _, bad := range []string{
			`{"m": 123}`,
			`{"m": true}`,
			`{"m": {"nested": "x"}}`,
			`{"m": ["a"]}`,
			`{"m": null}`,
		} {
			if err := insertEE("ms-external-badtype", []string{"m"}, bad); err == nil {
				_, _ = db.ExecContext(ctx,
					"DELETE FROM api.external_endpoints WHERE (metadata).name = 'ms-external-badtype'")
				t.Fatalf("expected %s to be rejected", bad)
			}
		}
	})

	t.Run("self-hosted is accepted on update too", func(t *testing.T) {
		if _, err := db.ExecContext(ctx, `
			UPDATE api.external_endpoints
			SET spec.model_sources = $2::jsonb
			WHERE (metadata).workspace = $1 AND (metadata).name = 'ms-external-selfhosted'`,
			ws, `{"m":"self-hosted"}`); err != nil {
			t.Fatalf("expected self-hosted to be accepted on update, got %v", err)
		}
	})

	t.Run("sources for models the endpoint no longer serves are dropped", func(t *testing.T) {
		// Nothing else prunes them, and the suggestion list is derived from the
		// sources in use — one deleted model would keep a value alive forever.
		if err := insertEE("ms-external-orphan", []string{"kept"},
			`{"kept":"`+vendorSource+`","gone":"retired-lab"}`); err != nil {
			t.Fatalf("insert: %v", err)
		}

		var stored string
		if err := db.QueryRowContext(ctx, `
			SELECT (spec).model_sources::text FROM api.external_endpoints
			WHERE (metadata).workspace = $1 AND (metadata).name = 'ms-external-orphan'`,
			ws).Scan(&stored); err != nil {
			t.Fatalf("read back: %v", err)
		}

		if strings.Contains(stored, "retired-lab") || strings.Contains(stored, "gone") {
			t.Fatalf("expected the orphaned entry to be dropped, got %s", stored)
		}

		if !strings.Contains(stored, vendorSource) {
			t.Fatalf("expected the live entry to survive, got %s", stored)
		}
	})

	t.Run("a spec with nothing readable to prune against is left alone", func(t *testing.T) {
		// Emptying the map there would compound a worse problem rather than fix
		// a stale entry.
		if _, err := db.ExecContext(ctx, `
			INSERT INTO api.external_endpoints (api_version, kind, spec, metadata)
			VALUES ('v1','ExternalEndpoint',
				ROW(NULL, 30, NULL, '{"orphan":"kept-anyway"}'::jsonb)::api.external_endpoint_spec,
				ROW('ms-external-nospec', NULL, $1::text, NULL, now(), now(), '{}'::json, '{}'::json)::api.metadata
			)`, ws); err != nil {
			t.Fatalf("insert: %v", err)
		}

		var stored string
		if err := db.QueryRowContext(ctx, `
			SELECT (spec).model_sources::text FROM api.external_endpoints
			WHERE (metadata).workspace = $1 AND (metadata).name = 'ms-external-nospec'`,
			ws).Scan(&stored); err != nil {
			t.Fatalf("read back: %v", err)
		}

		if !strings.Contains(stored, "kept-anyway") {
			t.Fatalf("expected the map to be left alone, got %s", stored)
		}
	})

	t.Run("per-model sources round-trip through the API (list + detail)", func(t *testing.T) {
		// spec.model_sources is a new composite attribute, so this asserts that
		// PostgREST and the Go client actually carry it end to end.
		s := NewTestStorage(t)

		ees, err := s.ListExternalEndpoint(storage.ListOption{
			Filters: []storage.Filter{
				{Column: "metadata->>workspace", Operator: "eq", Value: ws},
				{Column: "metadata->>name", Operator: "eq", Value: eeMixed},
			},
		})
		if err != nil {
			t.Fatalf("list external endpoints: %v", err)
		}

		if len(ees) != 1 {
			t.Fatalf("expected exactly one external endpoint, got %d", len(ees))
		}

		for _, tc := range []struct{ model, want string }{
			{groupModel, groupSource},
			{vendorModel, vendorSource},
		} {
			if got := v1.ModelSourceOfExternalEndpoint(&ees[0], tc.model); got != tc.want {
				t.Fatalf("list: model %s expected %q, got %q", tc.model, tc.want, got)
			}
		}

		detail, err := s.GetExternalEndpoint(strconv.Itoa(ees[0].ID))
		if err != nil {
			t.Fatalf("get external endpoint: %v", err)
		}

		if got := v1.ModelSourceOfExternalEndpoint(detail, vendorModel); got != vendorSource {
			t.Fatalf("detail: expected %q, got %q", vendorSource, got)
		}
	})

	t.Run("get_workspace_models resolves the source per model", func(t *testing.T) {
		rows, err := db.QueryContext(ctx, `
			SELECT model, source, endpoint_name, source_label
			FROM api.get_workspace_models($1)`, ws)
		if err != nil {
			t.Fatalf("get_workspace_models: %v", err)
		}
		defer rows.Close()

		type row struct {
			source string
			label  sql.NullString
		}

		// Keyed by endpoint+model, because one endpoint now yields several rows
		// that must not collapse into each other.
		got := map[string]row{}

		for rows.Next() {
			var model, source, endpoint string

			var label sql.NullString
			if err := rows.Scan(&model, &source, &endpoint, &label); err != nil {
				t.Fatalf("scan: %v", err)
			}

			got[endpoint+"|"+model] = row{source: source, label: label}
		}

		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}

		for _, tc := range []struct {
			key        string
			wantSource string
			wantLabel  sql.NullString
		}{
			// Derived, nothing stored.
			{ieName + "|" + ieModel, "endpoint", sql.NullString{String: "self-hosted", Valid: true}},
			// The headline case: two models of ONE endpoint resolving differently.
			{eeMixed + "|" + groupModel, "external_endpoint", sql.NullString{String: groupSource, Valid: true}},
			{eeMixed + "|" + vendorModel, "external_endpoint", sql.NullString{String: vendorSource, Valid: true}},
			// Unset reads as NULL, which the UI shows as its own group.
			{eeUnset + "|" + ieModel, "external_endpoint", sql.NullString{}},
			// An unknown value comes back verbatim.
			{eeCustom + "|ms-custom-model", "external_endpoint", sql.NullString{String: customSource, Valid: true}},
			// Fronting an internal endpoint derives self-hosted with nothing
			// stored.
			{eeViaRef + "|" + refModel, "external_endpoint", sql.NullString{String: "self-hosted", Valid: true}},
			// A stored self-hosted comes back as stored.
			{"ms-external-selfhosted|m", "external_endpoint", sql.NullString{String: "self-hosted", Valid: true}},
			// An explicit source still wins over that derivation.
			{eeViaRefSet + "|" + refSetModel, "external_endpoint", sql.NullString{String: vendorSource, Valid: true}},
		} {
			r, ok := got[tc.key]
			if !ok {
				t.Fatalf("row %s missing, got %v", tc.key, got)
			}

			if r.source != tc.wantSource {
				t.Fatalf("row %s: expected source %q, got %q", tc.key, tc.wantSource, r.source)
			}

			if r.label != tc.wantLabel {
				t.Fatalf("row %s: expected label %v, got %v", tc.key, tc.wantLabel, r.label)
			}
		}
	})
}

func insertServedModelsEndpoint(t *testing.T, db *sql.DB, name, workspace, status string, deleted bool) int {
	t.Helper()

	var id int
	require.NoError(t, db.QueryRow(`
		INSERT INTO api.endpoints (api_version, kind, metadata, spec, status)
		VALUES ('v1', 'Endpoint',
			jsonb_populate_record(NULL::api.metadata, jsonb_build_object(
				'name', $1::text, 'workspace', $2::text,
				'deletion_timestamp', CASE WHEN $4 THEN now() ELSE NULL END)),
			jsonb_populate_record(NULL::api.endpoint_spec, '{
				"cluster":"served-model-cluster",
				"model":{"registry":"served-registry","name":"deployment-model","version":"v1"},
				"engine":{"engine":"vllm","version":"v0.11.2"},
				"resources":{"cpu":"1","memory":"1"},
				"replicas":{"num":1}
			}'::jsonb),
			jsonb_populate_record(NULL::api.endpoint_status, $3::jsonb))
		RETURNING id`, name, workspace, status, deleted).Scan(&id))
	t.Cleanup(func() {
		_, _ = db.Exec("DELETE FROM api.endpoints WHERE id = $1", id)
	})

	return id
}

func TestEndpointServedModelsRoundTrip(t *testing.T) {
	db := GetTestDB(t)
	s := NewTestStorage(t)
	id := insertServedModelsEndpoint(t, db, "served-model-roundtrip", "default", `{"phase":"Running"}`, false)

	require.NoError(t, s.UpdateEndpoint(strconv.Itoa(id), &v1.Endpoint{
		Status: &v1.EndpointStatus{
			Phase:        v1.EndpointPhaseRUNNING,
			ServedModels: []string{"z-first-alias", "a-second-alias"},
		},
	}))
	got, err := s.GetEndpoint(strconv.Itoa(id))
	require.NoError(t, err)
	require.NotNil(t, got.Status)
	assert.Equal(t, []string{"z-first-alias", "a-second-alias"}, got.Status.ServedModels,
		"PostgREST must preserve the order reported by the engine")

	// An empty observation carries no candidates, exactly like an endpoint that
	// has never been probed, so the field is omitted rather than stored as [].
	require.NoError(t, s.UpdateEndpoint(strconv.Itoa(id), &v1.Endpoint{
		Status: &v1.EndpointStatus{Phase: v1.EndpointPhaseRUNNING, ServedModels: []string{}},
	}))
	got, err = s.GetEndpoint(strconv.Itoa(id))
	require.NoError(t, err)
	require.NotNil(t, got.Status)
	assert.Empty(t, got.Status.ServedModels)
}

func TestWorkspaceModelsUsesFirstServedModel(t *testing.T) {
	db := GetTestDB(t)
	const workspace = "served-model-options"

	cases := []struct {
		name      string
		workspace string
		status    string
		deleted   bool
	}{
		{"aliases", workspace, `{"served_models":["z-client-name","a-alias"]}`, false},
		{"not-observed", workspace, `{}`, false},
		{"empty", workspace, `{"served_models":[]}`, false},
		{"other-workspace", "served-model-other", `{"served_models":["other"]}`, false},
		{"deleted", workspace, `{"served_models":["deleted"]}`, true},
	}
	for _, tc := range cases {
		insertServedModelsEndpoint(t, db, tc.name, tc.workspace, tc.status, tc.deleted)
	}

	rows, err := db.Query(`SELECT model, source, endpoint_name, source_label FROM api.get_workspace_models($1)`, workspace)
	require.NoError(t, err)
	defer rows.Close()

	got := map[string]string{}
	for rows.Next() {
		var model, source, endpoint, label string
		require.NoError(t, rows.Scan(&model, &source, &endpoint, &label))
		assert.Equal(t, "endpoint", source)
		assert.Equal(t, "self-hosted", label)
		got[endpoint] = model
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]string{"aliases": "z-client-name"}, got)
}

func TestWorkspaceModelsListsModelRoutes(t *testing.T) {
	db := GetTestDB(t)
	const workspace = "model-routes-options"

	insert := func(name, spec string) {
		t.Helper()

		var id int
		require.NoError(t, db.QueryRow(`
			INSERT INTO api.external_endpoints (api_version, kind, metadata, spec)
			VALUES ('v1', 'ExternalEndpoint',
				jsonb_populate_record(NULL::api.metadata, jsonb_build_object('name', $1::text, 'workspace', $2::text)),
				jsonb_populate_record(NULL::api.external_endpoint_spec, $3::jsonb))
			RETURNING id`, name, workspace, spec).Scan(&id))
		t.Cleanup(func() {
			_, _ = db.Exec("DELETE FROM api.external_endpoints WHERE id = $1", id)
		})
	}

	// Routes supersede the mapping, so its "legacy" key is not listed.
	insert("routes", `{
		"upstreams": [
			{"name": "public", "upstream": {"url": "https://upstream.example.com"}, "model_mapping": {"legacy": "x"}},
			{"name": "local", "endpoint_ref": "some-endpoint", "model_mapping": {}}
		],
		"model_routes": [
			{"model": "routed", "targets": [{"upstream": "public", "upstream_model": "u"}]},
			{"model": "routed-local", "targets": [{"upstream": "local", "upstream_model": "u"}]},
			{"model": "routed-labelled", "targets": [{"upstream": "local", "upstream_model": "u"}]}
		],
		"model_sources": {"routed-labelled": "private-access"}
	}`)
	insert("mapping", `{
		"upstreams": [{"name": "public", "upstream": {"url": "https://upstream.example.com"}, "model_mapping": {"mapped": "x"}}]
	}`)

	rows, err := db.Query(`SELECT model, source, endpoint_name, source_label FROM api.get_workspace_models($1)`, workspace)
	require.NoError(t, err)
	defer rows.Close()

	got := map[string]string{}
	for rows.Next() {
		var model, source, endpoint string
		var label sql.NullString
		require.NoError(t, rows.Scan(&model, &source, &endpoint, &label))
		assert.Equal(t, "external_endpoint", source)
		got[endpoint+"|"+model] = label.String
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]string{
		"routes|routed":          "",
		"routes|routed-local":    "self-hosted",
		"routes|routed-labelled": "private-access",
		"mapping|mapped":         "",
	}, got)
}
