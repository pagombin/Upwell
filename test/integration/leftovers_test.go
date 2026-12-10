//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/orch"
	"github.com/pagombin/upwell/internal/pg"
)

// runnerLeftovers lists what a database's earlier attempts left on the
// runner: its run directory (work directory, change files, pgcopydb's
// catalogs and sentinel, pid, password, environment and log files) and the
// local runner's unit state (pid and exit files).
func runnerLeftovers(e *Env, inst string) []string {
	var out []string
	run := filepath.Join(e.Cfg.RunsDir(), inst)
	if ents, err := os.ReadDir(run); err == nil {
		for _, x := range ents {
			out = append(out, filepath.Join(run, x.Name()))
		}
		if len(ents) == 0 {
			out = append(out, run+" (empty)")
		}
	}
	for _, ext := range []string{".pid", ".exit"} {
		if p := filepath.Join(e.Cfg.DataDir, "units", inst+ext); fileExists(p) {
			out = append(out, p)
		}
	}
	return out
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// clusterLeftovers lists the database's slot and publication on the source
// and its origin on the target. Safe to call outside the test goroutine.
func clusterLeftovers(d orch.Database) ([]string, error) {
	ctx := context.Background()
	var out []string
	for _, c := range []struct {
		conn pg.Conn
		what string
		sql  string
		name string
	}{
		{srcConn, "slot", `SELECT count(*) FROM pg_replication_slots WHERE slot_name = $1`, d.SlotName},
		{srcConn.WithDB(d.SourceName), "publication", `SELECT count(*) FROM pg_publication WHERE pubname = $1`, d.SlotName},
		{dstConn, "origin", `SELECT count(*) FROM pg_replication_origin WHERE roname = $1`, d.OriginName},
	} {
		conn, err := pg.Connect(ctx, c.conn, 30*time.Second)
		if err != nil {
			return nil, err
		}
		var n int
		err = conn.QueryRow(ctx, c.sql, c.name).Scan(&n)
		conn.Close(ctx)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			out = append(out, c.what+" "+c.name)
		}
	}
	return out, nil
}

// TestNothingLeftBehind (Anco failure 19, R6.2, D141): restarting a
// database picked up the previous run's files on the runner. After Restart
// from zero, Run again, and Abort with Clean up, nothing of the earlier
// attempt is left on the runner or the clusters, and each new run starts
// from an empty run directory with no slot, publication or origin but those
// it creates itself.
func TestNothingLeftBehind(t *testing.T) {
	var mu sync.Mutex
	var launches []string // what each engine start found, "" when clean
	hooks := orch.TestHooks{BeforeEngineStart: func(d orch.Database, runDir string) {
		found := []string{}
		if ents, err := os.ReadDir(runDir); err == nil {
			for _, x := range ents {
				found = append(found, x.Name())
			}
			if len(ents) == 0 {
				found = append(found, "an empty run directory")
			}
		}
		cl, err := clusterLeftovers(d)
		if err != nil {
			cl = append(cl, "check failed: "+err.Error())
		}
		found = append(found, cl...)
		mu.Lock()
		launches = append(launches, fmt.Sprint(found))
		mu.Unlock()
	}}
	e := newEnv(t, "", hooks)
	a := uniq("it_leftover")
	seedDB(t, a, 20000)
	name := "Nothing left behind"
	id := e.defineMigration(name, []string{a}, nil)
	e.preflight(id)
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	e.waitDBState(id, a, 3*time.Minute, orch.DInSync)
	w := startWriter(t, a)
	time.Sleep(3 * time.Second)
	w.Stop()
	d := e.db(id, a)
	checkLaunches := func(when string, want int) {
		t.Helper()
		e.waitFor(time.Minute, fmt.Sprintf("%d engine start(s)", want), func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(launches) >= want
		})
		mu.Lock()
		defer mu.Unlock()
		if got := launches[want-1]; got != "[]" {
			t.Errorf("%s: the new run started beside %s", when, got)
		}
	}
	checkAfter := func(when string, wholeRun bool) {
		t.Helper()
		if left := runnerLeftovers(e, d.Instance); len(left) > 0 {
			t.Errorf("%s: left on the runner: %v", when, left)
		}
		// The roles dump belongs to the run, not to one database.
		if p := filepath.Join(e.Cfg.RunsDir(), e.migration(id).Migration.ShortID+"-roles"); wholeRun && fileExists(p) {
			t.Errorf("%s: left on the runner: %s", when, p)
		}
		cl, err := clusterLeftovers(d)
		if err != nil {
			t.Fatal(err)
		}
		if len(cl) > 0 {
			t.Errorf("%s: left on the clusters: %v", when, cl)
		}
	}
	checkLaunches("first start", 1)

	// Restart from zero of one database. Paused, so nothing launches before
	// the check.
	e.do("POST", "/api/v1/migrations/"+id+"/pause", nil, nil, 200)
	e.do("POST", "/api/v1/migrations/"+id+"/databases/"+a+"/restart", map[string]any{"confirm": a}, nil, 200)
	checkAfter("after Restart from zero", false)
	e.do("POST", "/api/v1/migrations/"+id+"/resume", nil, nil, 200)
	e.waitDBState(id, a, 3*time.Minute, orch.DInSync)
	checkLaunches("Restart from zero", 2)

	// Run again.
	var r struct {
		OperationID string `json:"operation_id"`
	}
	e.do("POST", "/api/v1/migrations/"+id+"/rerun", map[string]any{"confirm": name}, &r, 202)
	if op := e.waitOp(r.OperationID, 5*time.Minute); op.State != "done" {
		t.Fatalf("rerun: %s", op.Error)
	}
	checkAfter("after Run again", true)
	e.preflight(id)
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	e.waitDBState(id, a, 3*time.Minute, orch.DInSync)
	checkLaunches("Run again", 3)

	// Abort and clean up.
	e.abortAndClean(id, name)
	checkAfter("after Abort and Clean up", true)
}
