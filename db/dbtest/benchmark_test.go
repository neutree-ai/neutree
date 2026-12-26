package dbtest

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

var benchmarkUserPermissions = []string{
	"benchmark:read", "benchmark:create", "benchmark:update", "benchmark:delete", "endpoint:read", "dataset:read", "model:invoke",
}

// benchmarkEnv is a workspace with a running endpoint and a Ready dataset.
type benchmarkEnv struct {
	t         *testing.T
	db        *sql.DB
	workspace string
	endpoint  string
	dataset   string
}

func newBenchmarkEnv(t *testing.T) *benchmarkEnv {
	t.Helper()
	NewTestStorage(t) // waits for PostgREST

	e := &benchmarkEnv{t: t, db: GetTestDB(t), workspace: newOrgName("bm-ws"), endpoint: newOrgName("bm-ep"), dataset: newOrgName("bm-ds")}
	insertServedModelsEndpoint(t, e.db, e.endpoint, e.workspace, servedEndpointStatus("bm-model"), false)
	createDataset(t, e.db, e.dataset, e.workspace, validAccessLogSpec, `ROW('Ready',NULL,NULL,NULL,NULL,NULL,NULL,NULL)::api.dataset_status`)
	t.Cleanup(func() {
		_, _ = e.db.Exec(`DELETE FROM api.benchmarks WHERE (metadata).workspace = $1`, e.workspace)
		_, _ = e.db.Exec(`DELETE FROM api.datasets WHERE (metadata).workspace = $1`, e.workspace)
	})

	return e
}

func (e *benchmarkEnv) token(permissions ...string) string {
	e.t.Helper()

	user := rawUser(e.t, e.db, "bm-user")
	bindGlobal(e.t, e.db, user, customRole(e.t, e.db, permissions...))

	return tokenOf(e.t, user)
}

func (e *benchmarkEnv) spec() map[string]any {
	return map[string]any{"endpoint": e.endpoint, "dataset": e.dataset, "levels": []map[string]any{{"concurrency": 1}, {"concurrency": 8}}}
}

func (e *benchmarkEnv) create(token, name string, spec any, extra map[string]any) (int, string) {
	e.t.Helper()

	body := map[string]any{"api_version": "v1", "kind": "Benchmark", "metadata": map[string]any{"name": name, "workspace": e.workspace}, "spec": spec}
	for k, v := range extra {
		body[k] = v
	}

	return postgrestAs(e.t, token, http.MethodPost, "/benchmarks", mustJSON(body))
}

// exec runs a statement the way the control plane does.
func (e *benchmarkEnv) exec(query string, args ...any) error {
	e.t.Helper()

	return execAsServiceRole(e.t, e.db, func(tx *sql.Tx) error {
		_, err := tx.Exec(query, args...)
		return err
	})
}

// oneBenchmark returns a function so that it can take a (code, body) call.
func oneBenchmark(t *testing.T) func(code int, body string) v1.Benchmark {
	t.Helper()

	return func(code int, body string) v1.Benchmark {
		t.Helper()
		require.Less(t, code, 300, body)

		var rows []v1.Benchmark
		require.NoError(t, json.Unmarshal([]byte(body), &rows))
		require.Len(t, rows, 1)

		return rows[0]
	}
}

// requireAPIError compares the hint unless wantHint is empty.
func requireAPIError(t *testing.T, code int, body string, wantStatus int, wantCode, wantHint string) {
	t.Helper()

	var e struct{ Code, Hint string }
	_ = json.Unmarshal([]byte(body), &e)

	if code != wantStatus || e.Code != wantCode || (wantHint != "" && e.Hint != wantHint) {
		t.Fatalf("got %d %s, want %d %s with hint %q", code, body, wantStatus, wantCode, wantHint)
	}
}

