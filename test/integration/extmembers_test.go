//go:build integration

package integration

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/pagombin/upwell/internal/check"
	"github.com/pagombin/upwell/internal/pgpack"
)

// Failure 11 (Anco, 9 December 2026): the conflict check flagged
// pg_buffercache, pg_stat_statements and pg_stat_statements_info. They are
// extension members: the source's pg_buffercache view existed on the target
// too, where a superuser had created the extension (as pgextwlist does), and
// the platform's own pg_stat_statements existed only on the target. A
// matching extension on the target is satisfied, not a conflict, and an
// extension's members are never objects "only on the target".
func TestPreflightIgnoresExtensionMembers(t *testing.T) {
	ctx := context.Background()
	db := uniq("it_extmem")
	seedDB(t, db, 50)
	exec1(t, dstConn, "defaultdb", "CREATE DATABASE "+db)
	superSQL(t, srcPort, db, "CREATE EXTENSION pg_buffercache")
	superSQL(t, dstPort, db, "CREATE EXTENSION pg_buffercache; CREATE EXTENSION pg_stat_statements")
	// A user object on both sides is still a conflict.
	exec1(t, dstConn, db, "CREATE TABLE clash(id int)")
	exec1(t, srcConn, db, "CREATE TABLE clash(id int)")

	env := failClosedEnv(t, db)
	got := map[string]check.Result{}
	(&pgpack.Runner{Env: env, Emit: func(r check.Result) { got[r.CheckID] = r }}).Run(ctx)
	for _, id := range []string{"dst_conflicts", "dst_extra_objects", "extensions"} {
		r := got[id]
		t.Logf("%s: %s %s evidence %v", id, r.Level, r.Message, r.Evidence)
	}
	for _, id := range []string{"dst_conflicts", "dst_extra_objects"} {
		ev := fmt.Sprint(got[id].Evidence)
		for _, member := range []string{"pg_buffercache", "pg_stat_statements"} {
			if strings.Contains(got[id].Message+ev, member) {
				t.Errorf("%s lists the extension member %s: %s %v", id, member, got[id].Message, got[id].Evidence)
			}
		}
	}
	if r := got["dst_conflicts"]; r.Level != check.Blocker || !strings.Contains(fmt.Sprint(r.Evidence), "public.clash") {
		t.Errorf("dst_conflicts %s %v: the user table on both sides must still conflict", r.Level, r.Evidence)
	}
	if r := got["dst_extra_objects"]; r.Level != check.OK {
		t.Errorf("dst_extra_objects %s: only extension members are on the target alone", r.Level)
	}
	if r := got["extensions"]; r.Level != check.OK || !strings.Contains(r.Message, "already installed on the target: pg_buffercache") {
		t.Errorf("extensions %s %q: pg_buffercache on the target must count as satisfied", r.Level, r.Message)
	}
}
