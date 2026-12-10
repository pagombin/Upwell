package orch

import (
	"context"
	"time"

	"github.com/pagombin/upwell/internal/audit"
	"github.com/pagombin/upwell/internal/pg"
	"github.com/pagombin/upwell/internal/pgpack"
	"github.com/pagombin/upwell/internal/store"
)

// Object selection (D122): which of a database's objects a migration
// carries. Chosen before the start, like the databases themselves; resolved
// against the source catalog at every launch and at verification, so an
// object created on the source later follows the same rule.

// SelectionPreview is a selection with what it leaves out and why.
type SelectionPreview struct {
	Selection pgpack.Selection `json:"selection"`
	Skipped   []pgpack.Skipped `json:"skipped"`
	Problems  []string         `json:"problems"`
}

// DatabaseObjects lists the source objects a selection can name.
func (o *Orchestrator) DatabaseObjects(ctx context.Context, migID, db string) ([]pgpack.InventoryItem, error) {
	m, err := o.GetMigration(ctx, migID)
	if err != nil {
		return nil, err
	}
	d, err := o.dbByName(ctx, m.ID, db)
	if err != nil {
		return nil, err
	}
	src, _, err := o.Conns(ctx, m)
	if err != nil {
		return nil, err
	}
	c, err := pg.Connect(ctx, src.WithDB(d.SourceName), 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close(ctx)
	return pgpack.Inventory(ctx, c)
}

// resolveSelection applies d's selection to the source, with the schemas
// left out regardless (a provider's management schemas).
func (o *Orchestrator) resolveSelection(ctx context.Context, src pg.Conn, d Database, extraSchemas []string) (pgpack.Resolved, error) {
	if d.Selection.Mode == pgpack.SelectAll && len(d.Selection.Objects) == 0 && len(extraSchemas) == 0 {
		return pgpack.Resolved{}, nil
	}
	c, err := pg.Connect(ctx, src.WithDB(d.SourceName), 30*time.Second)
	if err != nil {
		return pgpack.Resolved{}, err
	}
	defer c.Close(ctx)
	return pgpack.ResolveSelection(ctx, c, d.Selection, extraSchemas)
}

func extensionConfigTables(ctx context.Context, src pg.Conn) ([]string, error) {
	c, err := pg.Connect(ctx, src, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close(ctx)
	return pgpack.ExtensionConfigTables(ctx, c)
}

// SelectionOf returns a database's selection and what it leaves out now.
func (o *Orchestrator) SelectionOf(ctx context.Context, migID, db string) (SelectionPreview, error) {
	m, err := o.GetMigration(ctx, migID)
	if err != nil {
		return SelectionPreview{}, err
	}
	d, err := o.dbByName(ctx, m.ID, db)
	if err != nil {
		return SelectionPreview{}, err
	}
	src, _, err := o.Conns(ctx, m)
	if err != nil {
		return SelectionPreview{}, err
	}
	r, err := o.resolveSelection(ctx, src, d, nil)
	if err != nil {
		return SelectionPreview{}, err
	}
	return preview(d.Selection, r), nil
}

func preview(s pgpack.Selection, r pgpack.Resolved) SelectionPreview {
	p := SelectionPreview{Selection: s, Skipped: r.Skipped, Problems: r.Problems}
	if p.Skipped == nil {
		p.Skipped = []pgpack.Skipped{}
	}
	if p.Problems == nil {
		p.Problems = []string{}
	}
	if p.Selection.Objects == nil {
		p.Selection.Objects = []pgpack.ObjRef{}
	}
	return p
}

// SetSelection stores a database's selection (before the start only) and
// returns what it leaves out. A selection with problems is stored, so the
// choice is not lost, and blocks preflight and the start until fixed.
func (o *Orchestrator) SetSelection(ctx context.Context, a audit.Actor, migID, db string, sel pgpack.Selection) (SelectionPreview, error) {
	m, err := o.GetMigration(ctx, migID)
	if err != nil {
		return SelectionPreview{}, err
	}
	if err := o.requireEditable(m); err != nil {
		return SelectionPreview{}, err
	}
	d, err := o.dbByName(ctx, m.ID, db)
	if err != nil {
		return SelectionPreview{}, err
	}
	switch sel.Mode {
	case pgpack.SelectAll, pgpack.SelectExclude, pgpack.SelectOnly:
	default:
		return SelectionPreview{}, uerr("invalid_selection", "Selection mode "+sel.Mode+" is not one of all, exclude or only.", "")
	}
	if sel.Mode == pgpack.SelectAll {
		sel.Objects = nil
	}
	if sel.Mode == pgpack.SelectOnly && len(sel.Objects) == 0 {
		return SelectionPreview{}, uerr("invalid_selection", "Choose at least one table or schema to migrate, or migrate everything.", "")
	}
	for _, r := range sel.Objects {
		switch r.Kind {
		case pgpack.KindSchema, pgpack.KindTable, pgpack.KindView, pgpack.KindMatView, pgpack.KindFunction, pgpack.KindProcedure, pgpack.KindTrigger:
		default:
			return SelectionPreview{}, uerr("invalid_selection", "Object kind "+r.Kind+" cannot be selected.", "")
		}
		if r.Schema == "" || (r.Kind != pgpack.KindSchema && r.Name == "") || (r.Kind == pgpack.KindTrigger && r.Table == "") {
			return SelectionPreview{}, uerr("invalid_selection", "Each selected object needs its schema and name (and a trigger its table).", "")
		}
	}
	d.Selection = sel
	src, _, err := o.Conns(ctx, m)
	if err != nil {
		return SelectionPreview{}, err
	}
	r, err := o.resolveSelection(ctx, src, d, nil)
	if err != nil {
		return SelectionPreview{}, err
	}
	val := ""
	if sel.Mode != pgpack.SelectAll {
		val = toJSON(sel)
	}
	if _, err := o.st.DB.ExecContext(ctx, `UPDATE migration_databases SET selection=NULLIF(?, ''), updated_at=? WHERE id=?`, val, store.Now(), d.ID); err != nil {
		return SelectionPreview{}, err
	}
	o.updateFlags(ctx, m.ID, func(f *Flags) { f.PreflightOK = false })
	o.audit.Append(ctx, a, "migration.selection", m.ID, nil, map[string]any{"database": d.SourceName, "selection": sel})
	o.refreshState(ctx, m.ID)
	return preview(sel, r), nil
}

// scopeOf is what d's selection leaves out, for the comparisons and
// copies that follow the engine (verification, drift, sequences). On an
// error it returns the empty scope, which compares everything: a table
// left out then shows as missing, never as verified (fail closed).
func (o *Orchestrator) scopeOf(ctx context.Context, m Migration, src pg.Conn, d Database) pgpack.Scope {
	if d.Selection.Mode == pgpack.SelectAll && len(d.Selection.Objects) == 0 {
		return pgpack.Scope{}
	}
	r, err := o.resolveSelection(ctx, src, d, nil)
	if err != nil {
		o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "resolving the object selection: %v; comparing every object", err)
		return pgpack.Scope{}
	}
	return r.Scope
}