func TestBenchmarkRLS(t *testing.T) {
	e := newBenchmarkEnv(t)
	owner := e.token(benchmarkUserPermissions...)
	id := oneBenchmark(t)(e.create(owner, "bm-rls", e.spec(), nil)).ID
	path := "/benchmarks?id=eq." + strconv.Itoa(id)

	// The filter and the order of the UI's list.
	list := path + "&status->>phase=is.null&order=metadata->creation_timestamp.desc,id.desc"
	oneBenchmark(t)(postgrestAs(t, owner, http.MethodGet, list, ""))

	outsider := e.token("endpoint:read", "dataset:read", "model:invoke")
	if _, body := postgrestAs(t, outsider, http.MethodGet, path, ""); body != "[]" {
		t.Errorf("a user without benchmark:read sees %s", body)
	}

	require.NoError(t, e.exec(`UPDATE api.benchmarks SET status.phase = 'Succeeded' WHERE id = $1`, id))

	if code, body := e.create(outsider, "bm-rls-2", e.spec(), nil); code != http.StatusForbidden || !strings.Contains(body, "row-level security") {
		t.Errorf("create without benchmark:create: %d %s", code, body)
	}

	// A hard delete would leave the gateway key behind.
	_, _ = postgrestAs(t, owner, http.MethodDelete, path, "")

	if _, body := postgrestAs(t, owner, http.MethodGet, path, ""); body == "[]" {
		t.Error("a user deleted the row")
	}

	updater, deleter := e.token("benchmark:read", "benchmark:update"), e.token("benchmark:read", "benchmark:delete")
	softDelete := fmt.Sprintf(`{"metadata":{"name":"bm-rls","workspace":%q,"deletion_timestamp":"2026-12-22T00:00:00Z"}}`, e.workspace)

	if code, _ := postgrestAs(t, updater, http.MethodPatch, path, softDelete); code != http.StatusForbidden {
		t.Errorf("soft delete with benchmark:update: %d", code)
	}

	if code, body := postgrestAs(t, deleter, http.MethodPatch, path, softDelete); code != http.StatusOK {
		t.Errorf("soft delete: %d %s", code, body)
	}
}

func TestBenchmarkSpecRules(t *testing.T) {
	e := newBenchmarkEnv(t)
	token := e.token(benchmarkUserPermissions...)

	levels := func(pairs ...int) (out []map[string]any) {
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, map[string]any{"concurrency": pairs[i], "requests": pairs[i+1]})
		}

		return out
	}
	tooMany := []map[string]any{}

	for i := range 11 {
		tooMany = append(tooMany, map[string]any{"concurrency": i + 1})
	}

	for name, tc := range map[string]struct {
		field string
		value any
		hint  string
	}{
		"no endpoint":          {"endpoint", nil, "spec.endpoint"},
		"no dataset":           {"dataset", "", "spec.dataset"},
		"no levels":            {"levels", nil, "spec.levels"},
		"empty levels":         {"levels", []any{}, "spec.levels"},
		"11 levels":            {"levels", tooMany, "spec.levels"},
		"no concurrency":       {"levels", []map[string]any{{"requests": 5}}, "spec.levels[].concurrency"},
		"zero concurrency":     {"levels", levels(0, 5), "spec.levels[].concurrency"},
		"501 concurrency":      {"levels", levels(501, 600), "spec.levels[].concurrency"},
		"huge concurrency":     {"levels", []map[string]any{{"concurrency": 2147483647}}, "spec.levels[].concurrency"},
		"equal concurrency":    {"levels", levels(4, 20, 4, 20), "spec.levels[].concurrency"},
		"falling concurrency":  {"levels", levels(8, 20, 4, 20), "spec.levels[].concurrency"},
		"too few requests":     {"levels", levels(8, 7), "spec.levels[].requests"},
		"5001 requests":        {"levels", levels(8, 5001), "spec.levels[].requests"},
		"20001 requests":       {"levels", levels(1, 5000, 2, 5000, 3, 5000, 4, 4999, 5, 5), "spec.levels[].requests"},
		"59 seconds":           {"level_timeout_seconds", 59, "spec.level_timeout_seconds"},
		"more than four hours": {"level_timeout_seconds", 14401, "spec.level_timeout_seconds"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := e.spec()
			spec[tc.field] = tc.value
			code, body := e.create(token, "bm-spec", spec, nil)
			requireAPIError(t, code, body, 400, "10380", tc.hint)
		})
	}

	t.Run("limits", func(t *testing.T) {
		spec := e.spec()
		spec["levels"], spec["level_timeout_seconds"] = levels(1, 5000, 2, 5000, 3, 5000, 500, 5000), 14400
		oneBenchmark(t)(e.create(token, "bm-limits", spec, nil))
		require.NoError(t, e.exec(`UPDATE api.benchmarks SET status.phase = 'Failed' WHERE (metadata).name = 'bm-limits'`))
	})

	t.Run("defaults and ignored id", func(t *testing.T) {
		spec := e.spec()
		spec["levels"] = []map[string]any{{"concurrency": 1}, {"concurrency": 8}, {"concurrency": 64, "requests": 70}}
		b := oneBenchmark(t)(e.create(token, "bm-defaults", spec, map[string]any{"id": 987654}))

		assert.NotEqual(t, 987654, b.ID)
		assert.Equal(t, 1800, *b.Spec.LevelTimeoutSeconds)
		assert.False(t, b.Spec.Cancel)

		for i, want := range []int{20, 80, 70} {
			assert.Equal(t, want, *b.Spec.Levels[i].Requests)
		}
	})
}

