// Package pgpack is the PostgreSQL check pack: discovery, preflight checks,
// heartbeat and verification. It and the pgcopydb engine are the only places
// that assume PostgreSQL.
package pgpack

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pagombin/upwell/internal/pg"
)

// DiscoveredDB is one source database.
type DiscoveredDB struct {
	Name           string `json:"name"`
	SizeBytes      int64  `json:"size_bytes"`
	Tables         int    `json:"tables"`
	RowsEstimate   int64  `json:"rows_estimate"`
	Sequences      int    `json:"sequences"`
	Views          int    `json:"views"`
	Unlogged       int    `json:"unlogged"`
	LargeObjects   int64  `json:"large_objects"`
	Encoding       string `json:"encoding"`
	Collate        string `json:"collate"`
	Include        bool   `json:"include"`
	SkipReason     string `json:"skip_reason,omitempty"`
	ExistsOnTarget bool   `json:"exists_on_target"`
}

// systemDBs are never migrated.
var systemDBs = map[string]string{
	"template0": "template database",
	"template1": "template database",
	"_dodb":     "DigitalOcean internal database",
}

// Discover lists source databases with sizes and object counts.
func Discover(ctx context.Context, src, dst pg.Conn) ([]DiscoveredDB, error) {
	c, err := pg.Connect(ctx, src, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close(ctx)
	// pg_database_size needs CONNECT on the database (or pg_read_all_stats):
	// a database the user may not reach (DigitalOcean's internal ones, for a
	// user other than doadmin) failed the whole list (D117). Its size is
	// left at 0, and the connection below gives the reason it is skipped.
	rows, err := pg.Query(ctx, c, `SELECT datname,
			CASE WHEN has_database_privilege(oid, 'CONNECT') OR pg_has_role('pg_read_all_stats', 'MEMBER') THEN pg_database_size(oid) ELSE 0 END,
			pg_encoding_to_char(encoding), datcollate
		FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname`)
	if err != nil {
		return nil, err
	}
	var out []DiscoveredDB
	for rows.Next() {
		var d DiscoveredDB
		if err := rows.Scan(&d.Name, &d.SizeBytes, &d.Encoding, &d.Collate); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, d)
	}
	rows.Close()
	// An error while reading the rows ended the loop as if there were none:
	// the wizard showed "No databases found" instead of the error.
	if err := rows.Err(); err != nil {
		return nil, err
	}
	targets := map[string]bool{}
	if t, err := pg.Connect(ctx, dst, 30*time.Second); err == nil {
		names, _ := pg.QueryStrings(ctx, t, `SELECT datname FROM pg_database`)
		for _, n := range names {
			targets[n] = true
		}
		t.Close(ctx)
	}
	for i := range out {
		d := &out[i]
		d.ExistsOnTarget = targets[d.Name]
		if r, ok := systemDBs[d.Name]; ok {
			d.SkipReason = r
			continue
		}
		if !pg.ValidDBName(d.Name) {
			d.SkipReason = "name uses characters Upwell does not allow"
			continue
		}
		dc, err := pg.Connect(ctx, src.WithDB(d.Name), 30*time.Second)
		if err != nil {
			d.SkipReason = "cannot connect: " + err.Error()
			continue
		}
		pg.QueryRow(ctx, dc, `SELECT
			(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind IN ('r','p') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%' AND n.nspname <> 'upwell'),
			(SELECT COALESCE(sum(GREATEST(c.reltuples,0)),0)::bigint FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind='r' AND n.nspname NOT IN ('pg_catalog','information_schema')),
			(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind='S' AND n.nspname NOT IN ('pg_catalog','information_schema')),
			(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind IN ('v','m') AND n.nspname NOT IN ('pg_catalog','information_schema')),
			(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind='r' AND c.relpersistence='u' AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_temp%'),
			(SELECT count(*) FROM pg_largeobject_metadata)`).Scan(&d.Tables, &d.RowsEstimate, &d.Sequences, &d.Views, &d.Unlogged, &d.LargeObjects)
		dc.Close(ctx)
		if d.Tables == 0 && d.Sequences == 0 && d.Views == 0 {
			d.SkipReason = "no user objects"
			continue
		}
		d.Include = true
	}
	return out, nil
}

