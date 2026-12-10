//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/pg"
	"github.com/pagombin/upwell/internal/pgpack"
)

// D122: a selection resolved against the source catalog. Objects that need
// something left out go with it (and say why); objects that cannot go
// without breaking a table that stays are problems that block the start.
func TestResolveSelection(t *testing.T) {
	db := uniq("it_select")
	dropDB(t, db)
	superSQL(t, srcPort, "postgres", "CREATE DATABASE "+db)
	t.Cleanup(func() { dropDB(t, db) })
	superSQL(t, srcPort, db, `
		CREATE SCHEMA app; CREATE SCHEMA arch;
		CREATE TABLE app.keep (id serial PRIMARY KEY, v text);
		CREATE TABLE app.drop_me (id serial PRIMARY KEY, k int REFERENCES app.keep(id));
		CREATE TABLE app."Mixed Case" (id int PRIMARY KEY);
		CREATE TABLE app.child (id int PRIMARY KEY, d int REFERENCES app.drop_me(id));
		CREATE TABLE arch.old (id int);
		CREATE VIEW app.v_drop AS SELECT * FROM app.drop_me;
		CREATE VIEW app.v_keep AS SELECT * FROM app.keep;
		CREATE MATERIALIZED VIEW app.mv AS SELECT count(*) FROM app.drop_me;
		CREATE FUNCTION app.trgf() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
		CREATE TRIGGER t1 BEFORE INSERT ON app.keep FOR EACH ROW EXECUTE FUNCTION app.trgf();
		CREATE FUNCTION app.defv() RETURNS text LANGUAGE sql AS 'SELECT ''x''';
		CREATE TABLE app.uses_def (id int, v text DEFAULT app.defv());
		CREATE PROCEDURE app.p(a int) LANGUAGE sql AS 'SELECT 1';
	`)
	ctx := context.Background()
	c, err := pg.Connect(ctx, srcConn.WithDB(db), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	skipped := func(r pgpack.Resolved) map[string]string {
		m := map[string]string{}
		for _, s := range r.Skipped {
			m[s.Name] = s.Reason
		}
		return m
	}

	t.Run("exclude", func(t *testing.T) {
		r, err := pgpack.ResolveSelection(ctx, c, pgpack.Selection{Mode: pgpack.SelectExclude, Objects: []pgpack.ObjRef{
			{Kind: "table", Schema: "app", Name: "drop_me"},
			{Kind: "table", Schema: "app", Name: "Mixed Case"},
			{Kind: "function", Schema: "app", Name: "trgf"},
			{Kind: "procedure", Schema: "app", Name: "p", Args: "a integer"},
			{Kind: "schema", Schema: "arch"},
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("filters:\n%s\nskip items: %v\nskipped: %v\nproblems: %v", r.FiltersINI, r.SkipItems, r.Skipped, r.Problems)
		if len(r.Problems) != 0 {
			t.Errorf("problems: %v", r.Problems)
		}
		sk := skipped(r)
		for _, n := range []string{"app.drop_me", `app."Mixed Case"`, "app.v_drop", "app.mv", "app.trgf()", "app.p(IN a integer)", "trigger app.keep t1", "constraint app.child child_d_fkey", "arch"} {
			if sk[n] == "" {
				t.Errorf("%s not skipped", n)
			}
		}
		for _, n := range []string{"app.keep", "app.v_keep", "app.child", "app.drop_me_id_seq"} {
			if n == "app.drop_me_id_seq" {
				if sk[n] == "" {
					t.Errorf("owned sequence %s not skipped with its table", n)
				}
				continue
			}
			if sk[n] != "" {
				t.Errorf("%s skipped: %s", n, sk[n])
			}
		}
		for _, want := range []string{"[exclude-schema]\narch\n", "\napp.drop_me\n", "\napp.Mixed Case\n"} {
			if !strings.Contains(r.FiltersINI, want) {
				t.Errorf("filters lack %q", want)
			}
		}
		if strings.Contains(r.FiltersINI, "include-only") {
			t.Errorf("exclude mode wrote include-only")
		}
		var hasMV bool
		for _, s := range r.SkipItems {
			if s == "name app mv postgres" {
				hasMV = true
			}
		}
		if !hasMV {
			t.Errorf("no skip item for the materialized view's data: %v", r.SkipItems)
		}
	})

	t.Run("problem", func(t *testing.T) {
		r, err := pgpack.ResolveSelection(ctx, c, pgpack.Selection{Mode: pgpack.SelectExclude, Objects: []pgpack.ObjRef{
			{Kind: "function", Schema: "app", Name: "defv"},
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "uses_def") {
			t.Errorf("problems %v; want the default of app.uses_def", r.Problems)
		}
	})

	t.Run("only", func(t *testing.T) {
		r, err := pgpack.ResolveSelection(ctx, c, pgpack.Selection{Mode: pgpack.SelectOnly, Objects: []pgpack.ObjRef{
			{Kind: "table", Schema: "app", Name: "keep"},
			{Kind: "table", Schema: "app", Name: "uses_def"},
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("filters:\n%s\nskipped: %v\nproblems: %v", r.FiltersINI, r.Skipped, r.Problems)
		if len(r.Problems) != 0 {
			t.Errorf("problems: %v", r.Problems)
		}
		if !strings.Contains(r.FiltersINI, "[include-only-table]\napp.keep\napp.uses_def\n") || strings.Contains(r.FiltersINI, "exclude-table") {
			t.Errorf("filters:\n%s", r.FiltersINI)
		}
		sk := skipped(r)
		for _, n := range []string{"app.drop_me", "app.child", "arch.old", "app.v_drop", "app.mv"} {
			if sk[n] == "" {
				t.Errorf("%s not skipped", n)
			}
		}
		for _, n := range []string{"app.keep", "app.v_keep", "trigger app.keep t1", "app.trgf()", "app.defv()"} {
			if sk[n] != "" {
				t.Errorf("%s skipped: %s", n, sk[n])
			}
		}
	})

	t.Run("unfilterable name", func(t *testing.T) {
		superSQL(t, srcPort, db, `CREATE TABLE app."a,b" (id int)`)
		defer superSQL(t, srcPort, db, `DROP TABLE app."a,b"`)
		r, err := pgpack.ResolveSelection(ctx, c, pgpack.Selection{Mode: pgpack.SelectExclude, Objects: []pgpack.ObjRef{{Kind: "table", Schema: "app", Name: "a,b"}}}, nil)
		if err != nil || len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "filter file") {
			t.Errorf("problems %v (%v)", r.Problems, err)
		}
		// Left out with its whole schema, it needs no name.
		r, _ = pgpack.ResolveSelection(ctx, c, pgpack.Selection{Mode: pgpack.SelectExclude, Objects: []pgpack.ObjRef{{Kind: "schema", Schema: "app"}}}, nil)
		if len(r.Problems) != 0 {
			t.Errorf("schema left out: problems %v", r.Problems)
		}
	})

	t.Run("unknown", func(t *testing.T) {
		r, _ := pgpack.ResolveSelection(ctx, c, pgpack.Selection{Mode: pgpack.SelectExclude, Objects: []pgpack.ObjRef{{Kind: "table", Schema: "app", Name: "nope"}}}, nil)
		if len(r.Problems) != 1 {
			t.Errorf("problems %v", r.Problems)
		}
	})
}