func TestBenchmarkInputRules(t *testing.T) {
	e := newBenchmarkEnv(t)
	token := e.token(benchmarkUserPermissions...)
	without := func(permission string) string {
		var rest []string

		for _, p := range benchmarkUserPermissions {
			if p != permission {
				rest = append(rest, p)
			}
		}

		return e.token(rest...)
	}

	named := func(kind, value string) func(map[string]any) { return func(spec map[string]any) { spec[kind] = value } }
	endpoint := func(status string, deleted bool, task string) func(map[string]any) {
		name := newOrgName("bm-ep")
		id := insertServedModelsEndpoint(t, e.db, name, e.workspace, status, deleted)
		mustExec(t, e.db, `UPDATE api.endpoints SET spec.model.task = $2 WHERE id = $1`, id, nullIfEmpty(task))

		return named("endpoint", name)
	}
	running := servedEndpointStatus("bm-model")

	building := newOrgName("bm-ds")
	createDataset(t, e.db, building, e.workspace, validAccessLogSpec, `ROW('Building',NULL,NULL,NULL,1,NULL,NULL,NULL)::api.dataset_status`)

	deletedDataset := newOrgName("bm-ds")
	deletedID := createDataset(t, e.db, deletedDataset, e.workspace, validAccessLogSpec, `ROW('Ready',NULL,NULL,NULL,NULL,NULL,NULL,NULL)::api.dataset_status`)
	require.NoError(t, e.exec(`UPDATE api.datasets SET metadata.deletion_timestamp = now() WHERE id = $1`, deletedID))

	other := newBenchmarkEnv(t)

	for name, tc := range map[string]struct {
		token  string
		change func(map[string]any)
		status int
		code   string
	}{
		"missing endpoint":            {token, named("endpoint", "nope"), 400, "10381"},
		"endpoint of other workspace": {token, named("endpoint", other.endpoint), 400, "10381"},
		"paused endpoint":             {token, endpoint(`{"phase":"Paused","served_models":["m"]}`, false, ""), 400, "10381"},
		"deleted endpoint":            {token, endpoint(running, true, ""), 400, "10381"},
		"no served model yet":         {token, endpoint(`{"phase":"Running"}`, false, ""), 400, "10381"},
		"embedding endpoint":          {token, endpoint(running, false, "text-embedding"), 400, "10381"},
		"no endpoint:read":            {without("endpoint:read"), nil, 400, "10381"},
		"no model:invoke":             {without("model:invoke"), nil, 403, "10382"},
		"missing dataset":             {token, named("dataset", "nope"), 400, "10383"},
		"dataset of other workspace":  {token, named("dataset", other.dataset), 400, "10383"},
		"building dataset":            {token, named("dataset", building), 400, "10383"},
		"deleted dataset":             {token, named("dataset", deletedDataset), 400, "10383"},
		"no dataset:read":             {without("dataset:read"), nil, 400, "10383"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := e.spec()
			if tc.change != nil {
				tc.change(spec)
			}

			code, body := e.create(tc.token, "bm-input", spec, nil)
			requireAPIError(t, code, body, tc.status, tc.code, "")
		})
	}

	t.Run("text generation endpoint", func(t *testing.T) {
		spec := e.spec()
		endpoint(running, false, "text-generation")(spec)
		oneBenchmark(t)(e.create(token, "bm-task", spec, nil))
	})

	t.Run("model denied by a group policy", func(t *testing.T) {
		f := newOrgFixture(t)
		user := createGoTrueTestUser(t, "bm-denied", "password123").ID
		bindGlobal(t, e.db, user, customRole(t, e.db, benchmarkUserPermissions...))

		team := f.createTeam()
		addToTeam(t, f, team, user)
		setGroupPolicy(t, "Team", team.Metadata.Name, nil, gpModels("bm-model"))

		code, body := e.create(tokenOf(t, user), "bm-denied", e.spec(), nil)
		requireAPIError(t, code, body, 403, "10382", "")
	})
}

