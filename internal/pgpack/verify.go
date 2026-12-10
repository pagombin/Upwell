package pgpack

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pagombin/upwell/internal/check"
	"github.com/pagombin/upwell/internal/pg"
)

// VerifyInput describes one database's verification.
type VerifyInput struct {
	Source, Target     pg.Conn // pointed at the databases
	TargetMaint        pg.Conn
	Origin             string
	HeartbeatRequired  bool
	Offline            bool // writes were stopped before a one-time copy
	HeartbeatToken     string
	HBBeforeLSN        string
	OriginLSN          string // measured after the drain; empty to measure now
	ExactCountMaxBytes int64
	ChecksumBudget     time.Duration
	Database           string
	// FullLarge compares every row of the tables that do not fit in the
	// checksum budget, by key range (D91), instead of counting or sizing them.
	FullLarge     bool
	ChunkBytes    int64
	Workers       int
	Tracker       ChunkTracker
	ChunkProgress ChunkProgress
	// Scope is what the database's object selection leaves out (D122).
	Scope Scope
}

// VerifyResult is one database's verification.
type VerifyResult struct {
	Results []check.Result `json:"results"`
	GO      bool           `json:"go"`
}

func vres(id, db, level, title, msg string, ev map[string]any) check.Result {
	r := check.Result{CheckID: id, Version: 1, Scope: check.ScopeDatabase, Database: db, Level: level, Hard: level == check.Blocker, Title: title, Message: msg, Evidence: ev}
	r.Finalize()
	return r
}

type tableInfo struct {
	Name    string
	Bytes   int64
	Est     int64
	Columns string
	// FullNoKey: REPLICA IDENTITY FULL and no unique index, so identical
	// rows cannot be told apart by the engine's apply.
	FullNoKey bool
}

func listTables(ctx context.Context, c *pgx.Conn, scope Scope) (map[string]tableInfo, error) {
	// A partitioned parent has no storage of its own: its size is its
	// partitions', so the budget orders it correctly. The column signature
	// includes NOT NULL, identity and generated expressions and defaults.
	// An extension's own tables (pg_cron's run history) are the extension's
	// on each side, not migrated rows (D147).
	rows, err := pg.Query(ctx, c, `SELECT format('%I.%I', n.nspname, c.relname),
		CASE WHEN c.relkind='p' THEN (SELECT COALESCE(sum(pg_total_relation_size(pt.relid)),0)::bigint FROM pg_partition_tree(c.oid) pt) ELSE pg_total_relation_size(c.oid) END,
		GREATEST(c.reltuples,0)::bigint,
		c.relkind::text || '|' || COALESCE((SELECT string_agg(a.attname||':'||format_type(a.atttypid,a.atttypmod)||CASE WHEN a.attnotnull THEN ' not null' ELSE '' END||
			CASE WHEN a.attidentity<>'' THEN ' identity '||a.attidentity::text ELSE '' END||CASE WHEN a.attgenerated<>'' THEN ' generated '||COALESCE(pg_get_expr(d.adbin,d.adrelid),'') ELSE '' END,
			',' ORDER BY a.attnum) FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum WHERE a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped),''),
		c.relreplident = 'f' AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisunique AND i.indpred IS NULL)
		FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE c.relkind IN ('r','p') AND c.relpersistence<>'t' AND n.nspname NOT IN ('pg_catalog','information_schema','upwell') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%' AND NOT c.relispartition
		AND NOT EXISTS (SELECT 1 FROM pg_depend x WHERE x.classid = 'pg_class'::regclass AND x.objid = c.oid AND x.deptype = 'e')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]tableInfo{}
	for rows.Next() {
		var t tableInfo
		if err := rows.Scan(&t.Name, &t.Bytes, &t.Est, &t.Columns, &t.FullNoKey); err != nil {
			return nil, err
		}
		if scope.Keeps(t.Name) {
			out[t.Name] = t
		}
	}
	return out, rows.Err()
}

// schemaObjects lists what pg_dump recreates besides table columns: indexes,
// constraints (validated or not), triggers, views, materialized views and
// functions, as comparable strings keyed by kind. NOT NULL constraints are in
// the column signature (PostgreSQL 18 also lists them in pg_constraint).
func schemaObjects(ctx context.Context, c *pgx.Conn, scope Scope) (map[string]map[string]bool, error) {
	const userNS = `n.nspname NOT IN ('pg_catalog','information_schema','upwell') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'`
	queries := map[string]string{
		"index": `SELECT pg_get_indexdef(i.indexrelid) FROM pg_index i JOIN pg_class c ON c.oid=i.indrelid JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE ` + userNS + ` AND c.relpersistence<>'t' AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid=i.indexrelid AND d.deptype='e')`,
		"constraint": `SELECT format('%I.%I', n.nspname, c.relname)||' '||co.conname||' '||pg_get_constraintdef(co.oid)||CASE WHEN co.convalidated THEN '' ELSE ' NOT VALID' END
			FROM pg_constraint co JOIN pg_class c ON c.oid=co.conrelid JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE ` + userNS + ` AND c.relpersistence<>'t' AND co.contype IN ('p','u','f','c','x') AND co.conislocal`,
		"trigger": `SELECT format('%I.%I', n.nspname, c.relname)||' '||t.tgname||' '||t.tgenabled::text FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE ` + userNS + ` AND NOT t.tgisinternal`,
		"view": `SELECT c.relkind::text||' '||format('%I.%I', n.nspname, c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE ` + userNS + ` AND c.relkind IN ('v','m') AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid=c.oid AND d.deptype='e')`,
		"partition": `SELECT format('%I.%I', n.nspname, c.relname)||' '||pg_get_expr(c.relpartbound, c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE ` + userNS + ` AND c.relispartition AND c.relkind IN ('r','p')`,
		"enum": `SELECT format('%I.%I', n.nspname, t.typname)||' '||string_agg(e.enumlabel, ',' ORDER BY e.enumsortorder)
			FROM pg_enum e JOIN pg_type t ON t.oid=e.enumtypid JOIN pg_namespace n ON n.oid=t.typnamespace WHERE ` + userNS + ` GROUP BY n.nspname, t.typname`,
		"function": `SELECT format('%I.%I', n.nspname, p.proname)||'('||pg_get_function_identity_arguments(p.oid)||')' FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
			WHERE ` + userNS + ` AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid=p.oid AND d.deptype='e')`,
		// D112: a replica identity other than the default (USING INDEX was
		// lost on the way, because pgcopydb builds indexes itself).
		"replica_identity": replicaIdentitySQL,
	}
	out := map[string]map[string]bool{}
	for kind, q := range queries {
		vals, err := pg.QueryStrings(ctx, c, q)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", kind, err)
		}
		m := map[string]bool{}
		for _, v := range vals {
			if scopeKeeps(scope, kind, v) {
				m[v] = true
			}
		}
		out[kind] = m
	}
	return out, nil
}

