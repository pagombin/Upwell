//go:build integration

package integration

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/check"
	"github.com/pagombin/upwell/internal/pg"
	"github.com/pagombin/upwell/internal/pgpack"
)

// Failure 7 (Anco, 9 December 2026): the apply-rate warning compared 97.3
// commits a second with about 5 applied a second, but pg_stat_database's
// xact_commit counts read-only transactions too, so it overstated what the
// engine would have to apply. The check must measure the rows the source
// changes (pg_stat_user_tables) and say what it compares.
func TestPreflightWriteRateFromRowChanges(t *testing.T) {
	ctx := context.Background()
	reads, writes := uniq("it_reads"), uniq("it_writes")
	seedDB(t, reads, 100)
	seedDB(t, writes, 100)

	// The read-only database: many commits a second, no row changes.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		conn, err := pg.Connect(ctx, srcConn.WithDB(reads), time.Minute)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close(ctx)
		for {
			select {
			case <-stop:
				return
			default:
			}
			var n int
			conn.QueryRow(ctx, `SELECT count(*) FROM orders`).Scan(&n)
			time.Sleep(2 * time.Millisecond)
		}
	}()
	// The busy database: about 20 transactions a second, two rows each.
	w := startWriter(t, writes)
	defer func() { close(stop); wg.Wait(); w.Stop() }()
	time.Sleep(2 * time.Second)

	env := failClosedEnv(t, reads)
	env.Databases = append(env.Databases, pgpack.DB{Source: writes, Target: writes, SlotName: "upwell_wr_slot", Origin: "upwell_wr_slot"})
	env.Settings["wal_sample_seconds"] = 10
	got := map[string]check.Result{}
	(&pgpack.Runner{Env: env, Emit: func(r check.Result) {
		if r.CheckID == "apply_rate" {
			got[r.Database] = r
		}
	}}).Run(ctx)
	for _, db := range []string{reads, writes} {
		t.Logf("%s: %s %s evidence %v", db, got[db].Level, got[db].Message, got[db].Evidence)
	}
	if r := got[reads]; r.Level != check.OK || !strings.Contains(r.Message, "row") {
		t.Errorf("read-only database: apply_rate %s %q, want OK on its row changes", r.Level, r.Message)
	}
	if r := got[writes]; r.Level != check.Warning || !strings.Contains(r.Message, "row") {
		t.Errorf("busy database: apply_rate %s %q, want a warning on its row changes", r.Level, r.Message)
	}
}
