package orch

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pagombin/upwell/internal/pgpack"
)

// D123: a failed restore statement is read from the engine's log and
// attached to the object it names.
func TestRestoreErrorsNameTheObject(t *testing.T) {
	log := filepath.Join(t.TempDir(), "engine.log")
	os.WriteFile(log, []byte(engineLine("ERROR", `pg_restore: error: could not execute query: ERROR:  permission denied for function pg_buffercache_pages`)+
		engineLine("ERROR", `Command was: GRANT ALL ON FUNCTION public.pg_buffercache_pages() TO doadmin_group WITH GRANT OPTION;`)+
		engineLine("INFO", "Restoring 12 objects")+
		engineLine("ERROR", `pg_restore: error: could not execute query: ERROR:  function app.f(integer) does not exist`)+
		engineLine("ERROR", `Command was: CREATE TRIGGER t1 BEFORE INSERT ON app.keep FOR EACH ROW EXECUTE FUNCTION app.f();`)), 0o640)
	errs := restoreErrors(log)
	if len(errs) != 2 || errs[1].stmt == "" || errs[0].err != "ERROR:  permission denied for function pg_buffercache_pages" {
		t.Fatalf("errors %+v", errs)
	}
	trig := pgpack.InventoryItem{ObjRef: pgpack.ObjRef{Kind: "trigger", Schema: "app", Name: "t1", Table: "keep"}}
	if !mentions(errs[1].stmt, trig) || mentions(errs[0].stmt, trig) {
		t.Fatal("the trigger's statement was not matched to it alone")
	}
	other := pgpack.InventoryItem{ObjRef: pgpack.ObjRef{Kind: "table", Schema: "public", Name: "keep"}}
	if mentions(errs[1].stmt, other) {
		t.Fatal("a table of another schema matched")
	}
}
