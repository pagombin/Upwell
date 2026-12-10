package pgpack

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pagombin/upwell/internal/check"
)

// selectionCheck resolves the database's object selection (D122): objects
// it cannot leave out block the start; what it leaves out is listed, and
// the other database checks skip it.
func (r *Runner) selectionCheck(ctx context.Context, sc *pgx.Conn, d DB) {
	if d.Selection.Mode == SelectAll && len(d.Selection.Objects) == 0 {
		return
	}
	t := time.Now()
	res, err := ResolveSelection(ctx, sc, d.Selection, nil)
	if err != nil {
		r.couldNotCheck("object_selection", "", d.Source, err, map[string]any{}, t)
		return
	}
	r.scope = res.Scope
	ev := map[string]any{"mode": d.Selection.Mode, "skipped": res.Skipped, "problems": res.Problems, "engine": r.Env.EngineVersion}
	if res.FiltersINI != "" && !EngineFiltersChanges(r.Env.EngineVersion) {
		r.emit("object_selection", "", d.Source, check.Blocker, true, "pgcopydb "+r.Env.EngineVersion+" streams the changes of the tables this selection leaves out (with test_decoding) and would apply them on the target.",
			"Run install.sh again; it builds pgcopydb "+EngineBuildRequired+".", ev, t)
		return
	}
	if len(res.Problems) > 0 {
		r.emit("object_selection", "", d.Source, check.Blocker, true, "The object selection cannot be migrated as chosen: "+strings.Join(res.Problems, "; ")+".",
			"Change the database's object selection: keep the objects the others need, or leave those out too.", ev, t)
		return
	}
	ok(r, "object_selection", "", d.Source, fmt.Sprintf("The object selection leaves %d object(s) out of the migration; the checks below skip them.", len(res.Skipped)), ev, t)
}
