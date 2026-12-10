//go:build integration

package integration

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/orch"
	"github.com/pagombin/upwell/internal/pg"
	"github.com/pagombin/upwell/internal/pgpack"
)

// The Anco-like fixture (spikes/env/anco-fixture.sh): its own PG16 pair, so
// pg_cron can be preloaded without touching the clusters the other tests use.
const (
	ancoRoot    = "/var/tmp/upwell-anco"
	ancoSrcPort = 58432
	ancoDstPort = 58433
)

var (
	ancoSrc  = pg.Conn{Host: "127.0.0.1", Port: ancoSrcPort, User: "doadmin", Password: password, DBName: "defaultdb", SSLMode: "disable"}
	ancoDst  = pg.Conn{Host: "127.0.0.1", Port: ancoDstPort, User: "doadmin", Password: password, DBName: "defaultdb", SSLMode: "disable"}
	ancoOnce sync.Mutex
	ancoDBs  = []string{"defaultdb", "shop", "analytics", "archive"}
)

// ancoFixture creates the fixture clusters if needed and reseeds the source;
// the target's fixture databases are dropped so each test starts clean.
func ancoFixture(t *testing.T) {
	t.Helper()
	ancoOnce.Lock()
	defer ancoOnce.Unlock()
	if out, err := exec.Command("bash", "../../spikes/env/anco-fixture.sh", "up").CombinedOutput(); err != nil {
		t.Fatalf("anco fixture: %v\n%s", err, out)
	}
	for _, db := range ancoDBs[1:] {
		ancoSQL(t, ancoDstPort, "postgres", "DROP DATABASE IF EXISTS "+db+" WITH (FORCE)")
	}
	// The target's defaultdb keeps the platform's own objects only.
	ancoSQL(t, ancoDstPort, "defaultdb", `DROP TABLE IF EXISTS public."CustomerOrders", public.job_queue, public.event_log, public.audit_trail, public.metrics_raw CASCADE;
		DROP FUNCTION IF EXISTS public.normalize_name(text), public.normalize_name(integer), public.enqueue_order() CASCADE;
		DROP EXTENSION IF EXISTS pg_cron CASCADE; DROP SCHEMA IF EXISTS upwell CASCADE`)
	ancoSQL(t, ancoDstPort, "postgres", "SELECT pg_replication_origin_drop(roname) FROM pg_replication_origin")
}

// ancoTargetExtensions stands in for the platform's extension allow list
// (pgextwlist): the untrusted extensions are created in the target databases
// by the superuser, which the extensions check then counts as satisfied.
func ancoTargetExtensions(t *testing.T) {
	t.Helper()
	for _, db := range ancoDBs {
		if db != "defaultdb" {
			ancoSQL(t, ancoDstPort, "postgres", "CREATE DATABASE "+db+" OWNER doadmin")
		}
		ancoSQL(t, ancoDstPort, db, "CREATE EXTENSION IF NOT EXISTS vector")
	}
	ancoSQL(t, ancoDstPort, "defaultdb", "CREATE EXTENSION IF NOT EXISTS pg_cron; GRANT USAGE ON SCHEMA cron TO doadmin")
}