// scopeKeeps reports whether a schemaObjects value of kind is inside the
// object selection's scope (D122).
func scopeKeeps(s Scope, kind, v string) bool {
	switch kind {
	case "index":
		return s.KeepsIndex(v)
	case "view":
		return len(v) < 2 || s.Keeps(v[2:])
	case "enum":
		return Scope{QSchemas: s.QSchemas}.Keeps(v)
	}
	return s.Keeps(v)
}

// replicaIdentitySQL lists the tables whose replica identity is not the
// default: "schema.table f", "schema.table n" or "schema.table i index".
const replicaIdentitySQL = `SELECT format('%I.%I', n.nspname, c.relname)||' '||c.relreplident::text||
		COALESCE(' '||(SELECT format('%I', ic.relname) FROM pg_index i JOIN pg_class ic ON ic.oid=i.indexrelid WHERE i.indrelid=c.oid AND i.indisreplident), '')
	FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
	WHERE n.nspname NOT IN ('pg_catalog','information_schema','upwell') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'
		AND c.relkind IN ('r','p') AND c.relreplident <> 'd'`

// CopyReplicaIdentities gives each target table the source's replica
// identity where it is not the default (D112). pgcopydb builds the indexes
// itself and leaves out pg_dump's "REPLICA IDENTITY USING INDEX", so those
// tables kept the default on the target. It returns what it changed.
func CopyReplicaIdentities(ctx context.Context, src, dst *pgx.Conn, scope Scope) ([]string, error) {
	const q = `SELECT format('%I.%I', n.nspname, c.relname), c.relreplident::text,
			COALESCE((SELECT format('%I', ic.relname) FROM pg_index i JOIN pg_class ic ON ic.oid=i.indexrelid WHERE i.indrelid=c.oid AND i.indisreplident), '')
		FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname NOT IN ('pg_catalog','information_schema','upwell') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'
			AND c.relkind IN ('r','p') AND c.relreplident <> 'd'`
	type ident struct{ table, kind, index string }
	read := func(c *pgx.Conn) ([]ident, error) {
		rows, err := pg.Query(ctx, c, q)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []ident
		for rows.Next() {
			var x ident
			if err := rows.Scan(&x.table, &x.kind, &x.index); err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, rows.Err()
	}
	want, err := read(src)
	if err != nil {
		return nil, fmt.Errorf("listing the source's replica identities: %w", err)
	}
	have, err := read(dst)
	if err != nil {
		return nil, fmt.Errorf("listing the target's replica identities: %w", err)
	}
	got := map[ident]bool{}
	for _, h := range have {
		got[h] = true
	}
	var done []string
	for _, w := range want {
		if got[w] || !scope.Keeps(w.table) {
			continue
		}
		var clause string
		switch {
		case w.kind == "f":
			clause = "FULL"
		case w.kind == "n":
			clause = "NOTHING"
		case w.kind == "i" && w.index != "":
			clause = "USING INDEX " + w.index
		default:
			continue
		}
		// The names come from format('%I'), quoted as needed.
		if _, err := dst.Exec(ctx, "ALTER TABLE "+w.table+" REPLICA IDENTITY "+clause); err != nil {
			return done, fmt.Errorf("setting the replica identity of %s on the target: %w", w.table, err)
		}
		done = append(done, w.table+" "+clause)
	}
	return done, nil
}

// prepareVerifySession fixes everything that changes a row's text form or
// could cut or filter Upwell's own queries: the role's timeouts (pgcopydb
// clears them in its sessions, Upwell must too), row-level security (with
// row_security off a query errors instead of silently returning fewer rows),
// and the output settings, so the same row hashes the same on both servers.
func prepareVerifySession(ctx context.Context, c *pgx.Conn) error {
	stmts := []string{"SET statement_timeout = 0", "SET lock_timeout = 0", "SET idle_in_transaction_session_timeout = 0", "SET row_security = off",
		"SET TimeZone = 'UTC'", "SET DateStyle = 'ISO, YMD'", "SET IntervalStyle = 'postgres'", "SET extra_float_digits = 3", "SET bytea_output = 'hex'", "SET lc_monetary = 'C'"}
	v, err := pg.ServerVersionNum(ctx, c)
	if err != nil {
		return fmt.Errorf("server version: %w", err)
	}
	if v >= 140000 {
		stmts = append(stmts, "SET idle_session_timeout = 0")
	}
	for _, q := range stmts {
		if _, err := pg.Exec(ctx, c, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return nil
}

// rowsHash returns count and the order-independent sum of 60-bit row hashes (D4).
func rowsHash(ctx context.Context, c *pgx.Conn, table string) (int64, string, error) {
	var n int64
	var sum *string
	err := pg.QueryRow(ctx, c, fmt.Sprintf(`SELECT count(*), COALESCE(sum(('x'||substr(md5(ROW(t.*)::text),1,15))::bit(60)::bigint),0)::text FROM %s t`, table)).Scan(&n, &sum)
	if err != nil {
		return 0, "", err
	}
	return n, *sum, nil
}

func exactCount(ctx context.Context, c *pgx.Conn, table string) (int64, error) {
	var n int64
	err := pg.QueryRow(ctx, c, fmt.Sprintf(`SELECT count(*) FROM %s`, table)).Scan(&n)
	return n, err
}

// Verify compares source and target. It never relies on the engine's own
// success or positions (PC5, PC13).
func Verify(ctx context.Context, in VerifyInput) (VerifyResult, error) {
	db := in.Database
	var out []check.Result
	add := func(r check.Result) { out = append(out, r) }

	// 1. Final heartbeat present on the target.
	if in.HeartbeatRequired {
		if in.HeartbeatToken == "" {
			add(vres("final_heartbeat", db, check.Blocker, "Final heartbeat on the target", "No final heartbeat was written for this database, so nothing proves the last writes arrived.", map[string]any{}))
		} else {
			found, err := HeartbeatOnTarget(ctx, in.Target, in.HeartbeatToken)
			ev := map[string]any{"token": in.HeartbeatToken, "found": found}
			switch {
			case err != nil:
				add(vres("final_heartbeat", db, check.Blocker, "Final heartbeat on the target", "Could not read the heartbeat table on the target: "+err.Error(), ev))
			case !found:
				add(vres("final_heartbeat", db, check.Blocker, "Final heartbeat on the target", "The final heartbeat written after writes stopped never reached the target. Changes made before it may be missing too.", ev))
			default:
				add(vres("final_heartbeat", db, check.OK, "Final heartbeat on the target", "The final heartbeat, the last write before the end position, is on the target.", ev))
			}
		}
	} else {
		if in.Offline {
			add(vres("final_heartbeat", db, check.Info, "Final heartbeat on the target", "Offline migration: writes were stopped before the copy, so no heartbeat is needed; the writes_stopped check proves the source did not change.", map[string]any{"required": false, "offline": true}))
		} else {
			add(vres("final_heartbeat", db, check.Warning, "Final heartbeat on the target", "Heartbeat is off for this migration (accepted risk): no proof the last writes arrived beyond the data comparison.", map[string]any{"required": false}))
		}
	}

	// 2. Origin reached the final heartbeat's position (D3).
	if in.HBBeforeLSN != "" {
		origin := in.OriginLSN
		if origin == "" {
			o, err := OriginProgress(ctx, in.TargetMaint, in.Origin)
			if err != nil {
				o = ""
				in.Origin += " (" + err.Error() + ")"
			}
			origin = o
		}
		ev := map[string]any{"origin": origin, "required_at_least": in.HBBeforeLSN, "origin_name": in.Origin}
		switch {
		case origin == "":
			add(vres("origin_progress", db, check.Blocker, "Target origin reached the final heartbeat", "The target has no progress recorded for origin "+in.Origin+".", ev))
		case !pg.LSNGreaterOrEqual(origin, in.HBBeforeLSN):
			add(vres("origin_progress", db, check.Blocker, "Target origin reached the final heartbeat", fmt.Sprintf("The target applied changes only up to %s, short of %s where the final heartbeat was written.", origin, in.HBBeforeLSN), ev))
		default:
			add(vres("origin_progress", db, check.OK, "Target origin reached the final heartbeat", fmt.Sprintf("The target applied changes through %s, past the final heartbeat at %s.", origin, in.HBBeforeLSN), ev))
		}
	}

	src, err := pg.Connect(ctx, in.Source, 0)
	if err != nil {
		add(vres("schema", db, check.Blocker, "Schema matches", "Cannot connect to the source: "+err.Error(), map[string]any{}))
		return finish(out), nil
	}
	defer src.Close(ctx)
	dst, err := pg.Connect(ctx, in.Target, 0)
	if err != nil {
		add(vres("schema", db, check.Blocker, "Schema matches", "Cannot connect to the target: "+err.Error(), map[string]any{}))
		return finish(out), nil
	}
	defer dst.Close(ctx)
	for side, c := range map[string]*pgx.Conn{"source": src, "target": dst} {
		if err := prepareVerifySession(ctx, c); err != nil {
			add(vres("schema", db, check.Blocker, "Schema matches", "Cannot prepare the "+side+" session for verification: "+err.Error(), map[string]any{}))
			return finish(out), nil
		}
	}

	// 3. Schema: tables and columns.
	st, err1 := listTables(ctx, src, in.Scope)
	dt, err2 := listTables(ctx, dst, in.Scope)
	if err1 != nil || err2 != nil {
		add(vres("schema", db, check.Blocker, "Schema matches", fmt.Sprintf("Could not list tables: %v %v", err1, err2), map[string]any{}))
		return finish(out), nil
	}
	var missing, colDiff, extra []string
	for name, s := range st {
		d, ok := dt[name]
		if !ok {
			missing = append(missing, name)
		} else if d.Columns != s.Columns {
			colDiff = append(colDiff, name)
		}
	}
	for name := range dt {
		if _, ok := st[name]; !ok {
			extra = append(extra, name)
		}
	}
	sort.Strings(missing)
	sort.Strings(colDiff)
	sort.Strings(extra)
	ev := map[string]any{"missing_on_target": missing, "column_differences": colDiff, "tables": len(st)}
	if len(missing) > 0 || len(colDiff) > 0 {
		msg := []string{}
		if len(missing) > 0 {
			msg = append(msg, fmt.Sprintf("%d table(s) missing on the target (%s)", len(missing), strings.Join(limitList(missing, 5), ", ")))
		}
		if len(colDiff) > 0 {
			msg = append(msg, fmt.Sprintf("%d table(s) with different columns (%s)", len(colDiff), strings.Join(limitList(colDiff, 5), ", ")))
		}
		add(vres("schema", db, check.Blocker, "Schema matches", strings.Join(msg, "; ")+".", ev))
	} else {
		add(vres("schema", db, check.OK, "Schema matches", fmt.Sprintf("All %d tables exist on the target with the same columns.", len(st)), ev))
	}
	// Indexes, constraints, triggers, views and functions.
	so, e1 := schemaObjects(ctx, src, in.Scope)
	do, e2 := schemaObjects(ctx, dst, in.Scope)
	if e1 != nil || e2 != nil {
		add(vres("schema_objects", db, check.Blocker, "Indexes, constraints and other objects match", fmt.Sprintf("Could not list schema objects: %v %v", e1, e2), map[string]any{}))
	} else {
		var objMissing []string
		counts := map[string]int{}
		for _, kind := range []string{"index", "constraint", "trigger", "view", "function", "partition", "enum", "replica_identity"} {
			counts[kind] = len(so[kind])
			for v := range so[kind] {
				if !do[kind][v] {
					objMissing = append(objMissing, kind+" "+v)
				}
			}
		}
		sort.Strings(objMissing)
		oev := map[string]any{"missing_or_different_on_target": limitList(objMissing, 100), "counts": counts}
		if len(objMissing) > 0 {
			add(vres("schema_objects", db, check.Blocker, "Indexes, constraints and other objects match", fmt.Sprintf("%d object(s) are missing or different on the target: %s.", len(objMissing), strings.Join(limitList(objMissing, 3), "; ")), oev))
		} else {
			add(vres("schema_objects", db, check.OK, "Indexes, constraints and other objects match", fmt.Sprintf("%d indexes, %d constraints, %d triggers, %d views and %d functions match.", counts["index"], counts["constraint"], counts["trigger"], counts["view"], counts["function"]), oev))
		}
	}
	if len(extra) > 0 {
		add(vres("target_only_objects", db, check.Warning, "Objects only on the target", fmt.Sprintf("%d table(s) exist only on the target (for example %s); they were left untouched.", len(extra), extra[0]), map[string]any{"tables": limitList(extra, 50)}))
	}

	// 4. Counts and checksums, smallest tables first.
	tables := make([]tableInfo, 0, len(st))
	for name, t := range st {
		if _, ok := dt[name]; ok {
			tables = append(tables, t)
		}
	}
	sort.Slice(tables, func(i, j int) bool { return tables[i].Bytes < tables[j].Bytes })
	deadline := time.Now().Add(in.ChecksumBudget)
	var countFail, sumFail, notSummed, estOnly []string
	exactN, summedN, countDiffSummed := 0, 0, 0
	var fullList []LargeTable
	type pair struct {
		n   int64
		sum string
		err error
	}
	for _, t := range tables {
		if ctx.Err() != nil {
			return finish(out), ctx.Err()
		}
		withinBudget := in.ChecksumBudget > 0 && time.Now().Before(deadline)
		if withinBudget {
			var a, b pair
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); a.n, a.sum, a.err = rowsHash(ctx, src, t.Name) }()
			go func() { defer wg.Done(); b.n, b.sum, b.err = rowsHash(ctx, dst, t.Name) }()
			wg.Wait()
			if a.err != nil || b.err != nil {
				countFail = append(countFail, fmt.Sprintf("%s (error: %v %v)", t.Name, a.err, b.err))
				continue
			}
			exactN++
			if a.n != b.n {
				// Contents not compared: the counts already differ.
				countFail = append(countFail, fmt.Sprintf("%s (source %d, target %d)%s", t.Name, a.n, b.n, fullNoKeyWhy(t)))
				countDiffSummed++
			} else {
				summedN++
				if a.sum != b.sum {
					sumFail = append(sumFail, t.Name)
				}
			}
			continue
		}
		if in.FullLarge {
			fullList = append(fullList, LargeTable{Name: t.Name, Bytes: t.Bytes, Est: t.Est})
			continue
		}
		notSummed = append(notSummed, t.Name)
		if t.Bytes <= in.ExactCountMaxBytes {
			var a, b pair
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); a.n, a.err = exactCount(ctx, src, t.Name) }()
			go func() { defer wg.Done(); b.n, b.err = exactCount(ctx, dst, t.Name) }()
			wg.Wait()
			exactN++
			if a.err != nil || b.err != nil {
				countFail = append(countFail, fmt.Sprintf("%s (could not count: source %v, target %v)", t.Name, a.err, b.err))
			} else if a.n != b.n {
				countFail = append(countFail, fmt.Sprintf("%s (source %d, target %d)%s", t.Name, a.n, b.n, fullNoKeyWhy(t)))
			}
		} else {
			estOnly = append(estOnly, t.Name)
			// Not counted: at least catch a table that is empty or far
			// smaller on the target (its storage, since planner estimates
			// are not refreshed until ANALYZE).
			if dtb := dt[t.Name].Bytes; t.Bytes > 0 && dtb*10 < t.Bytes {
				countFail = append(countFail, fmt.Sprintf("%s (too large to count; %s on the source but only %s on the target)", t.Name, humanBytes(float64(t.Bytes)), humanBytes(float64(dtb))))
			}
		}
	}
	// D91: the tables beyond the budget, every row, by key range.
	var fullFail, fullErr, fullOK []string
	if len(fullList) > 0 {
		for _, r := range FullCompare(ctx, in.Source, in.Target, fullList, in.ChunkBytes, in.Workers, in.Tracker, in.ChunkProgress) {
			switch {
			case r.Err != nil:
				fullErr = append(fullErr, fmt.Sprintf("%s (%v)", r.Table, r.Err))
			case len(r.Mismatches) > 0:
				fullFail = append(fullFail, r.Mismatches...)
			default:
				fullOK = append(fullOK, r.Table)
				exactN++
				summedN++
			}
		}
		fev := map[string]any{"tables": len(fullList), "compared": limitList(fullOK, 100), "mismatches": limitList(fullFail, 100), "errors": limitList(fullErr, 50)}
		switch {
		case len(fullFail) > 0:
			add(vres("full_compare", db, check.Blocker, "Large tables compared row by row", fmt.Sprintf("%d range(s) differ: %s.", len(fullFail), strings.Join(limitList(fullFail, 5), "; ")), fev))
		case len(fullErr) > 0:
			add(vres("full_compare", db, check.Blocker, "Large tables compared row by row", fmt.Sprintf("%d table(s) could not be compared: %s.", len(fullErr), strings.Join(limitList(fullErr, 5), "; ")), fev))
		default:
			add(vres("full_compare", db, check.OK, "Large tables compared row by row", fmt.Sprintf("Every row of %d table(s) too large for the checksum window matches, compared by key range.", len(fullOK)), fev))
		}
	}
	ev = map[string]any{"exact": exactN, "mismatches": countFail, "estimated_only": estOnly}
	if len(countFail) > 0 {
		add(vres("row_counts", db, check.Blocker, "Row counts match", fmt.Sprintf("%d table(s) have different row counts: %s.", len(countFail), strings.Join(limitList(countFail, 5), "; ")), ev))
	} else {
		add(vres("row_counts", db, check.OK, "Row counts match", fmt.Sprintf("Exact counts match for %d table(s).", exactN), ev))
	}
	if len(estOnly) > 0 {
		add(vres("row_estimates", db, check.Warning, "Large tables not counted", fmt.Sprintf("%d table(s) above the exact-count limit and outside the checksum window were not counted; only their size on disk was compared, which catches an empty or truncated table but not missing rows. Raise exact_count_max_mb or verify_checksum_budget_seconds to compare them fully.", len(estOnly)), map[string]any{"tables": limitList(estOnly, 50)}))
	}
	// summedN counts only tables whose contents were compared: one whose
	// counts differ is reported under row counts, never as a match.
	ev = map[string]any{"checksummed": summedN, "mismatches": sumFail, "not_checksummed": limitList(notSummed, 100), "counts_differ": countDiffSummed}
	also := ""
	if countDiffSummed > 0 {
		also = fmt.Sprintf(" %d table(s) with different row counts were not compared (see row counts).", countDiffSummed)
	}
	switch {
	case len(sumFail) > 0:
		add(vres("checksums", db, check.Blocker, "Row checksums match", fmt.Sprintf("%d table(s) have the same row count but different contents: %s.%s", len(sumFail), strings.Join(limitList(sumFail, 5), ", "), also), ev))
	case len(notSummed) > 0:
		add(vres("checksums", db, check.Warning, "Row checksums match", fmt.Sprintf("Checksums match for %d table(s); %d table(s) did not fit in the verification window and were not checksummed.%s", summedN, len(notSummed), also), ev))
	case countDiffSummed > 0:
		add(vres("checksums", db, check.Blocker, "Row checksums match", fmt.Sprintf("Checksums match for %d table(s).%s", summedN, also), ev))
	default:
		add(vres("checksums", db, check.OK, "Row checksums match", fmt.Sprintf("Checksums match for all %d table(s).", summedN), ev))
	}
	// D91: how much was compared. A GO with tables whose rows were not all
	// compared is shown apart from a fully verified GO.
	cev := map[string]any{"tables": len(tables), "fully_compared": summedN, "not_fully_compared": limitList(notSummed, 500), "counted_only": len(notSummed) - len(estOnly), "size_only": limitList(estOnly, 500)}
	if len(notSummed) > 0 {
		add(vres("coverage", db, check.Warning, "Every row compared", fmt.Sprintf("%d of %d table(s) were not compared row by row (%d counted only, %d checked for size only): %s. Run verification with every table compared fully before relying on them.", len(notSummed), len(tables), len(notSummed)-len(estOnly), len(estOnly), strings.Join(limitList(notSummed, 5), ", ")), cev))
	} else {
		add(vres("coverage", db, check.OK, "Every row compared", fmt.Sprintf("Every row of all %d table(s) was compared.", len(tables)), cev))
	}

	// Large objects: logical decoding does not carry them, so changes made
	// while streaming never reach the target.
	srcLO, srcErr := largeObjects(ctx, src)
	dstLO, dstErr := largeObjects(ctx, dst)
	lev := map[string]any{"source": srcLO, "target": dstLO}
	switch {
	case srcErr != nil || dstErr != nil:
		add(vres("large_objects", db, check.Blocker, "Large objects match", fmt.Sprintf("Could not read the large objects to compare them: %v %v", srcErr, dstErr), lev))
	case srcLO.Count == 0 && dstLO.Count == 0:
		add(vres("large_objects", db, check.OK, "Large objects match", "No large objects.", lev))
	case srcLO != dstLO:
		add(vres("large_objects", db, check.Blocker, "Large objects match", fmt.Sprintf("Large objects differ (source %d, target %d, or different contents). Changes to large objects are not streamed, so those made after the base copy are missing on the target.", srcLO.Count, dstLO.Count), lev))
	default:
		add(vres("large_objects", db, check.OK, "Large objects match", fmt.Sprintf("All %d large objects match.", srcLO.Count), lev))
	}

	// Materialized views: their contents are not streamed. A view refreshed on
	// the source while streaming is stale on the target; refreshing it there
	// (from data already verified above) brings it level.
	mvs, err := pg.QueryStrings(ctx, src, `SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE c.relkind='m' AND c.relispopulated AND n.nspname NOT IN ('pg_catalog','information_schema','upwell') ORDER BY 1`)
	if err == nil && !in.Scope.Empty() {
		kept := mvs[:0]
		for _, mv := range mvs {
			if in.Scope.Keeps(mv) {
				kept = append(kept, mv)
			}
		}
		mvs = kept
	}
	if err != nil {
		add(vres("materialized_views", db, check.Blocker, "Materialized views match", "Could not list materialized views: "+err.Error(), map[string]any{}))
	} else if len(mvs) > 0 {
		var refreshed, differ, unread []string
		for _, mv := range mvs {
			if ctx.Err() != nil {
				return finish(out), ctx.Err()
			}
			an, as, e1 := rowsHash(ctx, src, mv)
			if e1 != nil {
				// A view that could not be read was not compared: never
				// "differs" (a warning), always a blocker.
				unread = append(unread, fmt.Sprintf("%s (source: %v)", mv, e1))
				continue
			}
			bn, bs, e2 := rowsHash(ctx, dst, mv)
			if e2 == nil && an == bn && as == bs {
				continue
			}
			if _, err := pg.Exec(ctx, dst, "REFRESH MATERIALIZED VIEW "+mv); err == nil {
				bn, bs, e2 = rowsHash(ctx, dst, mv)
				if e2 == nil && an == bn && as == bs {
					refreshed = append(refreshed, mv)
					continue
				}
			}
			if e2 != nil {
				unread = append(unread, fmt.Sprintf("%s (target: %v)", mv, e2))
				continue
			}
			differ = append(differ, mv)
		}
		mev := map[string]any{"views": len(mvs), "refreshed_on_target": refreshed, "different": differ, "unreadable": unread}
		switch {
		case len(unread) > 0:
			add(vres("materialized_views", db, check.Blocker, "Materialized views match", fmt.Sprintf("%d materialized view(s) could not be compared: %s.", len(unread), strings.Join(limitList(unread, 5), "; ")), mev))
		case len(differ) > 0:
			add(vres("materialized_views", db, check.Warning, "Materialized views match", fmt.Sprintf("%d materialized view(s) differ even after refreshing them on the target (%s): the source's copy is older than its data. Applications reading them will see fresher results on the target.", len(differ), strings.Join(limitList(differ, 5), ", ")), mev))
		case len(refreshed) > 0:
			add(vres("materialized_views", db, check.OK, "Materialized views match", fmt.Sprintf("All %d materialized views match; %d were refreshed on the target because the source refreshed them while streaming.", len(mvs), len(refreshed)), mev))
		default:
			add(vres("materialized_views", db, check.OK, "Materialized views match", fmt.Sprintf("All %d materialized views match.", len(mvs)), mev))
		}
	}

	// 5. Sequences.
	seqDiff, nseq, err := compareSequences(ctx, src, dst, in.Scope)
	ev = map[string]any{"sequences": nseq, "behind": seqDiff}
	switch {
	case err != nil:
		add(vres("sequences", db, check.Blocker, "Sequences synced", "Could not compare sequences: "+err.Error(), ev))
	case len(seqDiff) > 0:
		add(vres("sequences", db, check.Blocker, "Sequences synced", fmt.Sprintf("%d sequence(s) on the target are behind the source: %s.", len(seqDiff), strings.Join(limitList(seqDiff, 5), "; ")), ev))
	default:
		add(vres("sequences", db, check.OK, "Sequences synced", fmt.Sprintf("All %d sequence(s) are at or past the source's values.", nseq), ev))
	}
	return finish(out), nil
}

