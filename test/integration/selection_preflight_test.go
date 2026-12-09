//go:build integration

package integration

import (
	"strings"
	"testing"

	"github.com/pagombin/upwell/internal/orch"
)

// D122: preflight judges what the migration carries. A table left out by
// the object selection does not block it (leaving out a table without a
// replica identity is one reason to choose a selection), and a selection
// that cannot be migrated as chosen is a hard blocker.
func TestPreflightFollowsSelection(t *testing.T) {
	e := newEnv(t, "", orch.TestHooks{})
	db := uniq("it_sel_pre")
	seedDB(t, db, 500)
	exec1(t, srcConn, db, `CREATE TABLE nokey(a int, b text); INSERT INTO nokey SELECT g, 'x' FROM generate_series(1, 100) g;
		CREATE FUNCTION defv() RETURNS text LANGUAGE sql AS 'SELECT ''x''';
		CREATE TABLE uses_def (id int PRIMARY KEY, v text DEFAULT defv());`)
	id := e.defineMigration("Selection preflight", []string{db}, nil)
	blockers := func() map[string]string {
		out := map[string]string{}
		for _, r := range e.preflight(id).Results {
			if r.Level == "blocker" && r.Accepted == nil {
				out[r.CheckID] = r.Message
			}
		}
		return out
	}
	if b := blockers(); b["replica_identity"] == "" {
		t.Fatalf("no replica_identity blocker before the selection: %v", b)
	}
	var p orch.SelectionPreview
	e.do("PUT", "/api/v1/migrations/"+id+"/databases/"+db+"/selection", map[string]any{"mode": "exclude", "objects": []map[string]any{{"kind": "table", "schema": "public", "name": "nokey"}}}, &p, 200)
	if len(p.Problems) != 0 || len(p.Skipped) != 1 || p.Skipped[0].Name != "public.nokey" {
		t.Fatalf("preview %+v", p)
	}
	if b := blockers(); len(b) != 0 {
		t.Fatalf("blockers with the table left out: %v", b)
	}
	e.do("PUT", "/api/v1/migrations/"+id+"/databases/"+db+"/selection", map[string]any{"mode": "exclude", "objects": []map[string]any{
		{"kind": "table", "schema": "public", "name": "nokey"}, {"kind": "function", "schema": "public", "name": "defv"}}}, &p, 200)
	if len(p.Problems) != 1 {
		t.Fatalf("preview %+v", p)
	}
	b := blockers()
	if !strings.Contains(b["object_selection"], "uses_def") {
		t.Fatalf("no object_selection blocker: %v", b)
	}
	var v struct {
		Databases []orch.Database `json:"databases"`
	}
	e.do("GET", "/api/v1/migrations/"+id, nil, &v, 200)
	for _, d := range v.Databases {
		if d.SourceName == db && (d.Selection.Mode != "exclude" || len(d.Selection.Objects) != 2) {
			t.Fatalf("stored selection %+v", d.Selection)
		}
	}
	var objs []map[string]any
	e.do("GET", "/api/v1/migrations/"+id+"/databases/"+db+"/objects", nil, &objs, 200)
	kinds := map[string]bool{}
	for _, o := range objs {
		kinds[o["kind"].(string)] = true
	}
	for _, k := range []string{"schema", "table", "function"} {
		if !kinds[k] {
			t.Errorf("inventory lacks %s: %v", k, objs)
		}
	}
}
