//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/orch"
)

// D122: a migration with an object selection, under both decoding plugins.
// The target already has its own public.mine (the reason it is left out):
// the copy, the change stream (including a multi-table TRUNCATE naming it),
// a restart from zero and the cutover must all leave it alone, the left-out
// table's changes must not reach the target, and verification must judge
// what was migrated and say GO.
func TestSelectionEndToEnd(t *testing.T) {
	for _, plugin := range plugins {
		t.Run(plugin, func(t *testing.T) { selectionE2E(t, plugin) })
	}
}

func selectionE2E(t *testing.T, plugin string) {
	e := newEnv(t, "", orch.TestHooks{})
	db := uniq("it_sel_e2e")
	seedDB(t, db, 2000)
	exec1(t, srcConn, db, `
		CREATE SCHEMA app;
		CREATE TABLE app.keep2 (id int PRIMARY KEY, v text);
		CREATE TABLE app.skip (id int PRIMARY KEY, v text);
		CREATE TABLE public.mine (id int PRIMARY KEY, v text);
		INSERT INTO app.keep2 SELECT g, 'k' FROM generate_series(1, 100) g;
		INSERT INTO app.skip SELECT g, 's' FROM generate_series(1, 100) g;
		INSERT INTO public.mine SELECT g, 'source' FROM generate_series(1, 50) g;
		CREATE VIEW app.v_skip AS SELECT * FROM app.skip;
		CREATE FUNCTION app.trgf() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN NEW.v := NEW.v || ''!''; RETURN NEW; END';
		CREATE TRIGGER t1 BEFORE INSERT ON app.keep2 FOR EACH ROW EXECUTE FUNCTION app.trgf();`)
	// The target's own table of the same name, with its own rows.
	exec1(t, dstConn, "defaultdb", "CREATE DATABASE "+db)
	exec1(t, dstConn, db, `CREATE TABLE public.mine (id int PRIMARY KEY, v text, target_only boolean DEFAULT true);
		INSERT INTO public.mine(id, v) SELECT g, 'target' FROM generate_series(1, 7) g;`)
	targetMine := func(when string) {
		t.Helper()
		if got := q(t, dstConn, db, `SELECT count(*)||' '||min(v)||' '||bool_and(target_only)::text FROM public.mine`); got != "7 target true" {
			t.Fatalf("%s: the target's own public.mine changed: %s", when, got)
		}
	}
	id := e.defineMigration("Selection e2e "+plugin, []string{db}, map[string]any{"decoding_plugin": plugin, "create_target_databases": true})
	var p orch.SelectionPreview
	e.do("PUT", "/api/v1/migrations/"+id+"/databases/"+db+"/selection", map[string]any{"mode": "exclude", "objects": []map[string]any{
		{"kind": "table", "schema": "public", "name": "mine"},
		{"kind": "table", "schema": "app", "name": "skip"},
		{"kind": "function", "schema": "app", "name": "trgf"},
	}}, &p, 200)
	if len(p.Problems) > 0 {
		t.Fatalf("problems: %v", p.Problems)
	}
	t.Logf("left out: %+v", p.Skipped)
	for _, r := range e.preflight(id).Results {
		if r.Level == "blocker" {
			t.Logf("preflight blocker %s: %s", r.CheckID, r.Message)
		}
	}
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	if d := e.waitDBState(id, db, 10*time.Minute, orch.DInSync, orch.DFailed, orch.DRestartRequired); d.State != orch.DInSync {
		t.Fatalf("%s: %s", d.State, d.LastError)
	}
	targetMine("after the base copy")
	for _, chk := range []struct{ what, sql, want string }{
		{"app.skip", `SELECT (to_regclass('app.skip') IS NULL)::text`, "true"},
		{"app.v_skip", `SELECT (to_regclass('app.v_skip') IS NULL)::text`, "true"},
		{"app.trgf", `SELECT count(*) FROM pg_proc WHERE proname = 'trgf'`, "0"},
		{"trigger t1", `SELECT count(*) FROM pg_trigger WHERE tgname = 't1'`, "0"},
		{"app.keep2", `SELECT count(*) FROM app.keep2`, "100"},
	} {
		if got := q(t, dstConn, db, chk.sql); got != chk.want {
			t.Errorf("target %s: %s, want %s", chk.what, got, chk.want)
		}
	}
	// D123: each object's status, from both catalogs.
	var objs []struct {
		Kind, Display, Status, Reason string
	}
	e.do("GET", "/api/v1/migrations/"+id+"/databases/"+db+"/objects/status", nil, &objs, 200)
	got := map[string]string{}
	for _, o := range objs {
		got[o.Kind+" "+o.Display] = o.Status
		if o.Status == "failed" || o.Status == "pending" {
			t.Errorf("object %s %s: %s %s", o.Kind, o.Display, o.Status, o.Reason)
		}
	}
	for k, want := range map[string]string{"table app.skip": "skipped", "view app.v_skip": "skipped", "function app.trgf()": "skipped", "trigger trigger app.keep2 t1": "skipped",
		"table public.mine": "skipped", "table app.keep2": "deployed", "table public.orders": "deployed", "schema app": "deployed"} {
		if got[k] != want {
			t.Errorf("object %s: %q, want %s", k, got[k], want)
		}
	}
	// Changes: to kept and left-out tables, and one TRUNCATE naming both.
	exec1(t, srcConn, db, `
		INSERT INTO public.mine SELECT g, 'source' FROM generate_series(51, 60) g;
		UPDATE public.mine SET v = 'changed' WHERE id <= 7;
		DELETE FROM public.mine WHERE id = 1;
		INSERT INTO app.skip SELECT g, 's' FROM generate_series(101, 120) g;
		INSERT INTO app.keep2 VALUES (101, 'k');
		UPDATE orders SET note = 'cdc' WHERE id <= 50;`)
	exec1(t, srcConn, db, `TRUNCATE public.mine, app.keep2`)
	exec1(t, srcConn, db, `INSERT INTO app.keep2 VALUES (1, 'after')`)
	e.waitFor(3*time.Minute, "the changes on the target", func() bool {
		return q(t, dstConn, db, `SELECT count(*) FROM orders WHERE note = 'cdc'`) == "50" && q(t, dstConn, db, `SELECT string_agg(v, ',') FROM app.keep2`) == "after!"
	})
	targetMine("after streaming")
	if d := e.db(id, db); d.State != orch.DInSync {
		t.Fatalf("after the changes: %s %s", d.State, d.LastError)
	}

	// Restart from zero: only what the migration carries is dropped.
	e.do("POST", "/api/v1/migrations/"+id+"/databases/"+db+"/restart", map[string]any{"confirm": db}, nil, 200)
	targetMine("after the restart's cleanup")
	if d := e.waitDBState(id, db, 10*time.Minute, orch.DInSync, orch.DFailed, orch.DRestartRequired); d.State != orch.DInSync {
		t.Fatalf("after the restart: %s: %s", d.State, d.LastError)
	}
	targetMine("after the second base copy")

	time.Sleep(10 * time.Second)
	e.startCutover(id)
	if v := e.migration(id).Migration.Flags.Verdict; v != "GO" {
		logVerification(t, e, id)
		t.Fatalf("verdict %s, want GO", v)
	}
	targetMine("after the cutover")
	for _, tbl := range []string{"orders", "items", "app.keep2"} {
		if s, d := q(t, srcConn, db, "SELECT count(*)||' '||md5(string_agg(x::text, ',' ORDER BY x::text)) FROM "+tbl+" x"), q(t, dstConn, db, "SELECT count(*)||' '||md5(string_agg(x::text, ',' ORDER BY x::text)) FROM "+tbl+" x"); s != d {
			t.Errorf("%s: source %s, target %s", tbl, s, d)
		}
	}
	e.cleanup(id, "Selection e2e "+plugin)
}