// PluginChoice decides the decoding plugin for one database.
type PluginChoice struct {
	Plugin  string   `json:"plugin"`
	Reasons []string `json:"reasons,omitempty"`
	Forced  bool     `json:"forced"`
	OK      bool     `json:"ok"`
}

// ChoosePlugin checks whether pgoutput can create its publication (no
// unlogged tables, ownership of every table, CREATE on the database) and
// switches to test_decoding when it cannot, unless pgoutput is forced.
func ChoosePlugin(ctx context.Context, c *pgx.Conn, setting string) (PluginChoice, error) {
	if setting == "test_decoding" || setting == "wal2json" {
		return PluginChoice{Plugin: setting, Forced: true, OK: true}, nil
	}
	var unlogged, notOwned int
	var create bool
	err := pg.QueryRow(ctx, c, `SELECT
		(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind='r' AND c.relpersistence='u' AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_temp%'),
		(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind IN ('r','p') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%' AND NOT pg_has_role(c.relowner,'USAGE')),
		has_database_privilege(current_database(),'CREATE')`).Scan(&unlogged, &notOwned, &create)
	if err != nil {
		return PluginChoice{}, err
	}
	var reasons []string
	if unlogged > 0 {
		reasons = append(reasons, fmt.Sprintf("%d unlogged table(s): a pgoutput publication cannot include them", unlogged))
	}
	if notOwned > 0 {
		reasons = append(reasons, fmt.Sprintf("%d table(s) are owned by another role: the publication needs ownership", notOwned))
	}
	if !create {
		reasons = append(reasons, "no CREATE privilege on the database: the publication cannot be created")
	}
	if len(reasons) == 0 {
		return PluginChoice{Plugin: "pgoutput", OK: true}, nil
	}
	if setting == "pgoutput" {
		return PluginChoice{Plugin: "pgoutput", Reasons: reasons, Forced: true, OK: false}, nil
	}
	return PluginChoice{Plugin: "test_decoding", Reasons: reasons, OK: true}, nil
}

// NormalizeLocale makes en_US.UTF-8, en_US.utf-8 and en_US.utf8 compare equal.
func NormalizeLocale(l string) string {
	l = strings.ToLower(strings.TrimSpace(l))
	l = strings.ReplaceAll(l, "utf-8", "utf8")
	return l
}

// HeartbeatDDL creates the heartbeat schema and table (D5).
const HeartbeatDDL = `CREATE SCHEMA IF NOT EXISTS upwell;
CREATE TABLE IF NOT EXISTS upwell.heartbeat (id bigserial PRIMARY KEY, kind text NOT NULL, token text NOT NULL, written_at timestamptz NOT NULL DEFAULT now())`

