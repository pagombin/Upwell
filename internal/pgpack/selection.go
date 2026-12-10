package pgpack

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/pagombin/upwell/internal/pg"
)

// Object selection (D122): which of a database's objects a migration
// carries. The default is everything, in pg_dump's dependency order; a
// selection only removes objects from that order and never reorders it.

// Selection modes.
const (
	SelectAll     = ""        // every object
	SelectExclude = "exclude" // every object except Objects
	SelectOnly    = "only"    // only the tables (and schemas' tables) in Objects; other kinds listed are excluded
)

// Object kinds a selection names.
const (
	KindSchema    = "schema"
	KindTable     = "table"
	KindView      = "view"
	KindMatView   = "matview"
	KindFunction  = "function"
	KindProcedure = "procedure"
	KindTrigger   = "trigger"
)

// ObjRef names one source object. Args is a function's identity arguments
// (pg_get_function_identity_arguments); Table is a trigger's table.
type ObjRef struct {
	Kind   string `json:"kind"`
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Args   string `json:"args,omitempty"`
	Table  string `json:"table,omitempty"`
}

// Key is the object's identity from its raw (unquoted) parts; the catalog
// side builds the same string.
func (o ObjRef) Key() string {
	switch o.Kind {
	case KindSchema:
		return o.Schema
	case KindFunction, KindProcedure:
		// A procedure's identity arguments carry their mode ("IN a
		// integer"); IN is the default and may be left out.
		args := strings.Split(o.Args, ", ")
		for i, a := range args {
			args[i] = strings.TrimPrefix(a, "IN ")
		}
		return o.Schema + "\x00" + o.Name + "\x00" + strings.Join(args, ", ")
	case KindTrigger:
		return o.Schema + "\x00" + o.Table + "\x00" + o.Name
	default:
		return o.Schema + "\x00" + o.Name
	}
}

// String names the object for people.
func (o ObjRef) String() string {
	switch o.Kind {
	case KindSchema:
		return "schema " + pgx.Identifier{o.Schema}.Sanitize()
	case KindFunction, KindProcedure:
		return o.Kind + " " + pgx.Identifier{o.Schema, o.Name}.Sanitize() + "(" + o.Args + ")"
	case KindTrigger:
		return "trigger " + pgx.Identifier{o.Name}.Sanitize() + " on " + pgx.Identifier{o.Schema, o.Table}.Sanitize()
	default:
		return o.Kind + " " + pgx.Identifier{o.Schema, o.Name}.Sanitize()
	}
}

// Selection is one database's choice.
type Selection struct {
	Mode    string   `json:"mode"`
	Objects []ObjRef `json:"objects,omitempty"`
}

// Skipped is an object left out, with why.
type Skipped struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Scope is what every catalog comparison leaves out, as name arrays usable
// on both clusters (OIDs differ between them).
type Scope struct {
	Schemas     []string // raw schema names
	Relations   []string // format('%I.%I'): tables, partitions, sequences, views, matviews
	Functions   []string // format('%I.%I')||'('||identity args||')'
	Triggers    []string // format('%I.%I', schema, table)||' '||trigger
	Constraints []string // format('%I.%I', schema, table)||' '||constraint
	// QSchemas are Schemas as quote_ident writes them.
	QSchemas []string
}

// Keeps reports whether a catalog listing's value is inside the scope. The
// value starts with the object's name as the Scope fields write it (a
// relation, function, "table trigger" or "table constraint"), followed by
// nothing or a space and more.
func (s Scope) Keeps(v string) bool {
	for _, q := range s.QSchemas {
		if strings.HasPrefix(v, q+".") {
			return false
		}
	}
	for _, l := range [][]string{s.Relations, s.Functions, s.Triggers, s.Constraints} {
		for _, r := range l {
			if v == r || strings.HasPrefix(v, r+" ") {
				return false
			}
		}
	}
	return true
}

// KeepsIndex is Keeps for an index definition (pg_get_indexdef): the
// index is in scope when its table is.
func (s Scope) KeepsIndex(def string) bool {
	for _, on := range []string{" ON ONLY ", " ON "} {
		if i := strings.Index(def, on); i >= 0 {
			return s.Keeps(def[i+len(on):])
		}
	}
	return true
}

