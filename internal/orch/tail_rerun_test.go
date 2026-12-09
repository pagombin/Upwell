package orch

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/bus"
	"github.com/pagombin/upwell/internal/config"
	"github.com/pagombin/upwell/internal/engine/pgcopydb"
	"github.com/pagombin/upwell/internal/logx"
	"github.com/pagombin/upwell/internal/runner"
	"github.com/pagombin/upwell/internal/store"
)

func engineLine(level, msg string) string {
	return fmt.Sprintf("%s 4242 %-6s cli_clone_follow.c:1034   %s\n", time.Now().UTC().Format("2006-01-02 15:04:05.000"), level, msg)
}

// D119: Run again and Restart from zero delete the run directory, and the
// engine writes a new engine.log. The log reader kept its position in the old
// file; when the new file reused the inode (as ext4 does right after a
// delete) and had grown past that position before the next read, the reader
// skipped the new file's first lines. On the droplet (2026-12-09) those were
// the base copy's errors: the copy had failed two seconds in, the receive
// process kept running, and the database showed Base copy with nothing
// moving. A fresh start must read the new log from the beginning.
func TestFreshStartReadsTheNewLogFromTheStart(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir, LogDir: filepath.Join(dir, "logs")}
	os.MkdirAll(cfg.LogDir, 0o750)
	st, err := store.Open(filepath.Join(dir, "upwell.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := bus.New(64)
	lg, _ := logx.New(cfg.LogDir, st, b, "info", false)
	r, _ := runner.NewLocal(filepath.Join(dir, "state"))
	o := New(Deps{Config: cfg, Store: st, Engine: pgcopydb.New("pgcopydb", r), Runner: r, Logger: lg, Bus: b})

	file := filepath.Join(dir, "run", "engine.log")
	os.MkdirAll(filepath.Dir(file), 0o750)
	var old strings.Builder
	for i := 0; i < 300; i++ {
		old.WriteString(engineLine("INFO", fmt.Sprintf("Reported write_lsn 3B9/%08X, flush_lsn 3B9/0, replay_lsn 0/0", i)))
	}
	os.WriteFile(file, []byte(old.String()), 0o640)
	o.tails.attach("m1", "db1", file, 1)
	if c := o.tails.poll("m1", "db1"); c.errors != 0 {
		t.Fatalf("errors in the old log: %d", c.errors)
	}

	// The fresh start: the run directory is replaced and the engine fails at
	// once. Rewriting in place keeps the inode, as a reused one would.
	o.forgetRunLog("m1", "db1", file)
	var fresh strings.Builder
	fresh.WriteString(engineLine("ERROR", `pg_restore: error: could not execute query: ERROR:  permission denied for function pg_buffercache_pages`))
	fresh.WriteString(engineLine("ERROR", "Failed to prepare schema on the target database, see above for details"))
	for i := 0; i < 400; i++ {
		fresh.WriteString(engineLine("INFO", fmt.Sprintf("Reported write_lsn 3B9/%08X, flush_lsn 3B9/0, replay_lsn 0/0", i)))
	}
	os.WriteFile(file, []byte(fresh.String()), 0o640)
	o.tails.attach("m1", "db1", file, 1)
	c := o.tails.poll("m1", "db1")
	if c.errors == 0 || !strings.Contains(c.rootCause(), "pg_buffercache_pages") {
		t.Fatalf("the new log's errors were not read: errors %d, root cause %q", c.errors, c.rootCause())
	}
}
