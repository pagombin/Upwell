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

// Failures 2 and 3 (Anco, 9 December 2026): the migration user could not
// read 245 tables and could not create the heartbeat schema, and the advice
// was generic ("Grant SELECT on them to the admin user"). doadmin, not a
// superuser, cannot grant pg_read_all_data; in the end the customer's
// doadmin credential was used. The fix must be exact and runnable: a GRANT
// script grouped by owner, the database owner's GRANT CREATE, and a plain
// statement of what the connected user cannot grant, with the admin
// credential as an explicit choice.
func TestPreflightPrivilegeScripts(t *testing.T) {
	ctx := context.Background()
	db := uniq("it_privfix")
	owner, other, mig := db+"_owner", db+"_other", db+"_mig"
	superSQL(t, srcPort, "postgres", fmt.Sprintf("CREATE ROLE %s NOLOGIN; CREATE ROLE %s NOLOGIN; CREATE ROLE %s LOGIN REPLICATION PASSWORD '%s'", owner, other, mig, password))
	t.Cleanup(func() {
		superSQL(t, srcPort, "postgres", fmt.Sprintf("DROP ROLE IF EXISTS %s; DROP ROLE IF EXISTS %s; DROP ROLE IF EXISTS %s", owner, other, mig))
	})
	superSQL(t, srcPort, "postgres", fmt.Sprintf("CREATE DATABASE %s OWNER %s", db, owner))
	t.Cleanup(func() { superSQL(t, srcPort, "postgres", "DROP DATABASE IF EXISTS "+db+" WITH (FORCE)") })
	superSQL(t, srcPort, db, fmt.Sprintf(`CREATE SCHEMA app AUTHORIZATION %[1]s;
		SET ROLE %[1]s; CREATE TABLE app."Orders"(id int PRIMARY KEY); CREATE TABLE public.items(id int PRIMARY KEY); RESET ROLE;
		GRANT CREATE ON SCHEMA public TO %[2]s; SET ROLE %[2]s; CREATE TABLE public.notes(id int PRIMARY KEY); RESET ROLE;`, owner, other))

	env := failClosedEnv(t, db)
	got := map[string]check.Result{}
	(&pgpack.Runner{Env: env, Emit: func(r check.Result) { got[r.CheckID] = r }}).Run(ctx)
	for _, id := range []string{"read_privs", "heartbeat_possible"} {
		r := got[id]
		t.Logf("%s: %s %s\nfix: %s\nfix_sql:\n%v", id, r.Level, r.Message, r.Remediation, r.Evidence["fix_sql"])
	}

	r := got["read_privs"]
	sql, _ := r.Evidence["fix_sql"].(string)
	if r.Level != check.Blocker {
		t.Fatalf("read_privs %s, want a blocker", r.Level)
	}
	// One block per owner, each statement under the role that can run it.
	ownerBlock := blockFor(sql, "-- run as "+owner)
	otherBlock := blockFor(sql, "-- run as "+other)
	for _, want := range []string{`GRANT USAGE ON SCHEMA app TO doadmin;`, `GRANT SELECT ON app."Orders" TO doadmin;`, `GRANT SELECT ON public.items TO doadmin;`} {
		if !strings.Contains(ownerBlock, want) {
			t.Errorf("the %s block lacks %q:\n%s", owner, want, sql)
		}
	}
	if !strings.Contains(otherBlock, `GRANT SELECT ON public.notes TO doadmin;`) || strings.Contains(otherBlock, "items") {
		t.Errorf("the %s block is wrong:\n%s", other, sql)
	}
	text := r.Message + " " + r.Remediation
	if !strings.Contains(text, "cannot grant pg_read_all_data") || !strings.Contains(text, "admin credential") {
		t.Errorf("read_privs does not say plainly that doadmin cannot grant pg_read_all_data and offer the admin credential: %s", text)
	}

	r = got["heartbeat_possible"]
	sql, _ = r.Evidence["fix_sql"].(string)
	if r.Level != check.Blocker || !strings.Contains(blockFor(sql, "-- run as "+owner), "GRANT CREATE ON DATABASE "+db+" TO doadmin;") {
		t.Errorf("heartbeat_possible %s: no GRANT CREATE ON DATABASE for the database owner %s:\n%s", r.Level, owner, sql)
	}
	if text := r.Message + " " + r.Remediation; !strings.Contains(text, "admin credential") {
		t.Errorf("heartbeat_possible does not offer the admin credential: %s", text)
	}

	// The Anco case itself: a migration user created through the API, and
	// tables owned by doadmin, which cannot grant it pg_read_all_data.
	superSQL(t, srcPort, db, `GRANT CREATE ON SCHEMA public TO doadmin; SET ROLE doadmin; CREATE TABLE public.ledger(id int PRIMARY KEY); RESET ROLE;`)
	env.Source.User = mig
	got = map[string]check.Result{}
	(&pgpack.Runner{Env: env, Emit: func(r check.Result) { got[r.CheckID] = r }}).Run(ctx)
	r = got["read_privs"]
	sql, _ = r.Evidence["fix_sql"].(string)
	t.Logf("read_privs as %s: %s %s\nfix: %s\nfix_sql:\n%s", mig, r.Level, r.Message, r.Remediation, sql)
	if !strings.Contains(blockFor(sql, "-- run as doadmin"), "GRANT SELECT ON public.ledger TO "+mig+";") {
		t.Errorf("no doadmin block granting public.ledger to %s:\n%s", mig, sql)
	}
	if text := r.Remediation; !strings.Contains(text, mig+" cannot grant pg_read_all_data") || !strings.Contains(text, "admin credential (on DigitalOcean, doadmin") {
		t.Errorf("read_privs as %s does not offer doadmin's credential as the choice: %s", mig, text)
	}
}

// blockFor is the part of a script from the line header to the next "-- run
// as" header.
func blockFor(script, header string) string {
	i := strings.Index(script, header+"\n")
	if i < 0 {
		return ""
	}
	rest := script[i+len(header)+1:]
	if j := strings.Index(rest, "-- run as "); j >= 0 {
		rest = rest[:j]
	}
	return rest
}