func TestBenchmarkUpdateRules(t *testing.T) {
	e := newBenchmarkEnv(t)
	token := e.token(benchmarkUserPermissions...)

	for name, status := range map[string]any{
		"phase":  map[string]any{"phase": "Succeeded"},
		"job_id": map[string]any{"job_id": 7},
	} {
		code, body := e.create(token, "bm-status-"+strings.ReplaceAll(name, "_", "-"), e.spec(), map[string]any{"status": status})
		requireAPIError(t, code, body, 403, "10386", "")
	}

	b := oneBenchmark(t)(e.create(token, "bm-update", e.spec(), nil))
	require.NoError(t, e.exec(`UPDATE api.benchmarks SET status.phase = 'Running', status.job_id = 7 WHERE id = $1`, b.ID))

	path := "/benchmarks?id=eq." + strconv.Itoa(b.ID)
	patch := func(body string) (int, string) { return postgrestAs(t, token, http.MethodPatch, path, body) }
	spec := func(change func(s *v1.BenchmarkSpec)) string {
		s := *b.Spec
		s.Levels = append([]v1.BenchmarkLevel{}, b.Spec.Levels...)
		change(&s)

		return mustJSON(map[string]any{"spec": s})
	}
	requests, seconds := 30, 60

	for name, tc := range map[string]struct {
		body   string
		status int
		code   string
	}{
		"job_id":              {`{"status":{"phase":"Running","job_id":8}}`, 403, "10386"},
		"phase":               {`{"status":{"phase":"Succeeded","job_id":7}}`, 403, "10386"},
		"clear status":        {`{"status":null}`, 403, "10386"},
		"cancel and job_id":   {strings.Replace(spec(func(s *v1.BenchmarkSpec) { s.Cancel = true }), "{", `{"status":{"job_id":8},`, 1), 403, "10386"},
		"id":                  {`{"id":424242}`, 400, "10385"},
		"name":                {fmt.Sprintf(`{"metadata":{"name":"other","workspace":%q}}`, e.workspace), 400, "10385"},
		"workspace":           {`{"metadata":{"name":"bm-update","workspace":"other"}}`, 400, "10385"},
		"endpoint":            {spec(func(s *v1.BenchmarkSpec) { s.Endpoint = "other" }), 400, "10385"},
		"dataset":             {spec(func(s *v1.BenchmarkSpec) { s.Dataset = "other" }), 400, "10385"},
		"fewer levels":        {spec(func(s *v1.BenchmarkSpec) { s.Levels = s.Levels[:1] }), 400, "10385"},
		"requests of a level": {spec(func(s *v1.BenchmarkSpec) { s.Levels[0].Requests = &requests }), 400, "10385"},
		"timeout":             {spec(func(s *v1.BenchmarkSpec) { s.LevelTimeoutSeconds = &seconds }), 400, "10385"},
		"partial spec":        {`{"spec":{"cancel":true}}`, 400, "10385"},
	} {
		t.Run(name, func(t *testing.T) {
			code, body := patch(tc.body)
			requireAPIError(t, code, body, tc.status, tc.code, "")
		})
	}

	// The defaults may be left out, as they were at creation.
	s := e.spec()
	s["cancel"] = true
	cancelled := oneBenchmark(t)(patch(mustJSON(map[string]any{"spec": s})))
	assert.True(t, cancelled.Spec.Cancel)
	assert.Equal(t, 80, *cancelled.Spec.Levels[1].Requests)
	assert.Equal(t, 7, cancelled.Status.JobID)

	code, body := patch(spec(func(*v1.BenchmarkSpec) {}))
	requireAPIError(t, code, body, 400, "10385", "")
}

