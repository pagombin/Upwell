//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/orch"
)

// D153, Anco (mvj4bs, 2026-12-10): the customer went live on the target
// after a NO-GO verdict whose failed check was settled by hand. Run again,
// Resume and Restart from zero were all still offered, and each would
// overwrite or reset the live target: "Mark applications switched" needed a
// GO verdict, and Run again was not refused after Clean up. Applications can
// now be marked switched once the migration started and no engine runs;
// after that nothing writes to the target, and Clean up leaves its data alone.
func TestSwitchedMigrationNeverTouchesTarget(t *testing.T) {
	e := newEnv(t, "", orch.TestHooks{})
	db := uniq("it_switched")
	seedDB(t, db, 3000)
	name := "Switched without GO"
	id := e.defineMigration(name, []string{db}, nil)
	e.preflight(id)
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	e.waitDBState(id, db, 3*time.Minute, orch.DInSync)

	var er struct{ Code string }
	// While an engine streams into the target, marking it live is refused.
	e.do("POST", "/api/v1/migrations/"+id+"/switched", map[string]any{"confirm": name}, &er, 409)
	if er.Code != "engines_running" {
		t.Fatalf("marking switched while streaming: %q", er.Code)
	}
	e.do("POST", "/api/v1/migrations/"+id+"/pause", nil, nil, 200)
	e.waitDBState(id, db, 2*time.Minute, orch.DStopped)
	// No GO verdict: the operator checked the data another way.
	e.do("POST", "/api/v1/migrations/"+id+"/switched", map[string]any{"confirm": name}, nil, 200)
	if !e.migration(id).Migration.Flags.AppsSwitched {
		t.Fatal("not marked switched")
	}

	// The customer now writes on the target.
	exec1(t, dstConn, db, "INSERT INTO orders(id, customer, note) VALUES (999999902, 1, 'live on the target')")
	before := q(t, dstConn, db, "SELECT count(*)::text FROM orders")

	for _, c := range []struct{ path, confirm string }{
		{"/databases/" + db + "/resume", db},
		{"/databases/" + db + "/restart", db},
		{"/resume", name},
		{"/rerun", name},
	} {
		er.Code = ""
		e.do("POST", "/api/v1/migrations/"+id+c.path, map[string]any{"confirm": c.confirm}, &er, 409)
		if er.Code != "apps_switched" {
			t.Fatalf("%s after switching: %q, want apps_switched", c.path, er.Code)
		}
	}

	// Clean up is allowed without a verdict once applications are switched,
	// and removes only Upwell's objects.
	e.cleanup(id, name)
	if got := q(t, dstConn, db, "SELECT count(*)::text FROM orders"); got != before {
		t.Fatalf("clean up changed the target: %s rows, was %s", got, before)
	}
	if got := q(t, dstConn, db, "SELECT note FROM orders WHERE id = 999999902"); got != "live on the target" {
		t.Fatalf("the customer's row on the target: %q", got)
	}

	// Even without the switched mark, a cleaned-up migration never runs again.
	e.Store.DB.Exec(`UPDATE migrations SET flags = json_set(flags, '$.apps_switched', json('false')) WHERE id=?`, id)
	er.Code = ""
	e.do("POST", "/api/v1/migrations/"+id+"/rerun", map[string]any{"confirm": name}, &er, 409)
	if er.Code != "cleaned" {
		t.Fatalf("Run again after clean up: %q", er.Code)
	}
	if got := q(t, dstConn, db, "SELECT count(*)::text FROM orders"); got != before {
		t.Fatalf("the target changed: %s rows, was %s", got, before)
	}
}
