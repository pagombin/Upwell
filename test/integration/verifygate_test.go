//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/orch"
)

// R8.2: one row deleted on the target after the drain blocks the cutover,
// and the verdict names the table and the key range that differs.
func TestVerifyDeletedRowBlocksCutover(t *testing.T) {
	db := uniq("it_gate")
	e := newEnv(t, "", orch.TestHooks{BeforeVerify: func(ctx context.Context, d orch.Database) {
		exec1(t, dstConn, db, `SET session_replication_role = replica; DELETE FROM orders WHERE id = 123457`)
	}})
	seedDB(t, db, 600000)
	id := e.defineMigration("Gate", []string{db}, map[string]any{
		"exact_count_max_mb": 0, "verify_checksum_budget_seconds": 0, "verify_large_tables": "full", "verify_chunk_mb": 16})
	e.preflight(id)
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	e.waitDBState(id, db, 5*time.Minute, orch.DInSync)
	e.startCutover(id)
	v := e.migration(id).Migration.Flags.Verdict
	fc := findCheck(verificationRows(e, id), db, "full_compare")
	if v != "NO-GO" || fc == nil || fc.Result != "blocker" || !strings.Contains(string(fc.Detail), "public.orders") || !strings.Contains(string(fc.Detail), "123457") && !strings.Contains(string(fc.Detail), "id") {
		logVerification(t, e, id)
		t.Fatalf("verdict %s, full_compare %+v; want NO-GO naming public.orders and its key range", v, fc)
	}
	t.Logf("full_compare: %.400s", string(fc.Detail))
	e.cleanup(id, "Gate")
}