func finish(rs []check.Result) VerifyResult {
	g := true
	for _, r := range rs {
		if r.Level == check.Blocker {
			g = false
		}
	}
	return VerifyResult{Results: rs, GO: g}
}

type seqVal struct {
	v    int64
	desc bool
}

func sequenceValues(ctx context.Context, c *pgx.Conn, scope Scope) (map[string]seqVal, error) {
	// pg_sequences shows last_value NULL both for a sequence never called
	// and for one the user may not read (F4): the second is not "unused".
	// An extension's own sequences (pg_cron's cron.jobid_seq) belong to the
	// extension on each side and are neither synced nor compared (D147).
	rows, err := pg.Query(ctx, c, `SELECT format('%I.%I', schemaname, sequencename), last_value, start_value, increment_by < 0,
		has_sequence_privilege(format('%I.%I', schemaname, sequencename), 'SELECT,USAGE') FROM pg_sequences WHERE schemaname <> 'upwell'
		AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = format('%I.%I', schemaname, sequencename)::regclass AND d.deptype = 'e')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]seqVal{}
	var unreadable []string
	for rows.Next() {
		var n string
		var last *int64
		var start int64
		var desc, readable bool
		if err := rows.Scan(&n, &last, &start, &desc, &readable); err != nil {
			return nil, err
		}
		if !scope.Keeps(n) {
			continue
		}
		if !readable {
			unreadable = append(unreadable, n)
			continue
		}
		// Never called: the next value is the start, one step "before" it.
		var v int64
		switch {
		case last != nil:
			v = *last
		case desc:
			v = start + 1
		default:
			v = start - 1
		}
		out[n] = seqVal{v, desc}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(unreadable) > 0 {
		sort.Strings(unreadable)
		return nil, fmt.Errorf("the user may not read %d sequence(s), so their values are unknown: %s; grant it SELECT on them", len(unreadable), strings.Join(limitList(unreadable, 5), ", "))
	}
	return out, nil
}

// behind reports whether target t would hand out a value the source already
// used: for an ascending sequence t < s, for a descending one t > s.
func behind(s, t seqVal) bool {
	if s.desc {
		return t.v > s.v
	}
	return t.v < s.v
}

func compareSequences(ctx context.Context, src, dst *pgx.Conn, scope Scope) ([]string, int, error) {
	s, err := sequenceValues(ctx, src, scope)
	if err != nil {
		return nil, 0, err
	}
	d, err := sequenceValues(ctx, dst, scope)
	if err != nil {
		return nil, 0, err
	}
	var diff []string
	for n, v := range s {
		if dv, ok := d[n]; !ok {
			diff = append(diff, fmt.Sprintf("%s (source %d, missing on the target)", n, v.v))
		} else if behind(v, dv) {
			diff = append(diff, fmt.Sprintf("%s (source %d, target %d)", n, v.v, dv.v))
		}
	}
	sort.Strings(diff)
	return diff, len(s), nil
}

// SyncSequences raises every target sequence to the source's value when it is
// behind (a safety net: the engine syncs them at the end position too).
func SyncSequences(ctx context.Context, srcC, dstC pg.Conn, scope Scope) (int, error) {
	src, err := pg.Connect(ctx, srcC, time.Minute)
	if err != nil {
		return 0, err
	}
	defer src.Close(ctx)
	dst, err := pg.Connect(ctx, dstC, time.Minute)
	if err != nil {
		return 0, err
	}
	defer dst.Close(ctx)
	sv, err := sequenceValues(ctx, src, scope)
	if err != nil {
		return 0, err
	}
	dv, err := sequenceValues(ctx, dst, scope)
	if err != nil {
		return 0, err
	}
	n := 0
	for name, v := range sv {
		cur, ok := dv[name]
		if !ok || !behind(v, cur) {
			continue
		}
		if _, err := pg.Exec(ctx, dst, `SELECT setval($1::regclass, $2)`, name, v.v); err != nil {
			return n, fmt.Errorf("sequence %s: %w", name, err)
		}
		n++
	}
	return n, nil
}

// Activity is one sample of a source database's writes.
type Activity struct {
	// Changes is the row-change counter (inserts, updates and deletes in
	// user tables). PostgreSQL adds a transaction's changes when it ends.
	Changes int64
	// Fingerprint changes when a table is truncated or rewritten, a sequence
	// moves, or a large object is created or removed (D83).
	Fingerprint string
	// OpenWriters are client sessions inside a transaction that has written
	// (it holds a transaction ID): invisible to Changes until they commit.
	OpenWriters []string
	// Sessions are the other client sessions connected to the database.
	Sessions []string
}

// WriteActivity samples a source database's writes. It fails closed: any
// failed query is an error, never "no writes" (D44). Upwell's own and the
// engine's sessions are excluded, and so is Upwell's heartbeat schema.
func WriteActivity(ctx context.Context, c pg.Conn) (Activity, error) {
	var a Activity
	conn, err := pg.Connect(ctx, c, 15*time.Second)
	if err != nil {
		return a, err
	}
	defer conn.Close(ctx)
	if err := pg.QueryRow(ctx, conn, `SELECT COALESCE(sum(n_tup_ins+n_tup_upd+n_tup_del),0)::bigint FROM pg_stat_user_tables WHERE schemaname <> 'upwell'`).Scan(&a.Changes); err != nil {
		return a, fmt.Errorf("reading row-change statistics: %w", err)
	}
	const others = ClientSessionsWhere
	if a.OpenWriters, err = pg.QueryStrings(ctx, conn, `SELECT usename||'@'||COALESCE(client_addr::text,'local')||' pid '||pid||' ('||COALESCE(application_name,'')||', '||state||', open '||
		COALESCE(extract(epoch FROM now()-xact_start)::int,0)||' s)' FROM pg_stat_activity WHERE `+others+` AND backend_xid IS NOT NULL ORDER BY 1 LIMIT 50`); err != nil {
		return a, fmt.Errorf("listing open write transactions: %w", err)
	}
	// A prepared transaction holds writes that any session can commit later
	// and has no session, so pg_stat_activity does not show it (D83).
	prepared, err := pg.QueryStrings(ctx, conn, `SELECT 'prepared transaction '||quote_literal(gid)||' by '||owner||' since '||to_char(prepared, 'YYYY-MM-DD HH24:MI:SS TZ')
		FROM pg_prepared_xacts WHERE database = current_database() ORDER BY prepared LIMIT 50`)
	if err != nil {
		return a, fmt.Errorf("listing prepared transactions: %w", err)
	}
	a.OpenWriters = append(a.OpenWriters, prepared...)
	// What the row counter does not see: TRUNCATE and table rewrites (a new
	// storage file), sequences moved by setval or nextval, large objects
	// created or removed (D83).
	if err := pg.QueryRow(ctx, conn, `SELECT md5(
			COALESCE((SELECT string_agg(c.oid::text||':'||c.relfilenode::text, ',' ORDER BY c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE c.relkind IN ('r','m') AND n.nspname NOT IN ('pg_catalog','information_schema','upwell') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'), '')
			||'|'||COALESCE((SELECT string_agg(quote_ident(schemaname)||'.'||quote_ident(sequencename)||'='||COALESCE(last_value::text, 'unread'), ',' ORDER BY schemaname, sequencename)
				FROM pg_sequences WHERE schemaname <> 'upwell'), '')
			||'|'||(SELECT count(*)::text||':'||COALESCE(max(oid)::text, '') FROM pg_largeobject_metadata))`).Scan(&a.Fingerprint); err != nil {
		return a, fmt.Errorf("reading tables, sequences and large objects: %w", err)
	}
	if a.Sessions, err = pg.QueryStrings(ctx, conn, `SELECT usename||'@'||COALESCE(client_addr::text,'local')||' ('||COALESCE(application_name,'')||', '||state||')' FROM pg_stat_activity
		WHERE `+others+` ORDER BY 1 LIMIT 50`); err != nil {
		return a, fmt.Errorf("listing client sessions: %w", err)
	}
	return a, nil
}

// SchemaDrift lists the differences that logical decoding cannot carry and
// that would break or invalidate a migration if found only at the cutover:
// tables and their columns (a new partition, an added column) and enum
// labels (a value added on the source makes the engine's apply fail). It
// reads only the catalogs, so it is cheap enough to run while streaming.
func SchemaDrift(ctx context.Context, src, dst *pgx.Conn, scope Scope) ([]string, error) {
	st, err := listTables(ctx, src, scope)
	if err != nil {
		return nil, err
	}
	dt, err := listTables(ctx, dst, scope)
	if err != nil {
		return nil, err
	}
	var out []string
	for name, s := range st {
		d, ok := dt[name]
		switch {
		case !ok:
			out = append(out, "table "+name+" exists only on the source")
		case d.Columns != s.Columns:
			out = append(out, "table "+name+" has different columns")
		}
	}
	// Partitions (listTables lists only top-level tables): next month's
	// partition created on the source is the usual case.
	const parts = `SELECT format('%I.%I', n.nspname, c.relname)||' '||pg_get_expr(c.relpartbound, c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE c.relispartition AND c.relkind IN ('r','p') AND n.nspname NOT IN ('pg_catalog','information_schema','upwell')`
	sp, err := pg.QueryStrings(ctx, src, parts)
	if err != nil {
		return nil, err
	}
	dp, err := pg.QueryStrings(ctx, dst, parts)
	if err != nil {
		return nil, err
	}
	havePart := map[string]bool{}
	for _, x := range dp {
		havePart[x] = true
	}
	for _, x := range sp {
		if !havePart[x] && scope.Keeps(x) {
			name, _, _ := strings.Cut(x, " ")
			out = append(out, "partition "+name+" exists only on the source")
		}
	}
	const enums = `SELECT format('%I.%I', n.nspname, t.typname)||' '||string_agg(e.enumlabel, ',' ORDER BY e.enumsortorder)
		FROM pg_enum e JOIN pg_type t ON t.oid=e.enumtypid JOIN pg_namespace n ON n.oid=t.typnamespace
		WHERE n.nspname NOT IN ('pg_catalog','information_schema','upwell') GROUP BY n.nspname, t.typname`
	se, err := pg.QueryStrings(ctx, src, enums)
	if err != nil {
		return nil, err
	}
	de, err := pg.QueryStrings(ctx, dst, enums)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, x := range de {
		have[x] = true
	}
	for _, x := range se {
		if !have[x] && scopeKeeps(scope, "enum", x) {
			name, _, _ := strings.Cut(x, " ")
			out = append(out, "enum "+name+" has different values")
		}
	}
	sort.Strings(out)
	return out, nil
}

type loSummary struct {
	Count int64  `json:"count"`
	Sum   string `json:"checksum"`
}

// largeObjects returns the number of large objects and an order-independent
// checksum of their contents (lo_get needs read access: the owner, or
// lo_compat_privileges).
func largeObjects(ctx context.Context, c *pgx.Conn) (loSummary, error) {
	var s loSummary
	var sum *string
	err := pg.QueryRow(ctx, c, `SELECT count(*), COALESCE(sum(('x'||substr(md5(m.oid::text||':'||md5(lo_get(m.oid))),1,15))::bit(60)::bigint),0)::text FROM pg_largeobject_metadata m`).Scan(&s.Count, &sum)
	if sum != nil {
		s.Sum = *sum
	}
	return s, err
}

// EndStaleEngineSessions ends the engine's leftover sessions in the
// connected target database (D89): pgcopydb names its sessions
// "pgcopydb[<pid>]". Called only when no engine runs for the database, so
// any such session of this user there is a previous attempt's, for example
// an apply whose connection stalled (the droplet, 2026-10-14). Alive, it
// keeps the replication origin, and every new apply fails with "replication
// origin with ID n is already active for PID p".
func EndStaleEngineSessions(ctx context.Context, c *pgx.Conn) ([]string, error) {
	rows, err := pg.Query(ctx, c, `SELECT pid, application_name, COALESCE(state,''), COALESCE(client_addr::text,'local'), backend_start::text,
		pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname = current_database() AND usename = current_user AND pid <> pg_backend_pid() AND application_name LIKE 'pgcopydb[%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var pid int32
		var app, state, addr, start string
		var ok bool
		if err := rows.Scan(&pid, &app, &state, &addr, &start, &ok); err != nil {
			return out, err
		}
		if ok {
			out = append(out, fmt.Sprintf("pid %d (%s from %s, %s, started %s)", pid, app, addr, state, start))
		}
	}
	return out, rows.Err()
}

// fullNoKeyWhy names the likely cause of a count difference on a table whose
// identical rows the engine cannot tell apart (Part 1, scenario 8).
func fullNoKeyWhy(t tableInfo) string {
	if !t.FullNoKey {
		return ""
	}
	return ": REPLICA IDENTITY FULL without a unique key, so an UPDATE or DELETE of one of several identical rows was applied to all of them on the target (preflight identity_full_duplicates); add a primary key and restart this database from zero"
}

// ActiveCronJobs lists the active pg_cron jobs that run in any of dbs, as
// "name (schedule, in database)". pg_cron keeps its jobs in the one database
// named by cron.database_name; without pg_cron loaded there are none. Under
// pg_cron's row security a non-superuser sees only its own jobs (D148).
func ActiveCronJobs(ctx context.Context, src pg.Conn, dbs []string) ([]string, error) {
	c, err := pg.Connect(ctx, src, 30*time.Second)
	if err != nil {
		return nil, err
	}
	var cronDB string
	err = pg.QueryRow(ctx, c, `SELECT coalesce(current_setting('cron.database_name', true), '')`).Scan(&cronDB)
	c.Close(ctx)
	if err != nil || cronDB == "" {
		return nil, err
	}
	cc, err := pg.Connect(ctx, src.WithDB(cronDB), 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer cc.Close(ctx)
	var has bool
	if err := pg.QueryRow(ctx, cc, `SELECT to_regclass('cron.job') IS NOT NULL AND has_table_privilege('cron.job', 'SELECT')`).Scan(&has); err != nil || !has {
		return nil, err
	}
	return pg.QueryStrings(ctx, cc, `SELECT format('%s (%s, in %s)', coalesce(jobname, 'job ' || jobid), schedule, database) FROM cron.job WHERE active AND database = ANY($1) ORDER BY jobid`, dbs)
}
