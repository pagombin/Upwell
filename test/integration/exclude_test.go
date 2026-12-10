//go:build integration

package integration

import (
	"strings"
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/orch"
)

// breakSlot drops a streaming database's slot on the source, so the
// database must restart from zero (Restart required).
func breakSlot(t *testing.T, slot string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		superSQL(t, srcPort, "postgres", "SELECT pg_terminate_backend(active_pid) FROM pg_replication_slots WHERE slot_name = '"+slot+"' AND active_pid IS NOT NULL")
		out := superSQL(t, srcPort, "postgres", "SELECT count(*) FROM (SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = '"+slot+"' AND NOT active) x")
		if out == "1" {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("could not drop slot %s", slot)
}

// TestExcludeFailedDatabase (Anco failure 15, R6.1, D143): one failed
// database blocked the cutover of all the others and could not be removed
// mid-run. Excluding it (typed confirmation, audited) stops its engine,
// drops its slot, publication and origin, leaves its target database as it
// is, and the readiness gate, cutover, verification and clean up go on with
// the rest.
func TestExcludeFailedDatabase(t *testing.T) {
	e := newEnv(t, "", orch.TestHooks{})
	a, b := uniq("it_excl_a"), uniq("it_excl_b")
	seedDB(t, a, 5000)
	seedDB(t, b, 5000)
	name := "Exclude a database"
	id := e.defineMigration(name, []string{a, b}, nil)
	e.preflight(id)
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	e.waitDBState(id, a, 3*time.Minute, orch.DInSync)
	e.waitDBState(id, b, 3*time.Minute, orch.DInSync)
	db := e.db(id, b)
	breakSlot(t, db.SlotName)
	e.waitDBState(id, b, 2*time.Minute, orch.DRestartRequired, orch.DFailed)

	// b blocks the gate for both.
	var rd struct {
		Ready      bool             `json:"ready"`
		Conditions []orch.Condition `json:"conditions"`
	}
	e.do("GET", "/api/v1/migrations/"+id+"/cutover/readiness", nil, &rd, 200)
	if rd.Ready {
		t.Fatal("the gate passed with a failed database")
	}

	// A wrong name is refused; the right one excludes it.
	e.do("POST", "/api/v1/migrations/"+id+"/databases/"+b+"/exclude", map[string]any{"confirm": "wrong"}, nil, 400)
	e.do("POST", "/api/v1/migrations/"+id+"/databases/"+b+"/exclude", map[string]any{"confirm": b}, nil, 200)
	x := e.db(id, b)
	if x.Include {
		t.Fatal("still included")
	}
	t.Logf("excluded: %s: %s", x.State, x.LastError)
	if left, err := clusterLeftovers(db); err != nil || len(left) > 0 {
		t.Fatalf("left on the clusters: %v %v", left, err)
	}
	if left := runnerLeftovers(e, db.Instance); len(left) > 0 {
		t.Fatalf("left on the runner: %v", left)
	}
	if n := q(t, dstConn, b, "SELECT count(*)::text FROM orders"); n != "5000" {
		t.Fatalf("the excluded database's target was changed: %s rows", n)
	}
	var n int
	e.Store.DB.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'database.exclude' AND before LIKE ?`, "%"+b+"%").Scan(&n)
	if n != 1 {
		t.Fatalf("audit entries for the exclusion: %d", n)
	}
	// Its alerts end; the gate no longer lists it.
	var alerts []orch.Alert
	e.do("GET", "/api/v1/alerts?state=firing", nil, &alerts, 200)
	for _, al := range alerts {
		if al.MigrationID == id && al.Scope == b {
			t.Fatalf("alert still firing for the excluded database: %s", al.Message)
		}
	}
	rd.Conditions = nil
	e.do("GET", "/api/v1/migrations/"+id+"/cutover/readiness", nil, &rd, 200)
	for _, c := range rd.Conditions {
		if c.Database == b {
			t.Fatalf("the gate still checks %s: %s", b, c.Label)
		}
	}
	// Excluding it again is refused.
	e.do("POST", "/api/v1/migrations/"+id+"/databases/"+b+"/exclude", map[string]any{"confirm": b}, nil, 409)

	exec1(t, srcConn, a, "INSERT INTO orders(customer, note) SELECT g, 'after exclusion' FROM generate_series(1, 100) g")
	e.mustGO(id)
	if s, d := q(t, srcConn, a, "SELECT count(*)::text FROM orders"), q(t, dstConn, a, "SELECT count(*)::text FROM orders"); s != d {
		t.Fatalf("%s: source %s rows, target %s", a, s, d)
	}
	e.cleanup(id, name)
	if n := q(t, dstConn, b, "SELECT count(*)::text FROM orders"); n != "5000" {
		t.Fatalf("clean up changed the excluded database's target: %s rows", n)
	}
}

// TestRerunContinuesPastFailedReset (D143): Run again resets each database
// on its own; one whose reset fails is reported, and the others are still
// reset (the customer's run stopped at the first failure).
func TestRerunContinuesPastFailedReset(t *testing.T) {
	e := newEnv(t, "", orch.TestHooks{})
	a, b := uniq("it_rr_a"), uniq("it_rr_b")
	seedDB(t, a, 3000)
	seedDB(t, b, 3000)
	name := "Rerun past a failure"
	id := e.defineMigration(name, []string{a, b}, nil)
	e.preflight(id)
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	e.waitDBState(id, a, 3*time.Minute, orch.DInSync)
	e.waitDBState(id, b, 3*time.Minute, orch.DInSync)
	dbB := e.db(id, b)
	// a's target database refuses new connections: its reset fails. a sorts
	// first, so b's reset comes after the failure.
	superSQL(t, dstPort, "postgres", "ALTER DATABASE "+a+" ALLOW_CONNECTIONS false")
	t.Cleanup(func() { superSQL(t, dstPort, "postgres", "ALTER DATABASE "+a+" ALLOW_CONNECTIONS true") })
	var r struct {
		OperationID string `json:"operation_id"`
	}
	e.do("POST", "/api/v1/migrations/"+id+"/rerun", map[string]any{"confirm": name}, &r, 202)
	op := e.waitOp(r.OperationID, 5*time.Minute)
	states := map[string]string{}
	for _, s := range op.Steps {
		t.Logf("step %s %s %s", s.Key, s.State, s.Detail)
		states[s.Key] = s.State
	}
	if op.State != "failed" || !strings.Contains(op.Error, a) {
		t.Fatalf("operation %s: %s", op.State, op.Error)
	}
	if states["db:"+a] != "failed" || states["db:"+b] != "done" {
		t.Fatalf("per-database steps: %v", states)
	}
	if d := e.db(id, b); d.State != orch.DPending {
		t.Fatalf("%s after the failed run again: %s", b, d.State)
	}
	if left, err := clusterLeftovers(dbB); err != nil || len(left) > 0 {
		t.Fatalf("%s left on the clusters: %v %v", b, left, err)
	}
	// Nothing launches while a is not reset.
	time.Sleep(5 * time.Second)
	if d := e.db(id, b); d.State != orch.DPending {
		t.Fatalf("%s launched after the failed run again: %s", b, d.State)
	}
	// Fixed: Run again finishes.
	superSQL(t, dstPort, "postgres", "ALTER DATABASE "+a+" ALLOW_CONNECTIONS true")
	e.do("POST", "/api/v1/migrations/"+id+"/rerun", map[string]any{"confirm": name}, &r, 202)
	if op := e.waitOp(r.OperationID, 5*time.Minute); op.State != "done" {
		t.Fatalf("second run again: %s", op.Error)
	}
	if v := e.migration(id); v.Migration.Flags.Started {
		t.Fatal("still started after run again")
	}
	noLeftovers(t, e.migration(id).Migration.ShortID)
}