func ancoSQL(t *testing.T, port int, db, sql string) string {
	t.Helper()
	out, err := exec.Command("runuser", "-u", "postgres", "--", "psql", "-X", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-h", ancoRoot, "-p", fmt.Sprint(port), "-d", db, "-c", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("psql %s: %v: %s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Step 3, scenario 1: the fixture's four databases through base copy,
// streaming, cutover and verification. Every object ends Deployed or
// Skipped with a reason, verification passes, and the pg_cron jobs do not
// run on the target before the cutover.
func TestAncoFixtureHappyPath(t *testing.T) {
	ancoFixture(t)
	ancoTargetExtensions(t)
	// The keyless tables are a preflight blocker (replica_identity); the
	// operator's fix, as the blocker states it, is done first.
	for _, db := range ancoDBs {
		exec1(t, ancoSrc, db, `ALTER TABLE event_log REPLICA IDENTITY FULL; ALTER TABLE audit_trail REPLICA IDENTITY FULL; ALTER TABLE metrics_raw REPLICA IDENTITY FULL`)
	}
	e := newEnv(t, "", orch.TestHooks{})
	id := e.defineMigration("Anco", ancoDBs, map[string]any{"_source_port": ancoSrcPort, "_target_port": ancoDstPort})
	pv := e.preflight(id)
	for _, r := range pv.Results {
		if r.Level == "blocker" || r.Level == "warning" {
			t.Logf("preflight %s %s %s: %.300s", r.Level, r.CheckID, r.Database, r.Message)
		}
		if r.Level == "blocker" {
			t.Errorf("unexpected blocker %s %s: %s", r.CheckID, r.Database, r.Message)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	t.Cleanup(func() {
		if t.Failed() {
			for _, db := range ancoDBs {
				d := e.db(id, db)
				t.Logf("%s: %s %s %s", db, d.State, d.ErrorClass, d.LastError)
			}
		}
	})
	for _, db := range ancoDBs {
		if d := e.waitDBState(id, db, 10*time.Minute, orch.DInSync, orch.DFailed); d.State != orch.DInSync {
			t.Fatalf("%s: %s %s", db, d.State, d.LastError)
		}
	}
	// Streaming: the source's jobs keep writing. On the target the jobs must
	// not run yet, or the target's data would change under the migration.
	time.Sleep(25 * time.Second)
	if n := ancoSQL(t, ancoDstPort, "defaultdb", "SELECT CASE WHEN to_regclass('cron.job') IS NULL THEN 'none' ELSE (SELECT count(*) FILTER (WHERE active)::text FROM cron.job) END"); n != "none" && n != "0" {
		t.Errorf("%s pg_cron jobs active on the target before the cutover", n)
	}
	if ran := ancoSQL(t, ancoDstPort, "defaultdb", "SELECT CASE WHEN to_regclass('cron.job_run_details') IS NULL THEN '0' ELSE (SELECT count(*)::text FROM cron.job_run_details) END"); ran != "0" {
		t.Errorf("pg_cron ran %s jobs on the target before the cutover", ran)
	}
	for _, db := range ancoDBs {
		var objs []orch.ObjectState
		e.do("GET", "/api/v1/migrations/"+id+"/databases/"+db+"/objects/status", nil, &objs, 200)
		counts := map[string]int{}
		for _, o := range objs {
			counts[o.Status]++
			if o.Status == "failed" || o.Status == "pending" || (o.Status == "skipped" && o.Reason == "") {
				t.Errorf("%s: %s %s is %s %s %s", db, o.Kind, o.Display, o.Status, o.Reason, o.Error)
			}
		}
		t.Logf("%s objects: %v", db, counts)
	}
	// pg_cron keeps writing on the source (every 10 s), on a schedule the
	// cutover's short write sample can miss. The cutover must name the job.
	op := e.startCutover(id)
	if op.State == "done" || !strings.Contains(op.Error, "heartbeat-10s") {
		t.Fatalf("cutover with pg_cron jobs active on the source: %s %s", op.State, op.Error)
	}
	t.Logf("refused: %.300s", op.Error)
	// The operator pauses them, as the message says (cron.alter_job is the
	// superuser's unless granted).
	ancoSQL(t, ancoSrcPort, "defaultdb", "SELECT cron.alter_job(jobid, active := false) FROM cron.job")
	time.Sleep(12 * time.Second) // a run already started ends
	op = e.startCutover(id)
	if op.State != "done" {
		for _, st := range op.Steps {
			t.Logf("step %-10s %-8s %s", st.Key, st.State, st.Detail)
		}
		logVerification(t, e, id)
		t.Fatalf("cutover failed: %s", op.Error)
	}
	if v := e.migration(id).Migration.Flags.Verdict; v != "GO" {
		logVerification(t, e, id)
		t.Fatalf("verdict %s", v)
	}
	for _, db := range ancoDBs {
		for _, tb := range []string{`"CustomerOrders"`, "job_queue", "event_log", "audit_trail", "metrics_raw"} {
			s := ancoSQL(t, ancoSrcPort, db, "SELECT count(*) FROM "+tb)
			d := ancoSQL(t, ancoDstPort, db, "SELECT count(*) FROM "+tb)
			if db != "defaultdb" && s != d {
				t.Errorf("%s.%s: source %s target %s", db, tb, s, d)
			}
		}
	}
	jobs := ancoSQL(t, ancoDstPort, "defaultdb", "SELECT CASE WHEN to_regclass('cron.job') IS NULL THEN 'none' ELSE (SELECT string_agg(jobname || '=' || active, ',' ORDER BY jobid) FROM cron.job) END")
	t.Logf("target pg_cron jobs after cutover: %s", jobs)
	var r struct {
		OperationID string `json:"operation_id"`
	}
	e.do("POST", "/api/v1/migrations/"+id+"/cleanup", map[string]any{"confirm": "Anco"}, &r, 202)
	if op := e.waitOp(r.OperationID, 3*time.Minute); op.State != "done" {
		t.Fatalf("cleanup: %s", op.Error)
	}
	if s := ancoSQL(t, ancoSrcPort, "postgres", "SELECT count(*) FROM pg_replication_slots"); s != "0" {
		t.Errorf("%s slots left on the source", s)
	}
}

// Extension-owned tables are not copied as tables. pg_cron's cron.job and
// cron.job_run_details are its configuration tables: the engine copies their
// rows and puts them in its publication, which needs their owner (the
// superuser), so the database must use test_decoding. Their row security
// (each user sees their own jobs) must not block the database.
func TestExtensionTablesAreNotUserTables(t *testing.T) {
	ancoFixture(t)
	ctx := context.Background()
	c, err := pg.Connect(ctx, ancoSrc, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	choice, err := pgpack.ChoosePlugin(ctx, c, "auto")
	if err != nil {
		t.Fatal(err)
	}
	if choice.Plugin != "test_decoding" {
		t.Errorf("plugin %s, but the publication cannot include cron.job: %v", choice.Plugin, choice.Reasons)
	}
	e := newEnv(t, "", orch.TestHooks{})
	id := e.defineMigration("Anco ext", []string{"defaultdb"}, map[string]any{"_source_port": ancoSrcPort, "_target_port": ancoDstPort})
	for _, r := range e.preflight(id).Results {
		if r.CheckID == "row_security" && r.Level != "ok" {
			t.Errorf("row_security %s: %s", r.Level, r.Message)
		}
	}
}

// Found with the fixture: vector is not a trusted extension, so doadmin on
// the target could not create it and the database failed at launch, after a
// preflight that said nothing. Preflight must name it.
func TestPreflightNamesUncreatableExtension(t *testing.T) {
	ancoFixture(t)
	e := newEnv(t, "", orch.TestHooks{})
	id := e.defineMigration("Anco ext create", []string{"shop"}, map[string]any{"_source_port": ancoSrcPort, "_target_port": ancoDstPort})
	found := false
	for _, r := range e.preflight(id).Results {
		if r.CheckID == "extension_create" && r.Database == "shop" && r.Level == "warning" && strings.Contains(r.Message, "vector") && !strings.Contains(r.Message, "pg_trgm") {
			found = true
		}
	}
	if !found {
		t.Fatal("no extension_create warning naming vector (and only the untrusted ones)")
	}
}

// Found with the fixture: the cutover's sequence sync set every sequence the
// source has, pg_cron's cron.jobid_seq included, which belongs on the target
// to the superuser who created the extension: "permission denied for
// sequence jobid_seq", and the database ended NO-GO.
func TestSequenceSyncLeavesExtensionSequences(t *testing.T) {
	ancoFixture(t)
	ancoTargetExtensions(t)
	if _, err := pgpack.SyncSequences(context.Background(), ancoSrc, ancoDst, pgpack.Scope{}); err != nil {
		t.Fatal(err)
	}
}

// Step 3: a bulk prune on a keyless table. With REPLICA IDENTITY FULL each
// deleted row is applied on the target as its own DELETE that matches on
// every column; without an index each one scans the table. Either the apply
// keeps pace, or preflight said so before streaming started.
func TestKeylessBulkDeleteApply(t *testing.T) {
	ancoFixture(t)
	ancoTargetExtensions(t)
	db := "analytics"
	exec1(t, ancoSrc, db, `ALTER TABLE event_log REPLICA IDENTITY FULL; ALTER TABLE audit_trail REPLICA IDENTITY FULL; ALTER TABLE metrics_raw REPLICA IDENTITY FULL;
		INSERT INTO metrics_raw(metric, value) SELECT 'cpu', g % 100 FROM generate_series(1, 35000) g; ANALYZE metrics_raw`)
	e := newEnv(t, "", orch.TestHooks{})
	id := e.defineMigration("Anco keyless", []string{db}, map[string]any{"_source_port": ancoSrcPort, "_target_port": ancoDstPort})
	warned := ""
	for _, r := range e.preflight(id).Results {
		if r.Level == "blocker" {
			t.Fatalf("blocker %s: %s", r.CheckID, r.Message)
		}
		if r.Level == "warning" && strings.Contains(r.Message, "metrics_raw") && strings.Contains(r.Message, "scan") {
			warned = r.CheckID + ": " + r.Message
		}
	}
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	e.waitDBState(id, db, 5*time.Minute, orch.DInSync)
	exec1(t, ancoSrc, db, `DELETE FROM metrics_raw WHERE value < 50`)
	want := ancoSQL(t, ancoSrcPort, db, "SELECT count(*) FROM metrics_raw")
	start := time.Now()
	caught := false
	for time.Since(start) < 3*time.Minute {
		if ancoSQL(t, ancoDstPort, db, "SELECT count(*) FROM metrics_raw") == want {
			caught = true
			break
		}
		time.Sleep(2 * time.Second)
	}
	took := time.Since(start).Round(time.Second)
	t.Logf("20000 deletes on a 40000-row keyless table: caught up %v after %s; preflight: %q", caught, took, warned)
	if (!caught || took > time.Minute) && warned == "" {
		t.Errorf("the apply took %s (caught up: %v) and preflight did not warn about the keyless table", took, caught)
	}
	e.abortAndClean(id, "Anco keyless")
}
