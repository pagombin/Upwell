//go:build integration

package integration

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/orch"
)

// procTitle reads a process's title as ps shows it (pgcopydb rewrites its
// argv to name each sub-process).
func procTitle(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return ""
	}
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// unitProcs returns the live processes of a database's engine unit by title.
func (e *Env) unitProcs(id, db string) map[string][]int {
	var d dbDetail
	e.do("GET", "/api/v1/migrations/"+id+"/databases/"+db, nil, &d, 200)
	out := map[string][]int{}
	if d.Unit == nil {
		return out
	}
	for _, p := range d.Unit.Procs {
		t := procTitle(p)
		out[t] = append(out[t], p)
	}
	return out
}

// TestCopyProcessDiedSilently (Anco failure 14, R7.1, D140): the process
// that does the base copy dies and nothing reaches the engine's log (there,
// the log scanner was blind after Run again; here the main process is
// frozen so it cannot log), while the receiver keeps streaming. The database
// showed Base copy for a long time; the processes must say it failed within
// 30 seconds.
func TestCopyProcessDiedSilently(t *testing.T) {
	e := newEnv(t, "", orch.TestHooks{})
	a := uniq("it_copy_dies")
	seedDB(t, a, 1500000)
	id := e.defineMigration("Copy process dies", []string{a}, nil)
	e.preflight(id)
	e.do("POST", "/api/v1/migrations/"+id+"/start", map[string]any{"warnings_reviewed": true}, nil, 200)
	e.waitDBState(id, a, time.Minute, orch.DBaseCopy)
	main := e.mainPID(id, a)
	var clone int
	e.waitFor(time.Minute, "the copy and streaming processes", func() bool {
		ps := e.unitProcs(id, a)
		follow := false
		for title := range ps {
			if strings.HasPrefix(title, "pgcopydb: follow") {
				follow = true
			}
		}
		if c := ps["pgcopydb: clone"]; len(c) > 0 && follow {
			clone = c[0]
			return true
		}
		return false
	})
	// Freeze the main process (it would log the copy process's end), then
	// kill the copy process alone.
	if err := syscall.Kill(main, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(main, syscall.SIGCONT) })
	if err := syscall.Kill(clone, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	killed := time.Now()
	var d orch.Database
	e.waitFor(30*time.Second, "the database to leave Base copy", func() bool {
		d = e.db(id, a)
		return d.State == orch.DRestartRequired || d.State == orch.DFailed
	})
	t.Logf("after %s: %s (%s) %s", time.Since(killed).Round(time.Second), d.State, d.ErrorClass, d.LastError)
	if !strings.Contains(d.LastError, "copy process") {
		t.Fatalf("the error does not name the copy process: %q", d.LastError)
	}
	// Nothing of the engine keeps running.
	e.waitFor(30*time.Second, "the unit to stop", func() bool { return len(e.unitProcs(id, a)) == 0 })
	e.do("POST", "/api/v1/migrations/"+id+"/databases/"+a+"/restart", map[string]any{"confirm": a}, nil, 200)
	e.waitDBState(id, a, 5*time.Minute, orch.DInSync)
	e.abortAndClean(id, "Copy process dies")
}
