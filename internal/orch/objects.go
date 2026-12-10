package orch

import (
	"bufio"
	"context"
	"os"
	"strings"
	"time"

	"github.com/pagombin/upwell/internal/pg"
	"github.com/pagombin/upwell/internal/pgpack"
)

// Object status (R0.2, D123): each source object the migration could
// carry, with what happened to it. Status comes from the catalogs of both
// sides, not from the engine's log; the log only supplies the statement
// and error of an object that is missing where it should be.

// Object states.
const (
	ObjPending  = "pending"  // not on the target yet, and the copy has not finished
	ObjDeployed = "deployed" // on the target
	ObjFailed   = "failed"   // missing on the target after the copy finished
	ObjSkipped  = "skipped"  // left out of the migration, with why
)

// ObjectState is one object's status.
type ObjectState struct {
	pgpack.InventoryItem
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	// Statement and Error: the restore statement that failed, from the
	// engine's log, when one names the object.
	Statement  string `json:"statement,omitempty"`
	Error      string `json:"error,omitempty"`
	TargetRows int64  `json:"target_rows,omitempty"`
	TargetSize int64  `json:"target_size_bytes,omitempty"`
}

// restoreError is a failed restore statement from the engine's log.
type restoreError struct{ err, stmt string }

// restoreErrors reads pg_restore's failures from an engine log: an
// "could not execute query: ERROR: ..." line, then "Command was: ...".
func restoreErrors(path string) []restoreError {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []restoreError
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var cur *restoreError
	for sc.Scan() {
		l := sc.Text()
		if i := strings.Index(l, "could not execute query: "); i >= 0 {
			out = append(out, restoreError{err: strings.TrimSpace(l[i+len("could not execute query: "):])})
			cur = &out[len(out)-1]
			continue
		}
		if i := strings.Index(l, "Command was: "); i >= 0 && cur != nil && cur.stmt == "" {
			cur.stmt = strings.TrimSpace(l[i+len("Command was: "):])
			cur = nil
		}
	}
	return out
}

// ObjectStatuses compares a database's source objects with its target.
func (o *Orchestrator) ObjectStatuses(ctx context.Context, migID, db string) ([]ObjectState, error) {
	m, err := o.GetMigration(ctx, migID)
	if err != nil {
		return nil, err
	}
	d, err := o.dbByName(ctx, m.ID, db)
	if err != nil {
		return nil, err
	}
	src, dst, err := o.Conns(ctx, m)
	if err != nil {
		return nil, err
	}
	sc, err := pg.Connect(ctx, src.WithDB(d.SourceName), 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer sc.Close(ctx)
	items, err := pgpack.Inventory(ctx, sc)
	if err != nil {
		return nil, err
	}
	exts, err := pgpack.ExtensionInventory(ctx, sc)
	if err != nil {
		return nil, err
	}
	items = append(exts, items...)
	var res pgpack.Resolved
	if d.Selection.Mode != pgpack.SelectAll || len(d.Selection.Objects) > 0 {
		if res, err = pgpack.ResolveSelection(ctx, sc, d.Selection, nil); err != nil {
			return nil, err
		}
	}
	skipped := map[string]string{}
	for _, s := range res.Skipped {
		skipped[s.Name] = s.Reason
	}
	outSchema := map[string]bool{}
	for _, s := range res.Scope.Schemas {
		outSchema[s] = true
	}
	onTarget := map[string]pgpack.InventoryItem{}
	if tc, err := pg.Connect(ctx, dst.WithDB(d.TargetName), 30*time.Second); err == nil {
		titems, ierr := pgpack.Inventory(ctx, tc)
		texts, eerr := pgpack.ExtensionInventory(ctx, tc)
		tc.Close(ctx)
		if ierr = firstErr(ierr, eerr); ierr != nil {
			return nil, ierr
		}
		for _, t := range append(texts, titems...) {
			onTarget[t.Kind+" "+t.Display] = t
		}
	} else if !strings.Contains(err.Error(), "does not exist") {
		return nil, err
	}
	finished := d.BaseCopyDone || d.State == DFailed || d.State == DRestartRequired
	errs := restoreErrors(o.runLog(d))
	out := make([]ObjectState, 0, len(items))
	for _, it := range items {
		st := ObjectState{InventoryItem: it}
		t, there := onTarget[it.Kind+" "+it.Display]
		switch {
		case it.Kind != "extension" && it.Kind != "schema" && outSchema[it.Schema], it.Kind == "schema" && outSchema[it.Schema]:
			st.Status, st.Reason = ObjSkipped, "its schema is left out"
		case skipped[it.Display] != "":
			st.Status, st.Reason = ObjSkipped, skipped[it.Display]
		case it.Kind == "schema" && it.Schema == "public":
			// Every database has one; pg_dump does not recreate it.
			st.Status = ObjDeployed
		case there:
			st.Status, st.TargetRows, st.TargetSize = ObjDeployed, t.Rows, t.SizeBytes
		case finished:
			st.Status, st.Reason = ObjFailed, "not on the target"
			for _, e := range errs {
				if e.stmt != "" && mentions(e.stmt, it) {
					st.Statement, st.Error, st.Reason = e.stmt, e.err, "the restore statement failed"
					break
				}
			}
		default:
			st.Status = ObjPending
		}
		out = append(out, st)
	}
	return out, nil
}

// mentions reports whether a restore statement names the object.
func mentions(stmt string, it pgpack.InventoryItem) bool {
	name := it.Name
	if it.Kind == "schema" || it.Kind == "extension" {
		name = it.Schema
		if it.Kind == "extension" {
			name = it.Name
		}
	}
	if name == "" || !strings.Contains(stmt, name) {
		return false
	}
	return it.Kind == "extension" || it.Kind == "schema" || strings.Contains(stmt, it.Schema+".") || strings.Contains(stmt, `"`+it.Schema+`".`)
}
