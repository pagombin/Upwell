//go:build integration

package integration

import (
	"strings"
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/orch"
)

// TestRestartKeepsOriginGrants (Anco failure 16, R6.2, D142): the platform
// granted the replication origin functions in the target database itself,
// and those grants are per database. Restart from zero dropped and
// recreated the database, the grants were gone, and the apply failed. Here
// the source's locale differs from the target's template1, so a recreated
// database comes from template0 and never has them, as on the customer's
// target. The reset must keep the database (and so its grants), and the
// database must reach In sync again.
func TestRestartKeepsOriginGrants(t *testing.T) {
	db := uniq("it_grants")
	dropDB(t, db)
	exec1(t, srcConn, "defaultdb", "CREATE DATABASE "+db+" TEMPLATE template0 LOCALE 'C'")
	t.Cleanup(func() { dropDB(t, db) })
	exec1(t, srcConn, db, `CREATE TABLE t(id int PRIMARY KEY, v text); INSERT INTO t SELECT g, md5(g::text) FROM generate_series(1, 5000) g;`)
	// The target database exists before the migration, with the platform's
	// grants in it (template0 has none of them).
	superSQL(t, dstPort, "postgres", "CREATE DATABASE "+db+" OWNER doadmin TEMPLATE template0 LOCALE 'C'")
	superSQL(t, dstPort, db, `GRANT EXECUTE ON FUNCTION pg_replication_origin_advance(text, pg_lsn), pg_replication_origin_create(text), pg_replication_origin_drop(text),
		pg_replication_origin_oid(text), pg_replication_origin_progress(text, boolean), pg_replication_origin_session_is_setup(), pg_replication_origin_session_progress(boolean),
		pg_replication_origin_session_reset(), pg_replication_origin_session_setup(text), pg_replication_origin_xact_reset(), pg_replication_origin_xact_setup(pg_lsn, timestamp with time zone) TO doadmin`)
	oid := superSQL(t, dstPort, "postgres", "SELECT oid FROM pg_database WHERE datname = '"+db+"'")
	e := newEnv(t, "", orch.TestHooks{})
	id := e.defineMigration("Origin grants", []string{db}, nil)
	e.preflight(id)
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	e.waitDBState(id, db, 3*time.Minute, orch.DInSync)

	e.do("POST", "/api/v1/migrations/"+id+"/databases/"+db+"/restart", map[string]any{"confirm": db}, nil, 200)
	d := e.waitDBState(id, db, 3*time.Minute, orch.DInSync, orch.DFailed)
	if d.State != orch.DInSync {
		t.Fatalf("after Restart from zero: %s: %s", d.State, d.LastError)
	}
	if got := superSQL(t, dstPort, "postgres", "SELECT oid FROM pg_database WHERE datname = '"+db+"'"); got != oid {
		t.Errorf("the target database was recreated (oid %s, was %s): its own grants went with it", got, oid)
	}
	if n := q(t, dstConn, db, "SELECT count(*)::text FROM t"); n != "5000" {
		t.Errorf("target rows after the restart: %s", n)
	}
	e.abortAndClean(id, "Origin grants")
}

// TestRecreatedDatabaseWithoutGrantsFailsFast (D142): when the target
// database is created without the origin grants, the launch stops before the
// engine starts and gives the grant script for that database.
func TestRecreatedDatabaseWithoutGrantsFailsFast(t *testing.T) {
	db := uniq("it_nogrants")
	dropDB(t, db)
	exec1(t, srcConn, "defaultdb", "CREATE DATABASE "+db+" TEMPLATE template0 LOCALE 'C'")
	t.Cleanup(func() { dropDB(t, db) })
	exec1(t, srcConn, db, `CREATE TABLE t(id int PRIMARY KEY); INSERT INTO t SELECT generate_series(1, 10);`)
	e := newEnv(t, "", orch.TestHooks{})
	id := e.defineMigration("No grants", []string{db}, nil)
	e.preflight(id)
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	d := e.waitDBState(id, db, 2*time.Minute, orch.DFailed)
	t.Logf("launch: %s", d.LastError)
	if !strings.Contains(d.LastError, "GRANT EXECUTE ON FUNCTION") || !strings.Contains(d.LastError, "pg_catalog.pg_replication_origin_session_setup") || !strings.Contains(d.LastError, db) {
		t.Fatalf("the launch block does not give the grant script for that database: %q", d.LastError)
	}
	if left := runnerLeftovers(e, d.Instance); len(left) > 0 {
		t.Fatalf("the engine was started: %v", left)
	}
	e.abortAndClean(id, "No grants")
}