// EnsureHeartbeat creates the heartbeat table on the source database.
func EnsureHeartbeat(ctx context.Context, c pg.Conn) error {
	conn, err := pg.Connect(ctx, c, 30*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if _, err := pg.Exec(ctx, conn, `SET default_transaction_read_only = off`); err != nil {
		return err
	}
	_, err = pg.Exec(ctx, conn, HeartbeatDDL)
	return err
}

// WriteHeartbeat writes one row and returns the source WAL position read just
// before the write (D3).
func WriteHeartbeat(ctx context.Context, c pg.Conn, kind, token string) (before string, err error) {
	conn, err := pg.Connect(ctx, c, 30*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close(ctx)
	// Read-write explicitly: under the write freeze new sessions default to
	// read-only, and the heartbeat must still be written.
	if _, err := pg.Exec(ctx, conn, `SET default_transaction_read_only = off`); err != nil {
		return "", err
	}
	if err := pg.QueryRow(ctx, conn, `SELECT pg_current_wal_lsn()::text`).Scan(&before); err != nil {
		return "", err
	}
	_, err = pg.Exec(ctx, conn, `INSERT INTO upwell.heartbeat(kind, token) VALUES ($1, $2)`, kind, token)
	return before, err
}

// HeartbeatLatency returns seconds between the newest periodic heartbeat on
// the source and the newest one applied on the target.
func HeartbeatLatency(ctx context.Context, src, dst *pgx.Conn) (float64, bool) {
	var s, d *time.Time
	if pg.QueryRow(ctx, src, `SELECT max(written_at) FROM upwell.heartbeat`).Scan(&s) != nil || s == nil {
		return 0, false
	}
	if pg.QueryRow(ctx, dst, `SELECT max(written_at) FROM upwell.heartbeat`).Scan(&d) != nil || d == nil {
		return 0, false
	}
	return s.Sub(*d).Seconds(), true
}

// HeartbeatOnTarget reports whether the token reached the target.
func HeartbeatOnTarget(ctx context.Context, c pg.Conn, token string) (bool, error) {
	conn, err := pg.Connect(ctx, c, 30*time.Second)
	if err != nil {
		return false, err
	}
	defer conn.Close(ctx)
	var n int
	err = pg.QueryRow(ctx, conn, `SELECT count(*) FROM upwell.heartbeat WHERE token=$1`, token).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// OriginProgress returns the target's replication origin progress.
func OriginProgress(ctx context.Context, c pg.Conn, origin string) (string, error) {
	conn, err := pg.Connect(ctx, c, 30*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close(ctx)
	var lsn *string
	err = pg.QueryRow(ctx, conn, `SELECT pg_replication_origin_progress($1, false)::text`, origin).Scan(&lsn)
	if err != nil {
		return "", err
	}
	if lsn == nil {
		return "", nil
	}
	return *lsn, nil
}

// TargetDB says how a target database was created.
type TargetDB struct {
	Created  bool
	Template string // template1 or template0
	// Wanted and Got describe the collation (provider and locale) of the
	// source database and of the database created on the target.
	Wanted, Got string
	// Fallback is why the target database does not have the source's
	// collation, or why its text sorts differently; empty when it matches.
	Fallback string
}

// EnsureTargetDB creates the target database when it does not exist, with the
// source database's encoding, locale provider and locale. It prefers
// template1 (so grants the provider set up there are inherited) and uses
// template0 when the source's encoding or locale differs. When the target
// cannot provide the source's collation it creates the database with what it
// can and says so in Fallback (D53); it then compares how both databases sort
// text and reports a difference the same way.
func EnsureTargetDB(ctx context.Context, src, dst pg.Conn, srcDB, dstDB string) (TargetDB, error) {
	var r TargetDB
	t, err := pg.Connect(ctx, dst, 30*time.Second)
	if err != nil {
		return r, err
	}
	defer t.Close(ctx)
	var n int
	if err := pg.QueryRow(ctx, t, `SELECT count(*) FROM pg_database WHERE datname=$1`, dstDB).Scan(&n); err != nil {
		return r, fmt.Errorf("checking whether target database %s exists: %w", dstDB, err)
	}
	if n > 0 {
		return r, nil
	}
	s, err := pg.Connect(ctx, src.WithDB(srcDB), 30*time.Second)
	if err != nil {
		return r, err
	}
	defer s.Close(ctx)
	// to_jsonb reads columns that exist only in some versions (datlocprovider
	// from 15, daticulocale in 15 and 16, datlocale from 17).
	const collQ = `SELECT pg_encoding_to_char(encoding), datcollate, datctype, COALESCE(to_jsonb(d)->>'datlocprovider','c'),
		COALESCE(to_jsonb(d)->>'datlocale', to_jsonb(d)->>'daticulocale', '') FROM pg_database d WHERE datname=$1`
	var enc, collate, ctype, prov, icu string
	if err := pg.QueryRow(ctx, s, collQ, srcDB).Scan(&enc, &collate, &ctype, &prov, &icu); err != nil {
		return r, err
	}
	r.Wanted = describeCollation(prov, collate, icu)
	r.Created = true
	create := func(sql string) error { _, err := pg.Exec(ctx, t, sql); return err }
	name := pg.QuoteIdent(dstDB)
	switch prov {
	case "i", "b":
		// ICU (or the builtin provider): only template0 can change it.
		r.Template = "template0"
		provider := map[string]string{"i": "icu", "b": "builtin"}[prov]
		locKw := map[string]string{"i": "ICU_LOCALE", "b": "BUILTIN_LOCALE"}[prov]
		err := create(fmt.Sprintf(`CREATE DATABASE %s TEMPLATE template0 ENCODING %s LOCALE_PROVIDER %s %s %s LC_COLLATE %s LC_CTYPE %s`,
			name, pg.QuoteLiteral(enc), provider, locKw, pg.QuoteLiteral(icu), pg.QuoteLiteral(collate), pg.QuoteLiteral(ctype)))
		if err != nil {
			r.Fallback = fmt.Sprintf("the target cannot create a database with %s (%v)", r.Wanted, firstLine(err))
			if err2 := createLibc(create, name, enc, collate, ctype); err2 != nil {
				return r, fmt.Errorf("creating target database %s: %w", dstDB, err)
			}
		}
	default:
		var tEnc, tCollate, tCtype string
		if err := pg.QueryRow(ctx, t, `SELECT pg_encoding_to_char(encoding), datcollate, datctype FROM pg_database WHERE datname='template1'`).Scan(&tEnc, &tCollate, &tCtype); err != nil {
			return r, fmt.Errorf("reading the target's template1: %w", err)
		}
		if tEnc == enc && NormalizeLocale(tCollate) == NormalizeLocale(collate) && NormalizeLocale(tCtype) == NormalizeLocale(ctype) {
			if err := create(fmt.Sprintf(`CREATE DATABASE %s TEMPLATE template1`, name)); err == nil {
				r.Template = "template1"
				break
			}
		}
		r.Template = "template0"
		if err := create(fmt.Sprintf(`CREATE DATABASE %s TEMPLATE template0 ENCODING %s LC_COLLATE %s LC_CTYPE %s`, name, pg.QuoteLiteral(enc), pg.QuoteLiteral(collate), pg.QuoteLiteral(ctype))); err != nil {
			r.Fallback = fmt.Sprintf("the target has no locale %s (%v)", collate, firstLine(err))
			if err2 := create(fmt.Sprintf(`CREATE DATABASE %s TEMPLATE template0 ENCODING %s`, name, pg.QuoteLiteral(enc))); err2 != nil {
				return r, fmt.Errorf("creating target database %s: %w", dstDB, err)
			}
		}
	}
	// What was created, and does it sort text like the source?
	if err := pg.QueryRow(ctx, t, collQ, dstDB).Scan(&enc, &collate, &ctype, &prov, &icu); err != nil {
		return r, fmt.Errorf("reading the new target database's collation: %w", err)
	}
	r.Got = describeCollation(prov, collate, icu)
	if r.Fallback == "" {
		tc, err := pg.Connect(ctx, dst.WithDB(dstDB), 30*time.Second)
		if err != nil {
			return r, err
		}
		defer tc.Close(ctx)
		const sortQ = `SELECT string_agg(x, '|' ORDER BY x) FROM (VALUES ('a'),('B'),('_c'),('ä'),('Z'),('1'),('é'),('e'),('Ö'),('o')) v(x)`
		var a, b string
		if err := pg.QueryRow(ctx, s, sortQ).Scan(&a); err != nil {
			return r, err
		}
		if err := pg.QueryRow(ctx, tc, sortQ).Scan(&b); err != nil {
			return r, err
		}
		if a != b {
			r.Fallback = fmt.Sprintf("text sorts differently (source %s, target %s)", a, b)
		}
	}
	return r, nil
}

func createLibc(create func(string) error, name, enc, collate, ctype string) error {
	if err := create(fmt.Sprintf(`CREATE DATABASE %s TEMPLATE template0 ENCODING %s LC_COLLATE %s LC_CTYPE %s`, name, pg.QuoteLiteral(enc), pg.QuoteLiteral(collate), pg.QuoteLiteral(ctype))); err == nil {
		return nil
	}
	return create(fmt.Sprintf(`CREATE DATABASE %s TEMPLATE template0 ENCODING %s`, name, pg.QuoteLiteral(enc)))
}

func describeCollation(provider, collate, locale string) string {
	switch provider {
	case "i":
		return "ICU collation " + locale
	case "b":
		return "builtin collation " + locale
	}
	return "libc collation " + collate
}

func firstLine(err error) string {
	m := err.Error()
	if i := strings.IndexByte(m, '\n'); i >= 0 {
		m = m[:i]
	}
	return m
}

// SortDiscovered orders included databases first, then by size descending.
func SortDiscovered(ds []DiscoveredDB) {
	sort.SliceStable(ds, func(i, j int) bool {
		if ds[i].Include != ds[j].Include {
			return ds[i].Include
		}
		return ds[i].SizeBytes > ds[j].SizeBytes
	})
}

// ProviderExtensions are a hosting provider's own management extensions:
// platform plumbing installed and owned by the provider's superuser, with
// grants to the provider's own roles. They are never copied: the target's
// platform manages its own, and a non-superuser could not restore their
// grants anyway (D76).
var ProviderExtensions = map[string]string{
	"aiven_extras": "the management functions of Aiven-based clusters, such as DigitalOcean's Standard PostgreSQL",
}

// LeftOutExtension is a provider extension whose schema is left out of the copy.
type LeftOutExtension struct {
	Name   string `json:"name"`
	Schema string `json:"schema"`
	What   string `json:"what"`
}

// Extensions is what EnsureExtensions did.
type Extensions struct {
	Created []string           `json:"created"`
	LeftOut []LeftOutExtension `json:"left_out"`
	// ExcludeSchemas are the left-out extensions' schemas: the engine skips
	// them entirely (the schema, its grants and comments).
	ExcludeSchemas []string `json:"exclude_schemas"`
}

// ErrExtensionsUnavailable says which source extensions the target cannot
// provide; the engine is not started.
type ErrExtensionsUnavailable struct{ Names []string }

func (e *ErrExtensionsUnavailable) Error() string {
	return "these extensions are installed in the source database but not available on the target: " + strings.Join(e.Names, ", ")
}

// EnsureExtensions prepares, in the target database, every extension
// installed in the source database (the engine runs with --skip-extensions,
// because a non-superuser cannot restore extension objects):
//   - a provider's management extension (ProviderExtensions) whose schema
//     holds nothing but its own objects is left out, schema and all;
//   - an extension already on the target is kept;
//   - one the target cannot provide is an error naming it, checked at every
//     launch (preflight checks it only at the start, and the source can gain
//     an extension later);
//   - any other is created in the same schema, creating the schema first
//     when it does not exist yet (the engine leaves an existing schema alone).
func EnsureExtensions(ctx context.Context, src, dst pg.Conn) (Extensions, error) {
	var res Extensions
	sc, err := pg.Connect(ctx, src, 30*time.Second)
	if err != nil {
		return res, fmt.Errorf("source: %w", err)
	}
	defer sc.Close(ctx)
	// For each extension: whether its schema holds anything that is not one
	// of its own members (a relation, function or type; array and row types
	// follow their element and relation).
	rows, err := pg.Query(ctx, sc, `SELECT e.extname, n.nspname, n.nspname IN ('public','pg_catalog') OR EXISTS (
			SELECT 1 FROM (
				SELECT 'pg_class'::regclass AS cls, c.oid FROM pg_class c WHERE c.relnamespace = n.oid AND c.relkind IN ('r','p','v','m','f','S')
				UNION ALL SELECT 'pg_proc'::regclass, p.oid FROM pg_proc p WHERE p.pronamespace = n.oid
				UNION ALL SELECT 'pg_type'::regclass, t.oid FROM pg_type t WHERE t.typnamespace = n.oid AND t.typrelid = 0 AND t.typcategory <> 'A'
			) o WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = o.cls AND d.objid = o.oid
				AND d.refclassid = 'pg_extension'::regclass AND d.refobjid = e.oid AND d.deptype = 'e'))
		FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname <> 'plpgsql' ORDER BY e.oid`)
	if err != nil {
		return res, err
	}
	type ext struct {
		name, schema string
		shared       bool
	}
	var exts []ext
	for rows.Next() {
		var x ext
		if err := rows.Scan(&x.name, &x.schema, &x.shared); err != nil {
			rows.Close()
			return res, err
		}
		exts = append(exts, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	if len(exts) == 0 {
		return res, nil
	}
	dc, err := pg.Connect(ctx, dst, 30*time.Second)
	if err != nil {
		return res, fmt.Errorf("target: %w", err)
	}
	defer dc.Close(ctx)
	var unavailable []string
	var create []ext
	for _, x := range exts {
		if what, ok := ProviderExtensions[x.name]; ok && !x.shared {
			res.LeftOut = append(res.LeftOut, LeftOutExtension{Name: x.name, Schema: x.schema, What: what})
			res.ExcludeSchemas = append(res.ExcludeSchemas, x.schema)
			continue
		}
		var present, available bool
		if err := pg.QueryRow(ctx, dc, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = $1), EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = $1)`, x.name).Scan(&present, &available); err != nil {
			return res, fmt.Errorf("checking extension %s on the target: %w", x.name, err)
		}
		switch {
		case present:
		case !available:
			unavailable = append(unavailable, fmt.Sprintf("%s (schema %s)", x.name, x.schema))
		default:
			create = append(create, x)
		}
	}
	if len(unavailable) > 0 {
		return res, &ErrExtensionsUnavailable{Names: unavailable}
	}
	for _, x := range create {
		if err := ensureSchema(ctx, dc, x.schema); err != nil {
			return res, fmt.Errorf("creating schema %s for extension %s on the target: %w", x.schema, x.name, err)
		}
		if _, err := dc.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS "+pg.QuoteIdent(x.name)+" SCHEMA "+pg.QuoteIdent(x.schema)); err != nil {
			return res, fmt.Errorf("creating extension %s on the target: %w", x.name, err)
		}
		res.Created = append(res.Created, x.name)
	}
	return res, nil
}

// ensureSchema creates schema on the target unless it exists. CREATE SCHEMA
// IF NOT EXISTS still refuses a name starting with pg_, so an extension that
// lives in pg_catalog (pg_cron on DigitalOcean) failed the database before
// its own CREATE EXTENSION could run (D119).
func ensureSchema(ctx context.Context, c *pgx.Conn, schema string) error {
	var exists bool
	if err := pg.QueryRow(ctx, c, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err := c.Exec(ctx, "CREATE SCHEMA "+pg.QuoteIdent(schema))
	return err
}

// MigratedRelations lists the relations a migration copies, as schema.name
// (with target, as "relkind schema.name", top-level only and without the
// upwell schema), for Restart from zero's cleanup. Objects that belong to an
// extension are left out: the extension owns them, and dropping one is
// refused ("cannot drop view pg_buffercache because extension pg_buffercache
// requires it", D119).
func MigratedRelations(ctx context.Context, c *pgx.Conn, target bool) ([]string, error) {
	sel, where := `format('%I.%I', n.nspname, c.relname)`, ``
	if target {
		sel, where = `c.relkind::text||' '||format('%I.%I', n.nspname, c.relname)`, ` AND NOT c.relispartition AND n.nspname <> 'upwell'`
	}
	return pg.QueryStrings(ctx, c, `SELECT `+sel+` FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE c.relkind IN ('r','p','v','m','S','f') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'`+where+`
		AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')`)
}