// Empty reports whether the scope leaves nothing out.
func (s Scope) Empty() bool {
	return len(s.Schemas)+len(s.Relations)+len(s.Functions)+len(s.Triggers)+len(s.Constraints) == 0
}

// Args are the scope's arrays, in the order the predicates below use:
// $1 schemas, $2 relations, $3 functions, $4 triggers, $5 constraints.
func nz(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func (s Scope) Args() []any {
	return []any{nz(s.Schemas), nz(s.Relations), nz(s.Functions), nz(s.Triggers), nz(s.Constraints)}
}

// relIn is the predicate keeping relation c in namespace n inside the scope.
func relIn(c, n string) string {
	return fmt.Sprintf("%[2]s.nspname <> ALL($1::text[]) AND format('%%I.%%I', %[2]s.nspname, %[1]s.relname) <> ALL($2::text[])", c, n)
}

// Resolved is a selection applied to the source's catalog.
type Resolved struct {
	Scope Scope
	// FiltersINI is pgcopydb's --filters file ("" when nothing is
	// filtered by table or schema).
	FiltersINI string
	// SkipItems are restore entries the engine leaves out (patch 0015).
	SkipItems []string
	Skipped   []Skipped
	// Problems block the start: an object kept that needs one left out
	// (a column default calling an excluded function, for example).
	Problems []string
}

type catObj struct {
	cls, oid uint32
	kind     string // table, partition, sequence, view, matview, function, procedure, trigger, constraint, index, default, rule, type, other
	key      string // Scope key
	display  string
	schema   string
	owner    string
	relOid   uint32 // a trigger's, constraint's, index's or default's table; a rule's view
	aclName  string // ACL restore name tail: "<kind> <tag>"
	tag      string // COMMENT restore name tail
	raw      string // the relation's or function's own name, unquoted
	ref      string // ObjRef.Key of the object
}

const (
	clsClass      = 1259
	clsProc       = 1255
	clsTrigger    = 2620
	clsConstraint = 2606
)

// ResolveSelection applies sel to the source database c is connected to.
// extraSchemas are schemas left out regardless (provider extensions, D76).
func ResolveSelection(ctx context.Context, c *pgx.Conn, sel Selection, extraSchemas []string) (Resolved, error) {
	var res Resolved
	outSchemas := map[string]bool{}
	for _, s := range extraSchemas {
		outSchemas[s] = true
	}
	if sel.Mode == SelectAll && len(sel.Objects) == 0 && len(outSchemas) == 0 {
		return res, nil
	}
	if sel.Mode != SelectAll && sel.Mode != SelectExclude && sel.Mode != SelectOnly {
		return res, fmt.Errorf("unknown selection mode %q", sel.Mode)
	}
	objs, deps, err := loadCatalog(ctx, c)
	if err != nil {
		return res, err
	}
	byKey := map[string]*catObj{}
	byOid := map[[2]uint32]*catObj{}
	for i := range objs {
		o := &objs[i]
		byOid[[2]uint32{o.cls, o.oid}] = o
		if o.ref != "" {
			byKey[o.kind+" "+o.ref] = o
		}
	}
	out := map[*catObj]string{} // object -> reason
	add := func(o *catObj, why string) {
		if _, ok := out[o]; !ok {
			out[o] = why
		}
	}
	lookup := func(r ObjRef) *catObj {
		k := r.Key()
		switch r.Kind {
		case KindTable:
			if o := byKey["table "+k]; o != nil {
				return o
			}
			return byKey["partitioned "+k]
		case KindView:
			return byKey["view "+k]
		case KindMatView:
			return byKey["matview "+k]
		case KindFunction:
			return byKey["function "+k]
		case KindProcedure:
			return byKey["procedure "+k]
		case KindTrigger:
			return byKey["trigger "+k]
		}
		return nil
	}
	tableKinds := map[string]bool{"table": true, "partitioned": true}
	only := map[*catObj]bool{}
	onlySchemas := map[string]bool{}
	for _, r := range sel.Objects {
		if r.Kind == KindSchema {
			if strings.Contains(r.Schema, ".") || !filterSafe(r.Schema) {
				res.Problems = append(res.Problems, fmt.Sprintf("schema %s: the engine's filter file cannot name it (a dot, double quote, comma, brace, backslash, =, ;, # or bracket, or a leading or trailing space)", r.Schema))
				continue
			}
			if sel.Mode == SelectOnly {
				onlySchemas[r.Schema] = true
			} else {
				outSchemas[r.Schema] = true
			}
			continue
		}
		o := lookup(r)
		if o == nil {
			res.Problems = append(res.Problems, fmt.Sprintf("%s is not in the source database (run discovery again)", r))
			continue
		}
		if sel.Mode == SelectOnly && tableKinds[o.kind] {
			only[o] = true
			continue
		}
		add(o, "left out by you")
	}
	// Tables: in "only" mode everything not chosen (and not in a chosen
	// schema) is out, but the heartbeat table always travels.
	for i := range objs {
		o := &objs[i]
		if !tableKinds[o.kind] || o.relOid != 0 { // partitions follow their parent below
			continue
		}
		switch {
		case outSchemas[o.schema]:
			add(o, "its schema is left out")
		case sel.Mode == SelectOnly && !only[o] && !onlySchemas[o.schema] && o.schema != "upwell":
			add(o, "not among the tables you chose")
		}
	}
	// A partitioned table's partitions, and a table's owned sequences,
	// follow it; so does everything in a schema left out.
	removable := map[string]bool{"view": true, "matview": true, "trigger": true, "constraint": true, "function": true, "procedure": true, "sequence": true, "rule": true}
	changed := true
	for changed {
		changed = false
		for _, d := range deps {
			dep := byOid[[2]uint32{d.cls, d.oid}]
			ref := byOid[[2]uint32{d.refCls, d.refOid}]
			if dep == nil || ref == nil {
				continue
			}
			if _, refOut := out[ref]; !refOut {
				continue
			}
			if _, already := out[dep]; already {
				continue
			}
			reason := fmt.Sprintf("depends on %s, which is not migrated", ref.display)
			ownTable := dep.relOid != 0 && ref.cls == clsClass && dep.relOid == ref.oid
			switch {
			case ownTable:
				// A partition, trigger, index, default or constraint goes
				// with its table.
				add(dep, fmt.Sprintf("its table %s is not migrated", ref.display))
				changed = true
			case removable[dep.kind]:
				add(dep, reason)
				changed = true
			}
		}
	}
	// What stays but needs something left out: a default, check constraint
	// or index of a table that stays cannot be left out on its own.
	for _, d := range deps {
		dep := byOid[[2]uint32{d.cls, d.oid}]
		ref := byOid[[2]uint32{d.refCls, d.refOid}]
		if dep == nil || ref == nil {
			continue
		}
		if _, refOut := out[ref]; !refOut {
			continue
		}
		if _, depOut := out[dep]; depOut {
			continue
		}
		res.Problems = append(res.Problems, fmt.Sprintf("%s uses %s, which is left out: keep %s, or leave out the table too", dep.display, ref.display, ref.display))
	}
	// The engine's filter file is an INI file whose table names are split
	// at the first dot; the engine then builds SQL array literals from them
	// without escaping, and a quoted name keeps its closing quote (pgcopydb
	// 0.18 filtering.c). Names are written unquoted, so only names those
	// steps read back unchanged can be filtered.
	unnameable := func(o *catObj) bool {
		return strings.ContainsAny(o.schema, ".") || !filterSafe(o.schema) || !filterSafe(o.raw)
	}
	const why = "the engine's filter file cannot name it (a dot in the schema name; a double quote, comma, brace, backslash, =, ;, # or bracket; or a leading or trailing space)"
	for o := range out {
		if (o.kind == "table" || o.kind == "partitioned" || o.kind == "partition") && !outSchemas[o.schema] && unnameable(o) {
			res.Problems = append(res.Problems, fmt.Sprintf("table %s: %s; rename it or leave its whole schema out", o.display, why))
		}
	}
	if sel.Mode == SelectOnly {
		for i := range objs {
			o := &objs[i]
			if _, isOut := out[o]; !isOut && (tableKinds[o.kind] || o.kind == "partition") && !outSchemas[o.schema] && unnameable(o) {
				res.Problems = append(res.Problems, fmt.Sprintf("table %s: %s; rename it or choose its whole schema", o.display, why))
			}
		}
	}
	// Scope, filters and skip entries.
	var exTables []string
	for s := range outSchemas {
		res.Scope.Schemas = append(res.Scope.Schemas, s)
	}
	quoted := map[string]string{}
	if len(res.Scope.Schemas) > 0 {
		if err := pg.QueryRow(ctx, c, `SELECT array_agg(quote_ident(x) ORDER BY o) FROM unnest($1::text[]) WITH ORDINALITY u(x, o)`, res.Scope.Schemas).Scan(&res.Scope.QSchemas); err != nil {
			return res, err
		}
		for i, s := range res.Scope.Schemas {
			quoted[s] = res.Scope.QSchemas[i]
		}
	}
	for o, why := range out {
		if outSchemas[o.schema] {
			continue
		}
		switch o.kind {
		case "table", "partitioned", "partition", "sequence", "view", "matview", "function", "procedure", "trigger", "constraint":
			res.Skipped = append(res.Skipped, Skipped{Kind: o.kind, Name: o.display, Reason: why})
		}
		switch o.kind {
		case "table", "partitioned", "partition":
			res.Scope.Relations = append(res.Scope.Relations, o.key)
			exTables = append(exTables, o.iniName())
		case "sequence", "view", "matview":
			res.Scope.Relations = append(res.Scope.Relations, o.key)
		case "function", "procedure":
			res.Scope.Functions = append(res.Scope.Functions, o.key)
		case "trigger":
			res.Scope.Triggers = append(res.Scope.Triggers, o.key)
		case "constraint":
			res.Scope.Constraints = append(res.Scope.Constraints, o.key)
		}
		switch o.kind {
		case "view", "matview", "function", "procedure", "trigger", "constraint":
			res.SkipItems = append(res.SkipItems, fmt.Sprintf("oid %d %d", o.cls, o.oid))
			if o.aclName != "" {
				res.SkipItems = append(res.SkipItems, "name "+o.schema+" "+o.aclName+" "+o.owner)
			}
			if o.tag != "" {
				res.SkipItems = append(res.SkipItems, "name "+o.schema+" "+o.tag+" "+o.owner)
			}
			if o.kind == "matview" {
				// MATERIALIZED VIEW DATA, the refresh, has its own entry.
				res.SkipItems = append(res.SkipItems, "name "+o.schema+" "+o.raw+" "+o.owner)
			}
		}
	}
	for s := range outSchemas {
		res.Skipped = append(res.Skipped, Skipped{Kind: "schema", Name: quoted[s], Reason: map[bool]string{true: "a provider's management schema", false: "left out by you"}[contains(extraSchemas, s)]})
	}
	var ini strings.Builder
	if len(outSchemas) > 0 {
		ini.WriteString("[exclude-schema]\n")
		for _, s := range sortedKeys(outSchemas) {
			ini.WriteString(s + "\n")
		}
	}
	if sel.Mode == SelectOnly {
		// pgcopydb refuses include-only-table with exclude-table: list what
		// stays instead, partitions and the heartbeat included.
		ini.WriteString("[include-only-table]\n")
		var keep []string
		for i := range objs {
			o := &objs[i]
			if (tableKinds[o.kind] || o.kind == "partition") && !outSchemas[o.schema] {
				if _, isOut := out[o]; !isOut {
					keep = append(keep, o.iniName())
				}
			}
		}
		sort.Strings(keep)
		ini.WriteString(strings.Join(keep, "\n") + "\n")
	} else if len(exTables) > 0 {
		sort.Strings(exTables)
		ini.WriteString("[exclude-table]\n" + strings.Join(exTables, "\n") + "\n")
	}
	res.FiltersINI = ini.String()
	res.Problems = dedupe(res.Problems)
	sort.Slice(res.Skipped, func(i, j int) bool { return res.Skipped[i].Name < res.Skipped[j].Name })
	sort.Strings(res.SkipItems)
	res.SkipItems = dedupe(res.SkipItems)
	for _, v := range [][]string{res.Scope.Schemas, res.Scope.QSchemas, res.Scope.Relations, res.Scope.Functions, res.Scope.Triggers, res.Scope.Constraints} {
		sort.Strings(v)
	}
	return res, nil
}

func dedupe(l []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range l {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	var k []string
	for s := range m {
		k = append(k, s)
	}
	sort.Strings(k)
	return k
}

// iniName is a table as pgcopydb's filter file reads it: schema and name
// raw, split at the first dot (see filterSafe).
func (o *catObj) iniName() string {
	return o.schema + "." + o.raw
}

// filterSafe reports whether a name survives pgcopydb's filter file and the
// array literals it builds from it unchanged.
func filterSafe(n string) bool {
	return n != "" && !strings.ContainsAny(n, "\"\\,{}=;#[]\n\r") && strings.TrimSpace(n) == n
}

type depRow struct{ cls, oid, refCls, refOid uint32 }

// loadCatalog reads the user objects of the source database and the
// dependencies between them that a selection follows.
func loadCatalog(ctx context.Context, c *pgx.Conn) ([]catObj, []depRow, error) {
	const userNS = `n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'`
	const notExt = `NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.objid = %s AND e.classid = %s AND e.deptype = 'e')`
	var objs []catObj
	rows, err := pg.Query(ctx, c, `SELECT c.oid, c.relkind::text, n.nspname, c.relname, pg_get_userbyid(c.relowner), format('%I.%I', n.nspname, c.relname),
			COALESCE((SELECT i.inhparent FROM pg_inherits i WHERE i.inhrelid = c.oid AND c.relispartition), 0)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+userNS+` AND c.relkind IN ('r','p','v','m','S','f') AND `+fmt.Sprintf(notExt, "c.oid", "'pg_class'::regclass"))
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var o catObj
		var relkind, relname string
		var parent uint32
		if err := rows.Scan(&o.oid, &relkind, &o.schema, &relname, &o.owner, &o.key, &parent); err != nil {
			rows.Close()
			return nil, nil, err
		}
		o.cls = clsClass
		o.display = o.key
		o.relOid = parent
		o.raw = relname
		o.ref = ObjRef{Kind: KindTable, Schema: o.schema, Name: relname}.Key()
		switch relkind {
		case "r", "f":
			o.kind = "table"
			if parent != 0 {
				o.kind = "partition"
			}
			o.aclName, o.tag = "TABLE "+relname, "TABLE "+relname
		case "p":
			o.kind = "partitioned"
			if parent != 0 {
				o.kind = "partition"
			}
			o.aclName, o.tag = "TABLE "+relname, "TABLE "+relname
		case "S":
			o.kind = "sequence"
			o.aclName, o.tag = "SEQUENCE "+relname, "SEQUENCE "+relname
		case "v":
			o.kind = "view"
			o.aclName, o.tag = "TABLE "+relname, "VIEW "+relname
		case "m":
			o.kind = "matview"
			o.aclName, o.tag = "TABLE "+relname, "MATERIALIZED VIEW "+relname
		}
		objs = append(objs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = pg.Query(ctx, c, `SELECT p.oid, p.prokind::text, n.nspname, pg_get_userbyid(p.proowner),
			format('%I.%I', n.nspname, p.proname)||'('||pg_get_function_identity_arguments(p.oid)||')',
			p.proname||'('||pg_get_function_identity_arguments(p.oid)||')',
			p.proname, pg_get_function_identity_arguments(p.oid)
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE `+userNS+` AND p.prokind IN ('f','p','w') AND `+fmt.Sprintf(notExt, "p.oid", "'pg_proc'::regclass"))
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var o catObj
		var prokind, sig string
		var pname, pargs string
		if err := rows.Scan(&o.oid, &prokind, &o.schema, &o.owner, &o.key, &sig, &pname, &pargs); err != nil {
			rows.Close()
			return nil, nil, err
		}
		o.ref = ObjRef{Kind: KindFunction, Schema: o.schema, Name: pname, Args: pargs}.Key()
		o.cls = clsProc
		o.display = o.key
		o.raw = sig
		o.kind = "function"
		word := "FUNCTION"
		if prokind == "p" {
			o.kind, word = "procedure", "PROCEDURE"
		}
		o.aclName, o.tag = word+" "+sig, word+" "+sig
		objs = append(objs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = pg.Query(ctx, c, `SELECT t.oid, n.nspname, pg_get_userbyid(c.relowner), format('%I.%I', n.nspname, c.relname)||' '||t.tgname, t.tgrelid, t.tgname||' ON '||c.relname,
			c.relname, t.tgname
		FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+userNS+` AND NOT t.tgisinternal`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var o catObj
		var tag string
		var tbl, tg string
		if err := rows.Scan(&o.oid, &o.schema, &o.owner, &o.key, &o.relOid, &tag, &tbl, &tg); err != nil {
			rows.Close()
			return nil, nil, err
		}
		o.ref = ObjRef{Kind: KindTrigger, Schema: o.schema, Table: tbl, Name: tg}.Key()
		o.cls, o.kind, o.display, o.tag = clsTrigger, "trigger", "trigger "+o.key, "TRIGGER "+tag
		objs = append(objs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// Constraints that can be left out on their own: foreign keys. Others
	// (checks, keys) belong to their table.
	rows, err = pg.Query(ctx, c, `SELECT co.oid, n.nspname, pg_get_userbyid(c.relowner), format('%I.%I', n.nspname, c.relname)||' '||co.conname, co.conrelid, co.contype::text
		FROM pg_constraint co JOIN pg_class c ON c.oid = co.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+userNS)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var o catObj
		var contype string
		if err := rows.Scan(&o.oid, &o.schema, &o.owner, &o.key, &o.relOid, &contype); err != nil {
			rows.Close()
			return nil, nil, err
		}
		o.cls, o.display = clsConstraint, "constraint "+o.key
		o.kind = "constraint"
		if contype != "f" {
			o.kind = "other"
		}
		objs = append(objs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// Column defaults, indexes and rewrite rules, to follow dependencies.
	rows, err = pg.Query(ctx, c, `SELECT 2604, d.oid, format('the default of %I.%I.%I', n.nspname, c.relname, a.attname), d.adrelid
		FROM pg_attrdef d JOIN pg_class c ON c.oid = d.adrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum WHERE `+userNS+`
		UNION ALL SELECT 1259, i.indexrelid, format('index %I.%I', n.nspname, ic.relname), i.indrelid
		FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_namespace n ON n.oid = ic.relnamespace WHERE `+userNS+`
		UNION ALL SELECT 2618, r.oid, format('rule %s on %I.%I', r.rulename, n.nspname, c.relname), r.ev_class
		FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class JOIN pg_namespace n ON n.oid = c.relnamespace WHERE `+userNS)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var o catObj
		if err := rows.Scan(&o.cls, &o.oid, &o.display, &o.relOid); err != nil {
			rows.Close()
			return nil, nil, err
		}
		switch o.cls {
		case 2604:
			o.kind = "default"
		case 1259:
			o.kind = "index"
		case 2618:
			o.kind = "rule"
		}
		objs = append(objs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var deps []depRow
	// A partition's clone of its parent's trigger or foreign key depends
	// on the parent's ('P'); it goes with it.
	rows, err = pg.Query(ctx, c, `SELECT classid::oid::int8, objid::int8, refclassid::oid::int8, refobjid::int8 FROM pg_depend
		WHERE objid >= 16384 AND classid IN ('pg_class'::regclass, 'pg_proc'::regclass, 'pg_trigger'::regclass, 'pg_constraint'::regclass, 'pg_attrdef'::regclass, 'pg_rewrite'::regclass)
		AND ((deptype IN ('n','a','i') AND refclassid IN ('pg_class'::regclass, 'pg_proc'::regclass))
		  OR (deptype = 'P' AND classid IN ('pg_trigger'::regclass, 'pg_constraint'::regclass) AND refclassid = classid))`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var d depRow
		var a, b, cc, dd int64
		if err := rows.Scan(&a, &b, &cc, &dd); err != nil {
			rows.Close()
			return nil, nil, err
		}
		d.cls, d.oid, d.refCls, d.refOid = uint32(a), uint32(b), uint32(cc), uint32(dd)
		deps = append(deps, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// Implied dependencies pg_depend does not hold the way the closure
	// reads them: a partition on its parent, a trigger, index, default or
	// rule on its table (a view's rule makes the view depend on what the
	// rule reads).
	byOid := map[[2]uint32]*catObj{}
	for i := range objs {
		byOid[[2]uint32{objs[i].cls, objs[i].oid}] = &objs[i]
	}
	for i := range objs {
		o := &objs[i]
		if o.relOid == 0 {
			continue
		}
		switch o.kind {
		case "partition", "trigger", "index", "default", "constraint", "other":
			deps = append(deps, depRow{o.cls, o.oid, clsClass, o.relOid})
		}
	}
	// A view depends on what its rule reads: rule -> referenced objects
	// becomes view -> referenced objects.
	var extra []depRow
	for _, d := range deps {
		if d.cls == 2618 {
			r := byOid[[2]uint32{2618, d.oid}]
			if r == nil || r.relOid == d.refOid {
				continue
			}
			if v := byOid[[2]uint32{clsClass, r.relOid}]; v != nil && (v.kind == "view" || v.kind == "matview") {
				extra = append(extra, depRow{clsClass, r.relOid, d.refCls, d.refOid})
			}
		}
	}
	deps = append(deps, extra...)
	// A foreign key also depends on the table it references.
	rows, err = pg.Query(ctx, c, `SELECT co.oid::int8, co.confrelid::int8 FROM pg_constraint co WHERE co.contype = 'f'`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var oid, ref int64
		if err := rows.Scan(&oid, &ref); err != nil {
			rows.Close()
			return nil, nil, err
		}
		deps = append(deps, depRow{clsConstraint, uint32(oid), clsClass, uint32(ref)})
	}
	rows.Close()
	return objs, deps, rows.Err()
}

// InventoryItem is one object a selection can name.
type InventoryItem struct {
	ObjRef
	// Display names the object as Skipped and the catalog comparisons do.
	Display   string `json:"display"`
	Owner     string `json:"owner"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Rows      int64  `json:"rows,omitempty"`
}

// Inventory lists the source database's objects a selection can name:
// schemas, tables (partitions follow their parent), views, materialized
// views, functions, procedures and triggers. Extension members and
// Upwell's own schema are not listed.
func Inventory(ctx context.Context, c *pgx.Conn) ([]InventoryItem, error) {
	const userNS = `n.nspname NOT IN ('pg_catalog','information_schema','upwell') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'`
	rows, err := pg.Query(ctx, c, `
		SELECT 'schema', n.nspname, '', '', '', quote_ident(n.nspname), pg_get_userbyid(n.nspowner), 0::int8, 0::int8
		FROM pg_namespace n WHERE `+userNS+`
		  AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.objid = n.oid AND e.classid = 'pg_namespace'::regclass AND e.deptype = 'e')
		UNION ALL
		SELECT CASE c.relkind WHEN 'v' THEN 'view' WHEN 'm' THEN 'matview' ELSE 'table' END, n.nspname, c.relname, '', '', format('%I.%I', n.nspname, c.relname), pg_get_userbyid(c.relowner),
		       CASE WHEN c.relkind IN ('r','p','m','f') THEN pg_total_relation_size(c.oid) ELSE 0 END
		         + COALESCE((SELECT sum(pg_total_relation_size(i.inhrelid)) FROM pg_inherits i WHERE i.inhparent = c.oid AND c.relkind = 'p'), 0)::int8,
		       GREATEST(c.reltuples, 0)::int8
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+userNS+` AND c.relkind IN ('r','p','v','m','f') AND NOT c.relispartition
		  AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.objid = c.oid AND e.classid = 'pg_class'::regclass AND e.deptype = 'e')
		UNION ALL
		SELECT CASE p.prokind WHEN 'p' THEN 'procedure' ELSE 'function' END, n.nspname, p.proname, pg_get_function_identity_arguments(p.oid), '',
		       format('%I.%I', n.nspname, p.proname)||'('||pg_get_function_identity_arguments(p.oid)||')', pg_get_userbyid(p.proowner), 0, 0
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE `+userNS+` AND p.prokind IN ('f','p','w')
		  AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.objid = p.oid AND e.classid = 'pg_proc'::regclass AND e.deptype = 'e')
		UNION ALL
		SELECT 'trigger', n.nspname, t.tgname, '', c.relname, 'trigger '||format('%I.%I', n.nspname, c.relname)||' '||t.tgname, pg_get_userbyid(c.relowner), 0, 0
		FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+userNS+` AND NOT t.tgisinternal AND NOT c.relispartition
		ORDER BY 2, 1, 3, 4 LIMIT 50000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InventoryItem{}
	for rows.Next() {
		var it InventoryItem
		if err := rows.Scan(&it.Kind, &it.Schema, &it.Name, &it.Args, &it.Table, &it.Display, &it.Owner, &it.SizeBytes, &it.Rows); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ExtensionInventory lists a database's extensions as single entries
// (kind "extension", Schema its schema, Name its name).
func ExtensionInventory(ctx context.Context, c *pgx.Conn) ([]InventoryItem, error) {
	rows, err := pg.Query(ctx, c, `SELECT x.extname, n.nspname, x.extversion, pg_get_userbyid(x.extowner)
		FROM pg_extension x JOIN pg_namespace n ON n.oid = x.extnamespace WHERE x.extname <> 'plpgsql' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InventoryItem{}
	for rows.Next() {
		var it InventoryItem
		var ver string
		if err := rows.Scan(&it.Name, &it.Schema, &ver, &it.Owner); err != nil {
			return nil, err
		}
		it.Kind, it.Display, it.Args = "extension", it.Name, ver
		out = append(out, it)
	}
	return out, rows.Err()
}

// ExcludeTables adds tables (raw "schema.table" names) to a pgcopydb
// filters file's [exclude-table] section, creating it when needed. A file
// with [include-only-table] already leaves out every table it does not
// list, and pgcopydb refuses the two sections together, so it is returned
// unchanged.
func ExcludeTables(ini string, tables []string) string {
	if len(tables) == 0 || strings.Contains(ini, "[include-only-table]") {
		return ini
	}
	const hdr = "[exclude-table]\n"
	i := strings.Index(ini, hdr)
	if i < 0 {
		return ini + hdr + strings.Join(tables, "\n") + "\n"
	}
	return ini[:i+len(hdr)] + strings.Join(tables, "\n") + "\n" + ini[i+len(hdr):]
}

// ExtensionConfigTables lists the configuration tables of the source
// database's extensions (pg_cron's cron.job and cron.job_run_details), as
// raw "schema.table" names, leaving out names a filters file cannot hold.
func ExtensionConfigTables(ctx context.Context, c *pgx.Conn) ([]string, error) {
	rows, err := pg.QueryStrings(ctx, c, `SELECT n.nspname || '.' || r.relname FROM pg_extension x
		CROSS JOIN LATERAL unnest(x.extconfig) AS t(oid) JOIN pg_class r ON r.oid = t.oid JOIN pg_namespace n ON n.oid = r.relnamespace
		WHERE r.relkind IN ('r','p') ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range rows {
		schema, rel, _ := strings.Cut(s, ".")
		if filterSafe(schema) && !strings.Contains(schema, ".") && filterSafe(rel) {
			out = append(out, s)
		}
	}
	return out, nil
}
