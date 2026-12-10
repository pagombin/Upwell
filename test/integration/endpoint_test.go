//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/pagombin/upwell/internal/check"
	"github.com/pagombin/upwell/internal/orch"
	"github.com/pagombin/upwell/internal/pgpack"
)

// Failure 1 (Anco, 9 December 2026): the target endpoint was PgBouncer,
// which knew only defaultdb. Preflight connected to defaultdb, then failed
// every check of every migrated database with "Could not check: FATAL:
// bouncer config error (08P01)", and nothing said the endpoint was a
// pooler. Preflight must give one blocker that names the cause and the fix,
// and so must the connection test.
func TestPreflightPoolerEndpoint(t *testing.T) {
	ctx := context.Background()
	db := uniq("it_pooldb")
	seedDB(t, db, 100)
	exec1(t, dstConn, "defaultdb", "CREATE DATABASE "+db)
	c, _ := startPgBouncerTo(t, "session", 6436, dstPort, "defaultdb")

	env := failClosedEnv(t, db)
	env.Target = c
	env.EngineVersion = pgpack.EngineBuildRequired
	var blockers []check.Result
	(&pgpack.Runner{Env: env, Emit: func(r check.Result) {
		if r.Level == check.Blocker {
			blockers = append(blockers, r)
		}
	}}).Run(ctx)
	for _, r := range blockers {
		t.Logf("blocker %s [%s %s]: %s", r.CheckID, r.Scope, r.Database, r.Message)
	}
	if len(blockers) != 1 {
		t.Fatalf("%d blockers, want exactly one (the pooler endpoint)", len(blockers))
	}
	b := blockers[0]
	if b.Scope != "target" || !strings.Contains(b.Message, "connection pooler") || !strings.Contains(b.Message+b.Remediation, "direct primary host and port") {
		t.Fatalf("the blocker does not say the target is a pooler and to use the direct primary: %s: %s / %s", b.CheckID, b.Message, b.Remediation)
	}

	// The wizard's connection test, before any database is selected, and
	// with the migrated database.
	for _, dbs := range [][]string{nil, {db}} {
		found := false
		for _, r := range orch.TestConnection(ctx, c, "target", dbs...) {
			t.Logf("connection test (%v) %-16s ok=%v %s", dbs, r.Name, r.OK, r.Message)
			if !r.OK && strings.Contains(r.Message, "connection pooler") && strings.Contains(r.Message, "direct primary host and port") {
				found = true
			}
		}
		if !found {
			t.Fatalf("the connection test (databases %v) does not say the endpoint is a pooler to replace with the direct primary", dbs)
		}
	}
}
