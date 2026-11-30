package dbtest

import (
	"testing"
)

// The usage RPC must stay on custom plans: from the sixth call on a pooled
// connection plpgsql would otherwise pick a generic plan that ignores the
// filters and scans every usage row. The slowdown needs a large ledger to
// show, so the setting itself is what is checked here.
func TestUsageByDimension_ForcesCustomPlan(t *testing.T) {
	db := GetTestDB(t)

	var found bool
	err := db.QueryRow(`
		SELECT 'plan_cache_mode=force_custom_plan' = ANY (p.proconfig)
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'api' AND p.proname = 'get_usage_by_dimension'
	`).Scan(&found)
	if err != nil {
		t.Fatalf("function api.get_usage_by_dimension not found: %v", err)
	}

	if !found {
		t.Error("api.get_usage_by_dimension must set plan_cache_mode = force_custom_plan")
	}
}