func TestBenchmarkOnePerEndpoint(t *testing.T) {
	e := newBenchmarkEnv(t)
	token := e.token(benchmarkUserPermissions...)

	t.Run("20 concurrent creates", func(t *testing.T) {
		const n = 20

		codes, bodies := make([]int, n), make([]string, n)
		start := make(chan struct{})

		var wg sync.WaitGroup

		for i := range n {
			wg.Add(1)

			go func() {
				defer wg.Done()
				<-start

				codes[i], bodies[i] = e.create(token, fmt.Sprintf("bm-race-%d", i), e.spec(), nil)
			}()
		}

		close(start)
		wg.Wait()

		winner := ""

		for i := range n {
			if codes[i] == http.StatusCreated {
				require.Empty(t, winner, "two creates succeeded")

				winner = fmt.Sprintf("bm-race-%d", i)
			}
		}

		require.NotEmpty(t, winner)

		for i := range n {
			if codes[i] != http.StatusCreated {
				requireAPIError(t, codes[i], bodies[i], 409, "10384", winner)
			}
		}
	})

	t.Run("in one request", func(t *testing.T) {
		other := newBenchmarkEnv(t)
		row := func(name string) map[string]any {
			return map[string]any{"api_version": "v1", "kind": "Benchmark", "metadata": map[string]any{"name": name, "workspace": other.workspace}, "spec": other.spec()}
		}
		code, body := postgrestAs(t, token, http.MethodPost, "/benchmarks", mustJSON([]any{row("bm-bulk-a"), row("bm-bulk-b")}))
		requireAPIError(t, code, body, 409, "10384", "bm-bulk-a")
	})

	t.Run("the index holds without the trigger", func(t *testing.T) {
		err := execWithContext(t, e.db, nil, func(tx *sql.Tx) error {
			mustTxExec(t, tx, `SET LOCAL session_replication_role = replica`)

			_, err := tx.Exec(`INSERT INTO api.benchmarks (api_version, kind, metadata, spec)
				SELECT api_version, kind, metadata, spec FROM api.benchmarks WHERE (metadata).workspace = $1`, e.workspace)

			return err
		})
		if err == nil || !strings.Contains(err.Error(), "unique") {
			t.Fatalf("expected a unique violation, got %v", err)
		}
	})

	t.Run("released at the end", func(t *testing.T) {
		require.NoError(t, e.exec(`UPDATE api.benchmarks SET status.phase = 'Pending' WHERE (metadata).workspace = $1`, e.workspace))

		for i, phase := range []string{"Succeeded", "Failed", "Cancelled", "Deleted"} {
			code, body := e.create(token, "bm-refused", e.spec(), nil)
			requireAPIError(t, code, body, 409, "10384", "")
			require.NoError(t, e.exec(`UPDATE api.benchmarks SET status.phase = $2
				WHERE (metadata).workspace = $1 AND ((status).phase IS NULL OR (status).phase IN ('Pending', 'Running'))`, e.workspace, phase))
			oneBenchmark(t)(e.create(token, fmt.Sprintf("bm-next-%d", i), e.spec(), nil))
		}
	})

	t.Run("the control plane is held to it too", func(t *testing.T) {
		err := e.exec(`INSERT INTO api.benchmarks (api_version, kind, metadata, spec)
			SELECT 'v1', 'Benchmark', ROW('bm-service', NULL, $1, NULL, NULL, NULL, '{}'::json, '{}'::json)::api.metadata, spec
			FROM api.benchmarks WHERE (metadata).workspace = $1 LIMIT 1`, e.workspace)
		requireDatasetErr(t, err, "10384")
	})

	t.Run("the helpers tell strangers nothing", func(t *testing.T) {
		args := fmt.Sprintf(`{"p_workspace":%q,"p_endpoint":%q}`, e.workspace, e.endpoint)
		if _, body := postgrestAs(t, e.token("job:read"), http.MethodPost, "/rpc/active_benchmark", args); body != "null" {
			t.Errorf("a user without benchmark:create learned %s", body)
		}

		if code, body := postgrestAs(t, "", http.MethodPost, "/rpc/active_benchmark", args); code != http.StatusUnauthorized {
			t.Errorf("anonymous: %d %s", code, body)
		}
	})
}
