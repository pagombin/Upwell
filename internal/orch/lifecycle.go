package orch

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pagombin/upwell/internal/audit"
	"github.com/pagombin/upwell/internal/engine"
	"github.com/pagombin/upwell/internal/pg"
	"github.com/pagombin/upwell/internal/pgpack"
	"github.com/pagombin/upwell/internal/settings"
	"github.com/pagombin/upwell/internal/store"
)

// UserError is shown to the operator as is (HTTP 400/409).
type UserError struct {
	Code        string
	Msg         string
	Remediation string
}

func (e *UserError) Error() string { return e.Msg }

func uerr(code, msg, fix string) error { return &UserError{Code: code, Msg: msg, Remediation: fix} }

func newShortID() string {
	const alpha = "abcdefghjkmnpqrstuvwxyz23456789"
	b := make([]byte, 5)
	for i := range b {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alpha))))
		b[i] = alpha[n.Int64()]
	}
	return "m" + string(b)
}

// CreateMigration makes a draft.
func (o *Orchestrator) CreateMigration(ctx context.Context, a audit.Actor, name string) (Migration, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 120 {
		return Migration{}, uerr("invalid_name", "Give the migration a name of 1 to 120 characters.", "")
	}
	m := Migration{ID: store.NewID(), ShortID: newShortID(), Name: name, State: MDraft, Mode: "online", Engine: o.eng.Name(), Settings: map[string]any{}, CreatedBy: a.Username, CreatedAt: store.Now()}
	m.UpdatedAt = m.CreatedAt
	_, err := o.st.DB.ExecContext(ctx, `INSERT INTO migrations(id,short_id,name,state,mode,engine,settings,flags,created_by,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		m.ID, m.ShortID, m.Name, m.State, m.Mode, m.Engine, "{}", "{}", m.CreatedBy, m.CreatedAt, m.UpdatedAt)
	if err != nil {
		return m, err
	}
	o.audit.Append(ctx, a, "migration.create", m.ID, nil, map[string]any{"name": name, "short_id": m.ShortID})
	o.Event(ctx, m.ID, "", "created", "info", fmt.Sprintf("Migration %q created by %s", name, a.Username), nil)
	return m, nil
}

func (o *Orchestrator) requireEditable(m Migration) error {
	if m.Flags.Started {
		return uerr("frozen", "This migration has started; its settings and databases are frozen.", "Abort and clean up, then create a new migration to change them.")
	}
	return nil
}

// UpdateMigration changes the name and per-migration setting overrides.
// Editing sends a Ready migration back to Draft until preflight runs again.
func (o *Orchestrator) UpdateMigration(ctx context.Context, a audit.Actor, id string, name *string, overrides map[string]any) (Migration, error) {
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return m, err
	}
	if err := o.requireEditable(m); err != nil {
		return m, err
	}
	before := map[string]any{"name": m.Name, "settings": m.Settings}
	if name != nil {
		n := strings.TrimSpace(*name)
		if n == "" || len(n) > 120 {
			return m, uerr("invalid_name", "Give the migration a name of 1 to 120 characters.", "")
		}
		m.Name = n
	}
	if overrides != nil {
		g, _ := o.settings.Global(ctx)
		if _, err := settings.ForMigration(g, overrides); err != nil {
			return m, uerr("invalid_setting", err.Error(), "")
		}
		m.Settings = overrides
	}
	o.st.DB.ExecContext(ctx, `UPDATE migrations SET name=?, settings=?, updated_at=? WHERE id=?`, m.Name, toJSON(m.Settings), store.Now(), m.ID)
	o.updateFlags(ctx, m.ID, func(f *Flags) { f.PreflightOK = false })
	o.audit.Append(ctx, a, "migration.update", m.ID, before, map[string]any{"name": m.Name, "settings": m.Settings})
	o.refreshState(ctx, m.ID)
	return o.GetMigration(ctx, m.ID)
}

// ConnInput is a manual connection.
type ConnInput struct {
	Host      string  `json:"host"`
	Port      int     `json:"port"`
	User      string  `json:"user"`
	Password  string  `json:"password"`
	DBName    string  `json:"dbname"`
	SSLMode   string  `json:"sslmode"`
	CACert    string  `json:"ca_cert"`
	StorageGB float64 `json:"storage_gb"`
}

// Validate checks a connection input.
func (c *ConnInput) Validate() error {
	c.Host = strings.TrimSpace(c.Host)
	if c.Host == "" || len(c.Host) > 253 || strings.ContainsAny(c.Host, " /@") {
		return uerr("invalid_host", "Enter a hostname or IP address.", "")
	}
	if c.Port == 0 {
		c.Port = 25060
	}
	if c.Port < 1 || c.Port > 65535 {
		return uerr("invalid_port", "The port must be between 1 and 65535.", "")
	}
	if c.User == "" || len(c.User) > 63 {
		return uerr("invalid_user", "Enter the database user, usually doadmin.", "")
	}
	if c.DBName == "" {
		c.DBName = "defaultdb"
	}
	if c.SSLMode == "" {
		c.SSLMode = "require"
	}
	switch c.SSLMode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return uerr("invalid_sslmode", "SSL mode must be one of disable, allow, prefer, require, verify-ca or verify-full.", "")
	}
	if c.StorageGB < 0 || c.StorageGB > 1e6 {
		return uerr("invalid_storage", "Storage size must be between 0 and 1,000,000 GB.", "")
	}
	return nil
}

// PG returns the input as pg.Conn.
func (c ConnInput) PG() pg.Conn {
	return pg.Conn{Host: c.Host, Port: c.Port, User: c.User, Password: c.Password, DBName: c.DBName, SSLMode: c.SSLMode}
}

// SetConnection stores the source or target connection. The permission
// record must exist before any connection is attempted (spec: security).
func (o *Orchestrator) SetConnection(ctx context.Context, a audit.Actor, id, kind string, in ConnInput) (Connection, error) {
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return Connection{}, err
	}
	if err := in.Validate(); err != nil {
		return Connection{}, err
	}
	existingID := m.SourceConnID
	if kind == "target" {
		existingID = m.TargetConnID
	}
	// D100: after the start, only changes that cannot strand the migration.
	var before *Connection
	if m.Flags.Started {
		if existingID == "" {
			return Connection{}, uerr("conn_frozen", "This migration started without a "+kind+" connection.", "")
		}
		oldPG, old, err := o.PGConn(ctx, existingID)
		if err != nil {
			return Connection{}, err
		}
		unlock := o.lock(m.ID) // no launch or resume while this is decided
		defer unlock()
		if m, err = o.GetMigration(ctx, id); err != nil {
			return Connection{}, err
		}
		if err := o.checkStartedConnChange(ctx, m, kind, old, oldPG, in); err != nil {
			return Connection{}, err
		}
		if classifyConnChange(old, in) == changeNone {
			return old, nil
		}
		before = &old
	}
	var secretID string
	if in.Password != "" {
		secretID, err = o.vault.Put(ctx, kind+" password for "+m.ShortID, in.Password)
		if err != nil {
			return Connection{}, err
		}
	} else if existingID != "" {
		if old, err := o.GetConnection(ctx, existingID); err == nil {
			secretID = old.PasswordSecretID
		}
	}
	cid := store.NewID()
	_, err = o.st.DB.ExecContext(ctx, `INSERT INTO connections(id,kind,discovery,host,port,username,dbname,sslmode,ca_cert,password_secret_id,storage_gb,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		cid, kind, "manual", in.Host, in.Port, in.User, in.DBName, in.SSLMode, store.NullString(in.CACert), store.NullString(secretID), in.StorageGB, store.Now())
	if err != nil {
		return Connection{}, err
	}
	col := "source_conn_id"
	if kind == "target" {
		col = "target_conn_id"
	}
	o.st.DB.ExecContext(ctx, `UPDATE migrations SET `+col+`=?, updated_at=? WHERE id=?`, cid, store.Now(), m.ID)
	if before != nil {
		if err := o.retargetEngines(ctx, m); err != nil {
			o.st.DB.ExecContext(ctx, `UPDATE migrations SET `+col+`=?, updated_at=? WHERE id=?`, existingID, store.Now(), m.ID)
			if rerr := o.retargetEngines(ctx, m); rerr != nil {
				o.logf("error", "orchestrator", m.ID, "", "", "putting the engines back on the old %s connection failed: %v", kind, rerr)
			}
			return Connection{}, uerr("conn_engine", "The "+kind+" connection was not changed: the engine's records could not be updated ("+err.Error()+").", "The old connection is still in use.")
		}
	}
	after := map[string]any{"host": in.Host, "port": in.Port, "user": in.User, "dbname": in.DBName, "sslmode": in.SSLMode, "password_changed": in.Password != ""}
	if before == nil {
		o.updateFlags(ctx, m.ID, func(f *Flags) { f.PreflightOK = false })
		o.audit.Append(ctx, a, "migration.connection."+kind, m.ID, nil, after)
	} else {
		was := map[string]any{"host": before.Host, "port": before.Port, "user": before.User, "dbname": before.DBName, "sslmode": before.SSLMode}
		if _, err := o.audit.Append(ctx, a, "migration.connection."+kind, m.ID, was, after); err != nil {
			o.logf("error", "orchestrator", m.ID, "", "", "audit of the %s connection change failed: %v", kind, err)
		}
		o.Event(ctx, m.ID, "", "connection_changed", "warning", fmt.Sprintf("%s changed the %s connection of a started migration (%s:%d as %s, was %s:%d as %s%s); the next launch or resume uses it.",
			a.Username, kind, in.Host, in.Port, in.User, before.Host, before.Port, before.User, map[bool]string{true: ", new password", false: ""}[in.Password != ""]), nil)
		go func(ctx context.Context) { // a new address must be allowed
			if _, _, err := o.SyncFirewall(ctx); err != nil {
				o.logf("warn", "orchestrator", m.ID, "", "", "firewall update after the %s connection change: %v", kind, err)
			}
		}(context.WithoutCancel(ctx))
	}
	o.refreshState(ctx, m.ID)
	return o.GetConnection(ctx, cid)
}

// ProbeResult is one connection test line.
type ProbeResult struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// TestConnection runs connectivity, version and privilege probes. dbs are
// the databases this side of the migration uses, when already chosen.
func TestConnection(ctx context.Context, c pg.Conn, kind string, dbs ...string) []ProbeResult {
	var out []ProbeResult
	conn, err := pg.Connect(ctx, c, 15*time.Second)
	if err != nil {
		return append(out, ProbeResult{"connect", false, err.Error()})
	}
	defer conn.Close(ctx)
	var ver string
	conn.QueryRow(ctx, `SHOW server_version`).Scan(&ver)
	out = append(out, ProbeResult{"connect", true, "Connected as " + c.User + "."}, ProbeResult{"version", true, "PostgreSQL " + ver + "."})
	var ssl bool
	conn.QueryRow(ctx, `SELECT COALESCE((SELECT ssl FROM pg_stat_ssl WHERE pid=pg_backend_pid()), false)`).Scan(&ssl)
	if ssl {
		out = append(out, ProbeResult{"tls", true, "The connection is encrypted."})
	} else {
		out = append(out, ProbeResult{"tls", c.SSLMode == "disable", "The connection is not encrypted."})
	}
	if ss, err := pg.ProbeSession(ctx, conn, c); err != nil {
		out = append(out, ProbeResult{"session", false, "Could not confirm that sessions keep their settings: " + err.Error()})
	} else if !ss.Pinned {
		out = append(out, ProbeResult{"session", false, "A connection pooler in transaction mode is in between: use the direct port."})
	} else if ss.ProxyLikely {
		out = append(out, ProbeResult{"session", true, "A pooler or proxy is probably in between (PostgreSQL sees " + orDash(ss.ClientAddr) + "); sessions kept their settings."})
	} else {
		out = append(out, ProbeResult{"session", true, "Sessions keep their settings (no transaction pooling)."})
	}
	out = append(out, endpointProbes(ctx, conn, c, dbs)...)
	var repl, super, createdb bool
	conn.QueryRow(ctx, `SELECT rolreplication, rolsuper, rolcreatedb FROM pg_roles WHERE rolname=current_user`).Scan(&repl, &super, &createdb)
	if kind == "source" {
		var wl string
		conn.QueryRow(ctx, `SHOW wal_level`).Scan(&wl)
		out = append(out, ProbeResult{"replication", repl || super, map[bool]string{true: "The user has the REPLICATION privilege.", false: "The user lacks REPLICATION."}[repl || super]},
			ProbeResult{"wal_level", wl == "logical", "wal_level is " + wl + "."})
	} else {
		ver, verr := pg.ServerVersionNum(ctx, conn)
		ap, err := pgpack.TargetApplyPrivileges(ctx, conn, ver)
		msg := "The user can apply replicated changes."
		okAP := ap.OK && err == nil && verr == nil
		switch {
		case verr != nil || err != nil:
			msg = "Could not check the apply privileges: " + firstErr(verr, err).Error() + "."
		case !ap.OK:
			msg = "The user cannot " + strings.Join(ap.Missing, " or ") + "."
		}
		out = append(out, ProbeResult{"apply_privileges", okAP, msg}, ProbeResult{"createdb", createdb || super, map[bool]string{true: "The user can create databases.", false: "The user cannot create databases."}[createdb || super]})
	}
	return out
}

// endpointProbes tells a primary from a standby, and a direct endpoint from
// a pooler that cannot reach the migration's databases (D130, Anco failure
// 1: the target's PgBouncer knew only defaultdb). Without chosen databases
// it asks for one that cannot exist: PostgreSQL answers that it does not
// exist, a pooler that knows only some databases refuses it.
func endpointProbes(ctx context.Context, conn *pgx.Conn, c pg.Conn, dbs []string) []ProbeResult {
	var out []ProbeResult
	var rec bool
	if err := conn.QueryRow(ctx, `SELECT pg_is_in_recovery()`).Scan(&rec); err != nil {
		out = append(out, ProbeResult{"primary", false, "Could not check whether this is the primary: " + err.Error()})
	} else if rec {
		out = append(out, ProbeResult{"primary", false, "This endpoint is a standby (read-only replica); " + pg.PoolerAdvice + "."})
	} else {
		out = append(out, ProbeResult{"primary", true, "This endpoint is a primary."})
	}
	probe := dbs
	if len(probe) == 0 {
		probe = []string{"upwell_endpoint_probe_" + store.NewID()}
	}
	var refused []string
	var first error
	for _, d := range probe {
		if d == c.DBName {
			continue
		}
		pc, err := pg.Connect(ctx, c.WithDB(d), 15*time.Second)
		if err == nil {
			pc.Close(ctx)
		} else if pg.PoolerRefusal(err) {
			refused = append(refused, d)
			if first == nil {
				first = err
			}
		}
	}
	switch {
	case len(refused) > 0 && len(dbs) > 0:
		out = append(out, ProbeResult{"endpoint", false, fmt.Sprintf("This endpoint is a connection pooler that does not know %s (it answered %q); %s.", strings.Join(refused, ", "), pg.PoolerReply(first), pg.PoolerAdvice)})
	case len(refused) > 0:
		out = append(out, ProbeResult{"endpoint", false, fmt.Sprintf("This endpoint is a connection pooler that knows only some databases (it answered %q for one that does not exist), so it may not reach the databases to migrate; %s.", pg.PoolerReply(first), pg.PoolerAdvice)})
	default:
		out = append(out, ProbeResult{"endpoint", true, "The endpoint reaches every database (no pooler that knows only some of them)."})
	}
	return out
}

// SetPermission stores the customer permission record. It is immutable once
// a connection to a customer cluster has been made (locked).
func (o *Orchestrator) SetPermission(ctx context.Context, a audit.Actor, id string, p Permission) (*Permission, error) {
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return nil, err
	}
	old, _ := o.GetPermission(ctx, m.ID)
	if old != nil && old.LockedAt != nil {
		return nil, uerr("permission_locked", "The permission record is locked because Upwell has already connected to the customer's clusters.", "Create a new migration if the permission changed.")
	}
	for _, f := range []*string{&p.Customer, &p.AccountID, &p.Ticket, &p.GrantedBy, &p.GrantedAt, &p.Scope, &p.Notes} {
		*f = strings.TrimSpace(*f)
		if len(*f) > 2000 {
			return nil, uerr("too_long", "Permission fields are limited to 2,000 characters.", "")
		}
	}
	now := store.Now()
	_, err = o.st.DB.ExecContext(ctx, `INSERT INTO permission_records(id,migration_id,customer,account_id,ticket,granted_by,granted_at,scope,notes,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(migration_id) DO UPDATE SET customer=excluded.customer, account_id=excluded.account_id, ticket=excluded.ticket, granted_by=excluded.granted_by, granted_at=excluded.granted_at, scope=excluded.scope, notes=excluded.notes, updated_at=excluded.updated_at`,
		store.NewID(), m.ID, p.Customer, p.AccountID, p.Ticket, p.GrantedBy, p.GrantedAt, p.Scope, store.NullString(p.Notes), now, now)
	if err != nil {
		return nil, err
	}
	o.audit.Append(ctx, a, "migration.permission", m.ID, old, p)
	o.refreshState(ctx, m.ID)
	return o.GetPermission(ctx, m.ID)
}

// requirePermission refuses cluster access without a complete record, and
// locks the record on first access.
func (o *Orchestrator) requirePermission(ctx context.Context, m Migration) error {
	p, err := o.GetPermission(ctx, m.ID)
	if err != nil {
		return err
	}
	if p == nil || len(p.Missing()) > 0 {
		return uerr("permission_required", "Record the customer's permission before Upwell connects to their clusters.", "Fill in step 1 of the migration: customer, account, ticket, who granted permission, when, and the scope.")
	}
	if p.LockedAt == nil {
		o.st.DB.ExecContext(ctx, `UPDATE permission_records SET locked_at=? WHERE migration_id=? AND locked_at IS NULL`, store.Now(), m.ID)
	}
	return nil
}

// TestMigrationConnection probes the stored source or target.
func (o *Orchestrator) TestMigrationConnection(ctx context.Context, id, kind string) ([]ProbeResult, error) {
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := o.requirePermission(ctx, m); err != nil {
		return nil, err
	}
	cid := m.SourceConnID
	if kind == "target" {
		cid = m.TargetConnID
	}
	if cid == "" {
		return nil, uerr("no_connection", "Enter the "+kind+" connection details first.", "")
	}
	c, _, err := o.PGConn(ctx, cid)
	if err != nil {
		return nil, err
	}
	var names []string
	if dbs, err := o.ListDatabases(ctx, m.ID); err == nil {
		for _, d := range included(dbs) {
			names = append(names, map[bool]string{true: d.TargetName, false: d.SourceName}[kind == "target"])
		}
	}
	return TestConnection(ctx, c, kind, names...), nil
}

// Discover lists source databases and stores the selection candidates.
func (o *Orchestrator) Discover(ctx context.Context, a audit.Actor, id string) ([]Database, error) {
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := o.requireEditable(m); err != nil {
		return nil, err
	}
	if err := o.requirePermission(ctx, m); err != nil {
		return nil, err
	}
	src, dst, err := o.Conns(ctx, m)
	if err != nil {
		return nil, uerr("no_connection", err.Error(), "Enter both connections first.")
	}
	found, err := pgpack.Discover(ctx, src, dst)
	if err != nil {
		return nil, err
	}
	existing, _ := o.ListDatabases(ctx, m.ID)
	prev := map[string]Database{}
	for _, d := range existing {
		prev[d.SourceName] = d
	}
	seen := map[string]bool{}
	now := store.Now()
	for _, f := range found {
		seen[f.Name] = true
		inc := f.Include
		target := f.Name
		if p, ok := prev[f.Name]; ok {
			inc = p.Include && f.SkipReason == ""
			o.st.DB.ExecContext(ctx, `UPDATE migration_databases SET skip_reason=?, size_bytes=?, rows_estimate=?, table_count=?, include=?, updated_at=? WHERE id=?`,
				store.NullString(f.SkipReason), f.SizeBytes, f.RowsEstimate, f.Tables, inc, now, p.ID)
			continue
		}
		o.st.DB.ExecContext(ctx, `INSERT INTO migration_databases(id,migration_id,source_name,target_name,include,skip_reason,state,slot_name,origin_name,instance,size_bytes,rows_estimate,table_count,created_at,updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, store.NewID(), m.ID, f.Name, target, inc, store.NullString(f.SkipReason), DPending,
			SlotNameFor(m.ShortID, f.Name), SlotNameFor(m.ShortID, f.Name), InstanceFor(m.ShortID, f.Name), f.SizeBytes, f.RowsEstimate, f.Tables, now, now)
	}
	for name, d := range prev {
		if !seen[name] {
			o.st.DB.ExecContext(ctx, `UPDATE migration_databases SET include=0, skip_reason='no longer on the source', updated_at=? WHERE id=?`, now, d.ID)
		}
	}
	o.updateFlags(ctx, m.ID, func(f *Flags) { f.PreflightOK = false })
	o.audit.Append(ctx, a, "migration.discover", m.ID, nil, map[string]any{"found": len(found)})
	o.refreshState(ctx, m.ID)
	return o.ListDatabases(ctx, m.ID)
}

// DBSelection chooses databases and target names.
type DBSelection struct {
	SourceName string `json:"source_name"`
	TargetName string `json:"target_name"`
	Include    bool   `json:"include"`
}

// SetDatabases updates the selection.
func (o *Orchestrator) SetDatabases(ctx context.Context, a audit.Actor, id string, sel []DBSelection) ([]Database, error) {
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := o.requireEditable(m); err != nil {
		return nil, err
	}
	dbs, _ := o.ListDatabases(ctx, m.ID)
	byName := map[string]Database{}
	for _, d := range dbs {
		byName[d.SourceName] = d
	}
	targets := map[string]bool{}
	for _, s := range sel {
		d, ok := byName[s.SourceName]
		if !ok {
			return nil, uerr("unknown_database", "Database "+s.SourceName+" was not discovered on the source.", "Run discovery again.")
		}
		if s.TargetName == "" {
			s.TargetName = s.SourceName
		}
		if !pg.ValidDBName(s.TargetName) {
			return nil, uerr("invalid_target_name", "Target name "+s.TargetName+" is not allowed: use letters, digits, _ $ and -, at most 63 characters, not starting with a digit.", "")
		}
		if s.Include && d.SkipReason != "" {
			return nil, uerr("skipped_database", s.SourceName+" cannot be migrated: "+d.SkipReason+".", "")
		}
		if s.Include {
			if targets[s.TargetName] {
				return nil, uerr("duplicate_target", "Two databases would be copied into "+s.TargetName+".", "Give each database its own target name.")
			}
			targets[s.TargetName] = true
		}
		o.st.DB.ExecContext(ctx, `UPDATE migration_databases SET include=?, target_name=?, updated_at=? WHERE id=?`, s.Include, s.TargetName, store.Now(), d.ID)
	}
	o.updateFlags(ctx, m.ID, func(f *Flags) { f.PreflightOK = false })
	o.audit.Append(ctx, a, "migration.databases", m.ID, nil, sel)
	o.refreshState(ctx, m.ID)
	return o.ListDatabases(ctx, m.ID)
}

// DeleteMigration purges a migration that is not running.
func (o *Orchestrator) DeleteMigration(ctx context.Context, a audit.Actor, id string) error {
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return err
	}
	if m.Flags.Started && !m.Flags.CleanedUp {
		return uerr("not_cleaned", "Clean up this migration before deleting it, so no slot or origin is left on the customer's clusters.", "Abort, then Clean up.")
	}
	for _, cid := range []string{m.SourceConnID, m.TargetConnID} {
		if cid != "" {
			if c, err := o.GetConnection(ctx, cid); err == nil && c.PasswordSecretID != "" {
				_ = o.vault.Delete(ctx, c.PasswordSecretID)
			}
		}
	}
	// O7: run directories are per database instance (and the roles copy's),
	// not one per migration.
	dbs, _ := o.ListDatabases(ctx, m.ID)
	o.st.DB.ExecContext(ctx, `DELETE FROM queue_entries WHERE migration_id=?`, m.ID)
	o.st.DB.ExecContext(ctx, `DELETE FROM migrations WHERE id=?`, m.ID)
	o.st.DB.ExecContext(ctx, `DELETE FROM logs WHERE migration_id=?`, m.ID)
	o.st.DB.ExecContext(ctx, `DELETE FROM events WHERE migration_id=?`, m.ID)
	o.st.DB.ExecContext(ctx, `DELETE FROM metric_samples WHERE series_id IN (SELECT id FROM metric_series WHERE migration_id=?)`, m.ID)
	o.st.DB.ExecContext(ctx, `DELETE FROM metric_rollups_1m WHERE series_id IN (SELECT id FROM metric_series WHERE migration_id=?)`, m.ID)
	o.st.DB.ExecContext(ctx, `DELETE FROM metric_series WHERE migration_id=?`, m.ID)
	o.st.DB.ExecContext(ctx, `DELETE FROM alerts WHERE migration_id=?`, m.ID)
	for _, d := range dbs {
		if d.Instance != "" && !strings.ContainsAny(d.Instance, "/\\") {
			os.RemoveAll(filepath.Join(o.cfg.RunsDir(), d.Instance))
		}
	}
	os.RemoveAll(filepath.Join(o.cfg.RunsDir(), m.ShortID+"-roles"))
	o.audit.Append(ctx, a, "migration.delete", m.ID, map[string]any{"name": m.Name}, nil)
	return nil
}

// ---------- start, stop, resume

// StartOptions are the operator's confirmations at start.
type StartOptions struct {
	WarningsReviewed bool `json:"warnings_reviewed"`
	// Offline only: how writes stop before the copy.
	ConfirmWritersStopped bool   `json:"confirm_writers_stopped"`
	WriteFreeze           bool   `json:"write_freeze"`
	FreezeConfirm         string `json:"freeze_confirm"`
	Role                  string `json:"-"` // the caller's role, set by the API
}

// Start freezes the settings and begins the migration. The scheduler launches
// databases up to max_concurrent_base_copies.
func (o *Orchestrator) Start(ctx context.Context, a audit.Actor, id string, opts StartOptions) (Migration, error) {
	unlock := o.lock(id)
	defer unlock()
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return m, err
	}
	if err := o.startChecks(ctx, m, opts); err != nil {
		return m, err
	}
	snap := o.Settings(ctx, m)
	if snap.Str("mode") == "offline" {
		if err := o.offlineChecks(ctx, m, opts); err != nil {
			return m, err
		}
	}
	if err := o.acquireRunLock(ctx, m); err != nil {
		return m, err
	}
	dbs, _ := o.ListDatabases(ctx, m.ID)
	if snap.Str("mode") == "offline" {
		return o.startOffline(ctx, a, m, opts, snap)
	}
	now := store.Now()
	o.st.DB.ExecContext(ctx, `UPDATE migrations SET settings_snapshot=?, started_at=?, frozen_at=?, updated_at=? WHERE id=?`, toJSON(snap), now, now, now, m.ID)
	o.updateFlags(ctx, m.ID, func(f *Flags) { f.Started = true; f.Paused = false })
	o.audit.Append(ctx, a, "migration.start", m.ID, nil, map[string]any{"settings_snapshot": snap, "warnings_reviewed": opts.WarningsReviewed})
	o.Event(ctx, m.ID, "", "started", "info", fmt.Sprintf("Migration started by %s with %d database(s)", a.Username, len(included(dbs))), nil)
	o.refreshState(ctx, m.ID)
	go o.Tick(context.Background())
	return o.GetMigration(ctx, m.ID)
}

// startChecks are the conditions to start (or queue) a migration.
func (o *Orchestrator) startChecks(ctx context.Context, m Migration, opts StartOptions) error {
	if m.Flags.Started {
		return uerr("already_started", "This migration has already started.", "")
	}
	if m.Fixture {
		return uerr("fixture", "This is a demonstration fixture and cannot be started.", "")
	}
	if err := o.requirePermission(ctx, m); err != nil {
		return err
	}
	// A mode the engine does not run must never be silently replaced by
	// another (a value stored before it was refused, D51).
	if mode, _ := m.Settings["mode"].(string); mode != "" {
		if _, err := settings.Validate("mode", mode); err != nil {
			return uerr("mode_unavailable", "This migration is set to "+mode+" mode: "+err.Error()+".", "Change the mode in the migration's options.")
		}
	}
	if !o.testHooks.SkipPreflightGate {
		run, results, err := o.LatestPreflight(ctx, m.ID)
		if err != nil || run == nil {
			return uerr("preflight_required", "Run preflight before starting.", "")
		}
		if run.State != "done" {
			return uerr("preflight_running", "Preflight is still running.", "Wait for it to finish.")
		}
		if !o.preflightStillValid(ctx, m) {
			return uerr("preflight_stale", "The migration changed after the last preflight.", "Run preflight again.")
		}
		var blocking, warnings int
		for _, r := range results {
			if r.Blocking() {
				blocking++
			}
			if r.Level == "warning" {
				warnings++
			}
		}
		if blocking > 0 {
			return uerr("preflight_blocked", fmt.Sprintf("%d preflight blocker(s) are unresolved.", blocking), "Fix them, or accept the acceptable ones with a reason, and run preflight again.")
		}
		if warnings > 0 && !opts.WarningsReviewed {
			return uerr("warnings_not_reviewed", fmt.Sprintf("Preflight raised %d warning(s).", warnings), "Tick \"I have reviewed the warnings\" to start.")
		}
	}
	dbs, _ := o.ListDatabases(ctx, m.ID)
	if len(included(dbs)) == 0 {
		return uerr("no_databases", "No databases are selected.", "")
	}
	return nil
}

// dbSpec builds the engine spec for one database.
func (o *Orchestrator) dbSpec(ctx context.Context, m Migration, d Database) (engine.DatabaseSpec, error) {
	src, dst, err := o.Conns(ctx, m)
	if err != nil {
		return engine.DatabaseSpec{}, err
	}
	v := o.Settings(ctx, m)
	conc := max(1, min(len(o.mustIncluded(ctx, m.ID)), v.Int("max_concurrent_base_copies")))
	tj, ij := settings.Jobs(v, conc)
	spec := engine.DatabaseSpec{MigrationID: m.ID, Source: d.SourceName, Target: d.TargetName, SourceConn: src, TargetConn: dst,
		Instance: d.Instance, SlotName: d.SlotName, OriginName: d.OriginName, Plugin: d.Plugin,
		RunDir: filepath.Join(o.cfg.RunsDir(), d.Instance), TableJobs: tj, IndexJobs: ij, SplitLarger: v.Str("split_tables_larger_than"),
		TCPUserTimeout: time.Duration(v.Int("engine_tcp_user_timeout_seconds")) * time.Second,
		Offline:        v.Str("mode") == "offline",
	}
	// Under a write freeze the source database's properties include
	// default_transaction_read_only = on, which pgcopydb would copy to the
	// target (making its own restore, and later the applications, read-only):
	// Upwell copies the properties itself instead (D65).
	if _, frozen := m.Flags.Freeze.dbPrior(d.SourceName); frozen {
		spec.SkipDBProperties = true
	}
	if o.testHooks.ExtraEngineArgs != nil {
		spec.ExtraArgs = o.testHooks.ExtraEngineArgs(d.SourceName)
	}
	spec.ClientBinDir = o.clientBinDir(ctx, src.WithDB(d.SourceName))
	// D121: grants a platform changed on extension objects are left out of
	// the restore and applied after the copy, where the target allows.
	if c, err := pg.Connect(ctx, src.WithDB(d.SourceName), 30*time.Second); err == nil {
		if acls, err := pgpack.ExtensionACLsOf(ctx, c); err == nil {
			for _, n := range acls.SkipNames {
				spec.SkipItems = append(spec.SkipItems, "name "+n)
			}
		} else {
			o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "reading the grants on extension objects: %v", err)
		}
		c.Close(ctx)
	}
	return spec, nil
}

// clientBinDir is the configured pg_bin_dir, else the client tools of the
// source's own major version (D120). Empty when neither can be found: the
// engine then uses the PATH, and preflight has already said so.
func (o *Orchestrator) clientBinDir(ctx context.Context, src pg.Conn) string {
	if o.cfg.Engine.PgBinDir != "" {
		return o.cfg.Engine.PgBinDir
	}
	c, err := pg.Connect(ctx, src, 30*time.Second)
	if err != nil {
		return ""
	}
	defer c.Close(ctx)
	var ver int
	if pg.QueryRow(ctx, c, `SELECT current_setting('server_version_num')::int`).Scan(&ver) != nil {
		return ""
	}
	dir, _, _ := pgpack.ClientDirFor(ver / 10000)
	return dir
}

func (o *Orchestrator) mustIncluded(ctx context.Context, migID string) []Database {
	dbs, _ := o.ListDatabases(ctx, migID)
	return included(dbs)
}

// launch prepares and starts a database's first attempt (or a restart from zero).
func (o *Orchestrator) launch(ctx context.Context, m Migration, d Database) error {
	done := o.intent(ctx, "", "launch", d.ID, map[string]any{"database": d.SourceName})
	o.setDB(ctx, d.ID, map[string]any{"state": DPreparing, "last_error": nil, "error_class": nil, "next_retry_at": nil, "base_copy_done": 0})
	o.Event(ctx, m.ID, d.SourceName, "db_state", "info", "Preparing "+d.SourceName, nil)
	spec, err := o.dbSpec(ctx, m, d)
	if err != nil {
		done("failed: " + err.Error())
		return o.dbFailed(ctx, m, d, engine.FailPermanent, err.Error())
	}
	// A restart from zero: the reset keeps the target's own objects, so the
	// earlier attempt's other objects (types, functions, the publication
	// pgcopydb copies from the source) may still be there.
	// O9: an unreadable attempt count must not pass for a first attempt.
	var attempts int
	if err := o.st.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(number),0) FROM attempts WHERE database_id=?`, d.ID).Scan(&attempts); err != nil {
		o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "could not read earlier attempts (%v); the target's earlier objects are dropped if they exist", err)
		attempts = 1
	}
	spec.DropIfExists = attempts > 0
	v := o.Settings(ctx, m)
	src, dst := spec.SourceConn, spec.TargetConn
	// Roles once per migration, best effort.
	if v.Bool("copy_roles") && !m.Flags.RolesCopied {
		if msg, err := o.eng.CopyRoles(ctx, src, dst, filepath.Join(o.cfg.RunsDir(), m.ShortID+"-roles")); err != nil {
			o.Event(ctx, m.ID, "", "roles", "warning", "Roles were not copied: "+trimErr(err)+". Create the application roles on the target before switching applications.", nil)
		} else {
			o.Event(ctx, m.ID, "", "roles", "info", msg, nil)
		}
		o.updateFlags(ctx, m.ID, func(f *Flags) { f.RolesCopied = true })
	}
	createdFrom := ""
	if v.Bool("create_target_databases") {
		tdb, err := pgpack.EnsureTargetDB(ctx, src, dst, d.SourceName, d.TargetName)
		if err != nil {
			done("failed: " + err.Error())
			return o.dbFailed(ctx, m, d, engine.FailPermanent, err.Error())
		}
		if tdb.Created {
			createdFrom = tdb.Template
			o.Event(ctx, m.ID, d.SourceName, "target_db", "info", fmt.Sprintf("Created target database %s from %s with %s", d.TargetName, tdb.Template, tdb.Got),
				map[string]any{"template": tdb.Template, "wanted": tdb.Wanted, "got": tdb.Got})
		}
		if tdb.Fallback != "" {
			// Never silent (D53): text may sort and compare differently on the
			// target, so text indexes may need a REINDEX and ORDER BY results
			// can change after the switch.
			o.Event(ctx, m.ID, d.SourceName, "collation_fallback", "warning", fmt.Sprintf("%s: the target database does not match the source's %s: %s; it was created with %s. Text may sort and compare differently on the target: review ORDER BY results and reindex text indexes after cutover, or recreate the target database with a matching collation and restart from zero.",
				d.SourceName, tdb.Wanted, tdb.Fallback, tdb.Got), map[string]any{"wanted": tdb.Wanted, "got": tdb.Got, "reason": tdb.Fallback})
		}
	}
	// Extensions first: tables may use their types, functions and operators.
	exts, err := pgpack.EnsureExtensions(ctx, src.WithDB(d.SourceName), dst.WithDB(d.TargetName))
	var unavailable *pgpack.ErrExtensionsUnavailable
	switch {
	case errors.As(err, &unavailable):
		// Checked at every launch: the source can gain an extension after
		// preflight (D76). Without it the copy would fail inside pg_restore,
		// or leave the extension out without a word.
		done("failed: extensions not available on the target")
		return o.dbFailed(ctx, m, d, engine.FailPermanent, "Source database "+d.SourceName+" has extensions that are not available on the target: "+strings.Join(unavailable.Names, ", ")+
			". Upwell did not start the engine. Have them enabled on the target cluster, or drop them from the source database if nothing uses them, then restart it from zero.")
	case err != nil:
		done("failed: " + err.Error())
		return o.dbFailed(ctx, m, d, engine.FailPermanent, err.Error())
	}
	if len(exts.Created) > 0 {
		o.Event(ctx, m.ID, d.SourceName, "extensions", "info", "Created extensions on the target: "+strings.Join(exts.Created, ", "), nil)
	}
	for _, x := range exts.LeftOut {
		o.Event(ctx, m.ID, d.SourceName, "extensions", "warning", fmt.Sprintf("Extension %s (%s) is the source provider's own and was left out of the copy, with its schema %s and the grants on it; the target's platform provides its own management functions.", x.Name, x.What, x.Schema),
			map[string]any{"extension": x.Name, "schema": x.Schema})
	}
	spec.ExcludeSchemas = exts.ExcludeSchemas
	// D122: the database's object selection, resolved against the source
	// as it is now (objects created since it was chosen follow the rule).
	if d.Selection.Mode != pgpack.SelectAll || len(d.Selection.Objects) > 0 {
		sel, err := o.resolveSelection(ctx, src, d, exts.ExcludeSchemas)
		if err != nil {
			done("failed: " + err.Error())
			return o.dbFailed(ctx, m, d, engine.FailTransient, "resolving the object selection: "+err.Error())
		}
		if len(sel.Problems) > 0 {
			done("failed: object selection")
			return o.dbFailed(ctx, m, d, engine.FailPermanent, "The object selection for "+d.SourceName+" cannot be migrated as chosen: "+strings.Join(sel.Problems, "; ")+
				". Upwell did not start the engine. Change the selection, then restart it from zero.")
		}
		if ver, verr := o.eng.Version(ctx); sel.FiltersINI != "" && (verr != nil || !pgpack.EngineFiltersChanges(ver)) {
			done("failed: engine build")
			return o.dbFailed(ctx, m, d, engine.FailPermanent, "The object selection for "+d.SourceName+" leaves tables out, and pgcopydb "+ver+" would still apply their changes on the target. Run install.sh again to build pgcopydb "+pgpack.EngineBuildRequired+", then restart it from zero.")
		}
		spec.Filters = sel.FiltersINI
		spec.SkipItems = append(spec.SkipItems, sel.SkipItems...)
		o.Event(ctx, m.ID, d.SourceName, "selection", "info", fmt.Sprintf("%s: %d objects left out of the migration by its object selection", d.SourceName, len(sel.Skipped)),
			map[string]any{"skipped": sel.Skipped, "mode": d.Selection.Mode})
	}
	// D146: an extension's configuration tables (pg_cron's cron.job and its
	// run history) change on the source while the migration runs. They are
	// not the customer's tables and belong on the target to the user who
	// created the extension, so applying their changes failed the database
	// ("permission denied for table job_run_details"). The engine leaves
	// their changes out through its filters.
	if !spec.Offline {
		if ver, verr := o.eng.Version(ctx); verr == nil && pgpack.EngineFiltersChanges(ver) {
			xt, err := extensionConfigTables(ctx, src.WithDB(d.SourceName))
			if err != nil {
				done("failed: " + err.Error())
				return o.dbFailed(ctx, m, d, engine.FailTransient, "listing the extensions' configuration tables: "+err.Error())
			}
			if f := pgpack.ExcludeTables(spec.Filters, xt); f != spec.Filters {
				spec.Filters = f
				o.Event(ctx, m.ID, d.SourceName, "selection", "info", fmt.Sprintf("%s: changes to the extensions' own tables are not applied on the target: %s", d.SourceName, strings.Join(xt, ", ")),
					map[string]any{"tables": xt})
			}
		}
	}
	// D88: the clusters' addresses may have changed since preflight.
	if _, _, err := o.SyncFirewall(ctx); err != nil {
		o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "cluster firewall list: %v", err)
	}
	// Streaming only: an offline copy applies no changes (pgcopydb sets
	// session_replication_role only in its apply), needs no heartbeat and
	// decodes nothing (D65).
	if !spec.Offline {
		// The data-safety gate starts here: re-check the apply privileges inside the
		// database the engine will apply into (function grants are per database).
		if tc, err := pg.Connect(ctx, dst.WithDB(d.TargetName), 30*time.Second); err != nil {
			done("failed: " + err.Error())
			return o.dbFailed(ctx, m, d, engine.FailPermanent, "Upwell could not connect to target database "+d.TargetName+" to confirm the apply privileges, so it did not start the engine (finding F2): "+err.Error()+". Nothing was copied; restart it from zero once the target is reachable.")
		} else {
			ver, verr := pg.ServerVersionNum(ctx, tc)
			ap, err := pgpack.TargetApplyPrivileges(ctx, tc, ver)
			tc.Close(ctx)
			if err = firstErr(verr, err); err != nil {
				done("failed: apply privileges not confirmed")
				return o.dbFailed(ctx, m, d, engine.FailPermanent, "Upwell could not confirm the apply privileges on target database "+d.TargetName+" ("+err.Error()+"), so it did not start the engine (finding F2). Nothing was copied; restart it from zero.")
			}
			if !ap.OK {
				done("failed: apply privileges")
				why := ""
				if createdFrom == "template0" {
					// E7: preflight checked the maintenance database, where the
					// grants exist; function grants are per database and template0
					// never has them.
					why = " Upwell created this database from template0, because the source's encoding or locale differs from the target's template1, so the grants run in template1 did not reach it; preflight checked the maintenance database, where they exist."
				}
				// D142: the grant itself, for this database, not a pointer to
				// preflight's evidence.
				grant := pgpack.OriginGrantSQL(dst.User)
				if ap.SetSRR != nil && !*ap.SetSRR {
					grant += " GRANT SET ON PARAMETER session_replication_role TO " + pg.QuoteIdent(dst.User) + ";"
				}
				return o.dbFailed(ctx, m, d, engine.FailPermanent, "On target database "+d.TargetName+" the user cannot "+strings.Join(ap.Missing, " or ")+
					". pgcopydb would apply no changes and still report success (finding F2), so Upwell will not start it."+why+" Have the platform run, as a superuser, in database "+d.TargetName+": "+grant+
					" Then restart it from zero: the reset keeps a database that has its own grants (D142).")
			}
		}
		// D84: the engine may have been swapped since preflight.
		if ver, err := o.eng.Version(ctx); err == nil && !pgpack.EngineCommitOrderFixed(ver) {
			done("failed: engine build")
			return o.dbFailed(ctx, m, d, engine.FailPermanent, "pgcopydb "+ver+" loses transactions that overlap another one (D84), so Upwell did not start it for an online migration. Run install.sh again to build pgcopydb "+pgpack.EngineBuildRequired+", then restart it from zero.")
		}
		// D83: checked at every launch, as preflight may predate a write
		// freeze (another migration's, kept after its GO). pgcopydb would fail
		// creating its publication ("cannot execute CREATE PUBLICATION in a
		// read-only transaction") after the target's schema was reset.
		if sc, err := pg.Connect(ctx, src.WithDB(d.SourceName), 30*time.Second); err == nil {
			why, rerr := pgpack.SourceReadOnly(ctx, sc)
			sc.Close(ctx)
			if rerr == nil && why != "" {
				done("failed: source read-only")
				return o.dbFailed(ctx, m, d, engine.FailPermanent, "Source database "+d.SourceName+" refuses writes: "+why+
					". The engine cannot create its publication and replication slot there, so Upwell did not start it. If a write freeze is still applied (this migration's or an earlier one's), undo it from that migration's cutover console; otherwise run ALTER DATABASE "+pg.QuoteIdent(d.SourceName)+
					" RESET default_transaction_read_only on the source. Then restart it from zero.")
			}
		}
		if v.Bool("heartbeat") {
			if err := pgpack.EnsureHeartbeat(ctx, src.WithDB(d.SourceName)); err != nil {
				done("failed: " + err.Error())
				return o.dbFailed(ctx, m, d, engine.FailPermanent, "creating the heartbeat table: "+err.Error())
			}
		}
		// Decoding plugin.
		if conn, err := pg.Connect(ctx, src.WithDB(d.SourceName), 30*time.Second); err == nil {
			choice, err := pgpack.ChoosePlugin(ctx, conn, v.Str("decoding_plugin"))
			conn.Close(ctx)
			if err == nil {
				if !choice.OK {
					done("failed: plugin")
					return o.dbFailed(ctx, m, d, engine.FailPermanent, "pgoutput is forced but cannot work: "+strings.Join(choice.Reasons, "; "))
				}
				spec.Plugin = choice.Plugin
				if choice.Plugin == "pgoutput" && v.Str("decoding_plugin") == "auto" {
					spec.Plugin = "" // engine default
				}
				o.setDB(ctx, d.ID, map[string]any{"plugin": choice.Plugin})
				if len(choice.Reasons) > 0 {
					o.Event(ctx, m.ID, d.SourceName, "plugin", "warning", d.SourceName+" uses test_decoding: "+strings.Join(choice.Reasons, "; "), nil)
				}
			}
		}
	}
	if spec.SkipDBProperties {
		set, skipped, err := pgpack.CopyDBProperties(ctx, src.WithDB(d.SourceName), dst.WithDB(d.TargetName))
		if err != nil {
			done("failed: " + err.Error())
			return o.dbFailed(ctx, m, d, engine.FailPermanent, "copying the database properties during the write freeze: "+err.Error())
		}
		o.Event(ctx, m.ID, d.SourceName, "db_properties", "info", fmt.Sprintf("Copied %d database propert(ies) to %s without the write freeze's default_transaction_read_only", len(set), d.TargetName), map[string]any{"set": set, "skipped": skipped})
		if len(skipped) > 0 {
			o.Event(ctx, m.ID, d.SourceName, "db_properties", "warning", "Not copied to the target (set them by hand if needed): "+strings.Join(skipped, "; "), nil)
		}
	}
	if spec.SplitLarger == "auto" {
		// Same-table parallel copy for large tables (D78): a single COPY of a
		// large table runs for hours and is lost whole if its connection
		// closes, since a base copy cannot resume.
		spec.SplitLarger = ""
		if c, err := pg.Connect(ctx, src.WithDB(d.SourceName), 30*time.Second); err == nil {
			var largest int64
			var name string
			if pg.QueryRow(ctx, c, `SELECT COALESCE(max(pg_table_size(c.oid)), 0), COALESCE((array_agg(format('%I.%I', n.nspname, c.relname) ORDER BY pg_table_size(c.oid) DESC))[1], '')
				FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE c.relkind = 'r' AND n.nspname NOT IN ('pg_catalog','information_schema','upwell') AND n.nspname NOT LIKE 'pg_toast%'`).Scan(&largest, &name) == nil {
				if spec.SplitLarger = settings.AutoSplit(largest, spec.TableJobs); spec.SplitLarger != "" {
					o.Event(ctx, m.ID, d.SourceName, "split_tables", "info", fmt.Sprintf("Tables larger than %s are copied in parts by up to %d workers at once (the largest, %s, is %s)", spec.SplitLarger, spec.TableJobs, name, humanSize(largest)),
						map[string]any{"split_tables_larger_than": spec.SplitLarger, "largest": largest, "table": name})
				}
			}
			c.Close(ctx)
		}
	}
	// D141: a fresh start begins from an empty run directory, whatever an
	// earlier attempt or reset left (or could not remove).
	if err := o.clearRunState(ctx, m, d); err != nil {
		done("failed: " + err.Error())
		return o.dbFailed(ctx, m, d, engine.FailPermanent, "Upwell did not start the engine, because the previous attempt's files could not be cleared: "+err.Error()+". Remove that directory on the droplet, then restart it from zero.")
	}
	plan, err := o.eng.Plan(spec, false)
	if err != nil {
		done("failed: " + err.Error())
		return o.dbFailed(ctx, m, d, engine.FailPermanent, err.Error())
	}
	if err := o.startAttempt(ctx, m, d, spec, plan, "start"); err != nil {
		done("failed: " + err.Error())
		return o.dbFailed(ctx, m, d, engine.FailTransient, err.Error())
	}
	o.setDB(ctx, d.ID, map[string]any{"state": DBaseCopy, "in_sync_since": nil})
	o.Event(ctx, m.ID, d.SourceName, "db_state", "info", "Base copy started for "+d.SourceName, map[string]any{"unit": plan.Unit})
	done("started " + plan.Unit)
	return nil
}

// clearRunState removes everything a database's earlier attempts left on the
// runner (D141, Anco failure 19): the whole run directory (pgcopydb's work
// directory with its change files, catalogs and sentinel, the password,
// environment, filter and log files), the runner's own unit state (pid and
// exit files), the log reader's position (D119) and what was measured in
// memory. It refuses while the unit still runs, and checks that the run
// directory is gone: a fresh start never runs beside the previous one's data.
func (o *Orchestrator) clearRunState(ctx context.Context, m Migration, d Database) error {
	if st, err := o.run.Status(ctx, d.Instance); err != nil {
		return fmt.Errorf("could not confirm that unit %s is stopped: %w", o.run.UnitName(d.Instance), err)
	} else if st.Active {
		return fmt.Errorf("unit %s is still running", o.run.UnitName(d.Instance))
	}
	run := filepath.Join(o.cfg.RunsDir(), d.Instance)
	rmErr := os.RemoveAll(run)
	_ = o.run.Forget(ctx, d.Instance)
	o.forgetRunLog(m.ID, d.SourceName, filepath.Join(run, "engine.log"))
	o.metrics.forgetDB(m.ID, d)
	o.alerts.forgetDB(d.ID)
	if _, err := os.Lstat(run); os.IsNotExist(err) {
		return nil
	} else if rmErr == nil {
		rmErr = errors.New("it still exists")
		if err != nil {
			rmErr = err
		}
	}
	return fmt.Errorf("removing %s: %w", run, rmErr)
}

func trimErr(err error) string {
	s := err.Error()
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func (o *Orchestrator) startAttempt(ctx context.Context, m Migration, d Database, spec engine.DatabaseSpec, plan engine.RunPlan, kind string) error {
	// O1: a unit whose state cannot be read may be running.
	if st, err := o.run.Status(ctx, d.Instance); err != nil {
		return fmt.Errorf("could not confirm that unit %s is stopped: %w", plan.Unit, err)
	} else if st.Active {
		return fmt.Errorf("unit %s is still running", plan.Unit)
	}
	// D89: a previous attempt's session still open on the target (its
	// connection stalled) keeps the replication origin; the new apply would
	// fail on it at every resume.
	if tc, err := pg.Connect(ctx, spec.TargetConn.WithDB(d.TargetName), 30*time.Second); err == nil {
		ended, err := pgpack.EndStaleEngineSessions(ctx, tc)
		tc.Close(ctx)
		if err != nil {
			o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "looking for the previous engine's sessions on the target: %v", err)
		}
		if len(ended) > 0 {
			o.Event(ctx, m.ID, d.SourceName, "stale_sessions", "warning", fmt.Sprintf("%s: ended %d session(s) a previous engine left open on the target, which would keep its replication origin busy: %s", d.SourceName, len(ended), strings.Join(ended, "; ")), map[string]any{"sessions": ended})
		}
	}
	// D108: behind a pooler the apply's server session outlives the engine
	// and keeps the replication origin without its application name.
	if d.OriginName != "" {
		did, err := pg.ReleaseOrigin(ctx, spec.TargetConn.WithDB(d.TargetName), d.OriginName)
		if err != nil {
			o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "releasing replication origin %s on the target: %v", d.OriginName, err)
		}
		if len(did) > 0 {
			o.Event(ctx, m.ID, d.SourceName, "origin_released", "warning", fmt.Sprintf("%s: the replication origin %s was still held on the target, probably by a server session a connection pooler kept from the previous engine; Upwell %s", d.SourceName, d.OriginName, strings.Join(did, "; ")), map[string]any{"steps": did})
		}
	}
	// D112: a copy that finished under an older engine left its publication,
	// and the default replica identity, on the target.
	if d.BaseCopyDone {
		o.tidyTarget(ctx, m, d, spec)
	}
	if o.testHooks.BeforeEngineStart != nil && !plan.Resume {
		o.testHooks.BeforeEngineStart(d, plan.RunDir)
	}
	if err := os.MkdirAll(plan.RunDir, 0o750); err != nil {
		return err
	}
	var n int
	o.st.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(number),0)+1 FROM attempts WHERE database_id=?`, d.ID).Scan(&n)
	var off int64
	if fi, err := os.Stat(plan.LogFile); err == nil {
		off = fi.Size()
	}
	attemptID := store.NewID()
	o.st.DB.ExecContext(ctx, `INSERT INTO attempts(id,database_id,number,kind,unit_name,command,started_at,log_offset) VALUES (?,?,?,?,?,?,?,?)`,
		attemptID, d.ID, n, kind, plan.Unit, plan.Display, store.Now(), off)
	o.logf("debug", "orchestrator", m.ID, d.SourceName, "", "launching attempt %d: %s", n, plan.Display)
	if err := o.eng.Start(ctx, plan, spec); err != nil {
		o.st.DB.ExecContext(ctx, `UPDATE attempts SET ended_at=?, end_reason=? WHERE id=?`, store.Now(), "failed to start: "+err.Error(), attemptID)
		return err
	}
	o.tails.attach(m.ID, d.SourceName, plan.LogFile, n)
	return nil
}

func (o *Orchestrator) endAttempt(ctx context.Context, d Database, exit *int, reason string) {
	var code any
	if exit != nil {
		code = *exit
	}
	o.st.DB.ExecContext(ctx, `UPDATE attempts SET ended_at=?, exit_code=?, end_reason=? WHERE database_id=? AND ended_at IS NULL`, store.Now(), code, reason, d.ID)
}

// resumeDB relaunches a database whose base copy finished, after confirming
// the old unit is gone and the slot is released.
func (o *Orchestrator) resumeDB(ctx context.Context, m Migration, d Database, why string) error {
	if !d.BaseCopyDone {
		return uerr("resume_unsafe", "Resuming during the base copy cannot guarantee a consistent copy.", "Restart this database from zero instead.")
	}
	done := o.intent(ctx, "", "resume", d.ID, map[string]any{"database": d.SourceName, "why": why})
	spec, err := o.dbSpec(ctx, m, d)
	if err != nil {
		done("failed: " + err.Error())
		return err
	}
	plan, err := o.eng.Plan(spec, true)
	if err != nil {
		done("failed: " + err.Error())
		return err
	}
	if st, serr := o.run.Status(ctx, d.Instance); serr != nil || st.Active {
		if _, err := o.eng.Stop(ctx, plan, spec); err != nil {
			done("failed: " + err.Error())
			return err
		}
	}
	if _, _, err := o.eng.ReleaseSlot(ctx, spec); err != nil {
		done("failed: " + err.Error())
		return err
	}
	// Part 1, scenario 6: after a source failover the new primary has no
	// slot (before PostgreSQL 17 slots do not survive it), and a slot can
	// lose its WAL. Changes since the last apply are then gone for good: the
	// database must restart from zero, never resume. A check that cannot run
	// does not launch either.
	if gone, why, err := slotGone(ctx, spec.SourceConn.WithDB(d.SourceName), spec.SlotName); err != nil {
		done("failed: " + err.Error())
		return fmt.Errorf("checking the replication slot %s before resuming: %w", spec.SlotName, err)
	} else if gone {
		o.setDB(ctx, d.ID, map[string]any{"state": DRestartRequired, "error_class": engine.FailSlotLost, "next_retry_at": nil,
			"last_error": "The replication slot " + spec.SlotName + " " + why + " on the source, so the changes made since the last apply cannot be streamed: restart this database from zero."})
		o.Event(ctx, m.ID, d.SourceName, "slot_lost", "critical", d.SourceName+": the replication slot "+why+" (a source failover, or it was dropped or invalidated), so this database must restart from zero. Upwell never does this automatically.", map[string]any{"slot": spec.SlotName})
		done("slot " + why)
		return uerr("slot_lost", "The replication slot "+spec.SlotName+" "+why+" on the source.", "Restart this database from zero.")
	}
	if err := o.diskOK(ctx); err != nil {
		done("failed: " + err.Error())
		return err
	}
	if err := o.startAttempt(ctx, m, d, spec, plan, "resume"); err != nil {
		done("failed: " + err.Error())
		return err
	}
	// A database with an end position is mid-cutover: it resumes draining
	// (afterExit stores stopped, so its earlier state is not a guide).
	state := DCatchUp
	if d.EndPos != "" {
		state = DDraining
	}
	o.setDB(ctx, d.ID, map[string]any{"state": state, "next_retry_at": nil, "last_error": nil, "error_class": nil})
	o.Event(ctx, m.ID, d.SourceName, "resume", "info", fmt.Sprintf("Resumed %s (%s)", d.SourceName, why), nil)
	done("resumed")
	return nil
}

// slotGone reports whether the slot no longer exists or has lost its WAL.
func slotGone(ctx context.Context, c pg.Conn, slot string) (bool, string, error) {
	conn, err := pg.Connect(ctx, c, 30*time.Second)
	if err != nil {
		return false, "", err
	}
	defer conn.Close(ctx)
	var status *string
	err = pg.QueryRow(ctx, conn, `SELECT wal_status FROM pg_replication_slots WHERE slot_name = $1`, slot).Scan(&status)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return true, "no longer exists", nil
	case err != nil:
		return false, "", err
	case status != nil && *status == "lost":
		return true, "has lost the WAL it needs (wal_status lost)", nil
	}
	return false, "", nil
}

// diskOK checks the work volume before a relaunch.
func (o *Orchestrator) diskOK(ctx context.Context) error {
	pct, _, err := diskUsage(o.cfg.DataDir)
	if err != nil {
		return nil
	}
	limit := float64(o.globalSettings(ctx).Int("disk_guard_stop_pct"))
	if limit == 0 {
		limit = 95
	}
	if pct >= limit {
		return fmt.Errorf("the work volume is %.0f%% full, at or above the %.0f%% guard", pct, limit)
	}
	return nil
}

// stopUnit stops one database's unit and waits for its slot.
func (o *Orchestrator) stopUnit(ctx context.Context, m Migration, d Database) (engine.StopResult, error) {
	spec, err := o.dbSpec(ctx, m, d)
	if err != nil {
		return engine.StopResult{}, err
	}
	plan, perr := o.eng.Plan(spec, d.BaseCopyDone)
	if perr != nil {
		// Stopping needs only the unit: never stop "no unit" because the full
		// engine command could not be prepared (D55).
		o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "engine command could not be prepared (%v); stopping the unit by name", perr)
		plan = engine.RunPlan{Instance: spec.Instance, Unit: o.run.UnitName(spec.Instance)}
	}
	res, err := o.eng.Stop(ctx, plan, spec)
	if err == nil {
		o.logf("info", "orchestrator", m.ID, d.SourceName, "", "unit stopped in %s; slot released after %s (walsender terminated: %v)", res.Duration.Round(time.Millisecond), res.SlotReleaseWaited.Round(time.Millisecond), res.WalsenderKilled)
	}
	return res, err
}

// mustStop stops a unit the supervisor decided to stop and logs a failure:
// a unit that keeps running after such a decision needs an operator.
func (o *Orchestrator) mustStop(ctx context.Context, m Migration, d Database, why string) {
	if _, err := o.stopUnit(ctx, m, d); err != nil {
		o.logf("error", "orchestrator", m.ID, d.SourceName, "", "stopping %s (%s) failed: %v", d.SourceName, why, err)
		o.Event(ctx, m.ID, d.SourceName, "stop_failed", "critical", fmt.Sprintf("Upwell could not stop the engine of %s (%s): %v", d.SourceName, why, err), nil)
	}
}

// StopDatabase stops one database; slot and state are kept.
func (o *Orchestrator) StopDatabase(ctx context.Context, a audit.Actor, id, db string) (Database, error) {
	unlock := o.lock(id)
	defer unlock()
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return Database{}, err
	}
	d, err := o.GetDatabase(ctx, m.ID, db)
	if err != nil {
		return d, err
	}
	if !activeDB[d.State] && !(d.State == DStopped && d.NextRetryAt != nil) {
		return d, uerr("not_running", d.SourceName+" is not running.", "")
	}
	if m.Flags.Cutover != nil && m.Flags.Cutover.EndedAt == 0 {
		return d, uerr("cutover_running", "A cutover is in progress.", "Abort the cutover first.")
	}
	done := o.intent(ctx, "", "stop", d.ID, nil)
	if _, err := o.stopUnit(ctx, m, d); err != nil {
		done("failed: " + err.Error())
		return d, err
	}
	o.endAttempt(ctx, d, nil, "stopped by "+a.Username)
	o.setDB(ctx, d.ID, map[string]any{"state": DStopped, "next_retry_at": nil})
	done("stopped")
	o.audit.Append(ctx, a, "database.stop", m.ID, map[string]any{"database": d.SourceName, "state": d.State}, map[string]any{"state": DStopped})
	o.Event(ctx, m.ID, d.SourceName, "db_state", "warning", d.SourceName+" stopped by "+a.Username, nil)
	o.refreshState(ctx, m.ID)
	return o.GetDatabase(ctx, m.ID, d.ID)
}

// ResumeDatabase resumes one stopped or failed database (CDC phase only).
func (o *Orchestrator) ResumeDatabase(ctx context.Context, a audit.Actor, id, db string) (Database, error) {
	unlock := o.lock(id)
	defer unlock()
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return Database{}, err
	}
	d, err := o.GetDatabase(ctx, m.ID, db)
	if err != nil {
		return d, err
	}
	if m.Flags.AppsSwitched {
		return d, uerr("apps_switched", appsSwitchedMsg, "")
	}
	if m.Flags.Aborted || m.Flags.CleanedUp || m.Flags.CleanupRunning {
		return d, uerr("aborted", "The migration is aborted or being cleaned up.", "")
	}
	if activeDB[d.State] {
		return d, uerr("running", d.SourceName+" is already running.", "")
	}
	if d.State == DRestartRequired || !d.BaseCopyDone {
		return d, uerr("resume_unsafe", d.SourceName+" cannot resume: its base copy did not finish, or its slot was lost.", "Restart it from zero.")
	}
	if err := o.resumeDB(ctx, m, d, "resumed by "+a.Username); err != nil {
		return d, err
	}
	// Resuming one database un-pauses the migration only when nothing else is
	// left paused; otherwise pending databases would launch unasked.
	if dbs, err := o.ListDatabases(ctx, m.ID); err == nil {
		still := false
		for _, x := range included(dbs) {
			if x.ID != d.ID && (x.State == DStopped || x.State == DPending) {
				still = true
			}
		}
		if !still {
			o.updateFlags(ctx, m.ID, func(f *Flags) { f.Paused = false })
		}
	}
	o.audit.Append(ctx, a, "database.resume", m.ID, map[string]any{"database": d.SourceName, "state": d.State}, nil)
	o.refreshState(ctx, m.ID)
	return o.GetDatabase(ctx, m.ID, d.ID)
}

// ExcludeDatabase takes one database out of a migration at any point before
// its verdict (D143, R6.1, Anco failure 15): its engine stops, its slot,
// publication and origin are dropped, its runner-side state is removed, and
// the target database is left as it is. Excluded, it is no longer included,
// so the readiness gate, the cutover, verification, alerts, clean up and the
// report go on with the others. The operator types the name.
func (o *Orchestrator) ExcludeDatabase(ctx context.Context, a audit.Actor, id, db, confirm string) (Database, error) {
	unlock := o.lock(id)
	defer unlock()
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return Database{}, err
	}
	d, err := o.GetDatabase(ctx, m.ID, db)
	if err != nil {
		return d, err
	}
	switch {
	case confirm != d.SourceName:
		return d, uerr("confirm", "Type the database name to confirm excluding it from this migration.", "")
	case !d.Include:
		return d, uerr("excluded", d.SourceName+" is not part of this migration.", "")
	case m.Flags.CleanedUp || m.Flags.CleanupRunning:
		return d, uerr("cleaned", "The migration is cleaned up or being cleaned up.", "")
	case m.Flags.Verdict == "GO":
		return d, uerr("completed", "The migration has its GO verdict; its databases are migrated.", "")
	case m.Flags.Cutover != nil && m.Flags.Cutover.EndedAt == 0:
		return d, uerr("cutover_running", "A cutover is in progress.", "Abort the cutover first, then exclude the database.")
	}
	if _, frozen := m.Flags.Freeze.dbPrior(d.SourceName); frozen {
		return d, uerr("frozen", "The source database "+d.SourceName+" is under the write freeze.", "Undo the write freeze from the cutover console first.")
	}
	done := o.intent(ctx, "", "exclude", d.ID, map[string]any{"database": d.SourceName})
	var did []string
	if m.Flags.Started {
		spec, err := o.dbSpec(ctx, m, d)
		if err != nil {
			done("failed: " + err.Error())
			return d, err
		}
		// The engine's cleanup stops the unit first; the target database
		// keeps everything copied so far (only the origin, a cluster-wide
		// catalog, is dropped there).
		if did, err = o.eng.Cleanup(ctx, spec, engine.CleanupOptions{DropHeartbeat: true, RemoveWorkDir: true, KeepTarget: true}); err != nil {
			done("failed: " + err.Error())
			return d, fmt.Errorf("excluding %s: %w", d.SourceName, err)
		}
		o.endAttempt(ctx, d, nil, "excluded by "+a.Username)
		if err := o.clearRunState(ctx, m, d); err != nil {
			done("failed: " + err.Error())
			return d, fmt.Errorf("excluding %s: %w", d.SourceName, err)
		}
	}
	// Back to a database that is not included, as if never selected (not a
	// skip reason, which would forbid including it again after Run again).
	why := "Excluded from this migration by " + a.Username
	o.setDB(ctx, d.ID, map[string]any{"include": 0, "state": DPending, "base_copy_done": 0, "last_error": why + "; its target database was left as it is.", "error_class": nil, "next_retry_at": nil, "retry_count": 0,
		"hb_before_lsn": nil, "hb_token": nil, "endpos": nil, "origin_lsn": nil, "verdict": nil, "in_sync_since": nil, "replay_lsn": nil, "write_lsn": nil, "drained": 0, "auto_restarts": 0, "writes_baseline": nil, "backlog_bytes": nil})
	// Its alerts end with it: the alerts evaluate included databases only.
	o.st.DB.ExecContext(ctx, `UPDATE alerts SET state='resolved', resolved_at=? WHERE migration_id=? AND scope=? AND state<>'resolved'`, store.Now(), m.ID, d.SourceName)
	done("excluded")
	o.audit.Append(ctx, a, "database.exclude", m.ID, map[string]any{"database": d.SourceName, "state": d.State, "include": true}, map[string]any{"include": false, "cleanup": did})
	o.Event(ctx, m.ID, d.SourceName, "excluded", "warning", fmt.Sprintf("%s: %s. Its engine, replication slot, publication and origin were removed (%s); target database %s was left as it is.", d.SourceName, why, strings.Join(did, "; "), d.TargetName), map[string]any{"cleanup": did})
	o.refreshState(ctx, m.ID)
	go o.Tick(context.Background())
	return o.GetDatabase(ctx, m.ID, d.ID)
}

// RestartDatabase restarts one database from zero: stop, drop the slot,
// publication and origin, reset the target database, wipe the work
// directory, and start a fresh attempt. The operator types the name.
func (o *Orchestrator) RestartDatabase(ctx context.Context, a audit.Actor, id, db, confirm string) (Database, error) {
	unlock := o.lock(id)
	defer unlock()
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return Database{}, err
	}
	d, err := o.GetDatabase(ctx, m.ID, db)
	if err != nil {
		return d, err
	}
	if m.Flags.AppsSwitched {
		return d, uerr("apps_switched", appsSwitchedMsg, "")
	}
	if confirm != d.SourceName {
		return d, uerr("confirm", "Type the database name to confirm restarting it from zero.", "")
	}
	if m.Flags.Cutover != nil && m.Flags.Cutover.EndedAt == 0 {
		return d, uerr("cutover_running", "A cutover is in progress.", "")
	}
	if !m.Flags.Started || m.Flags.Aborted || m.Flags.CleanedUp {
		return d, uerr("not_running", "The migration is not running.", "")
	}
	done := o.intent(ctx, "", "restart", d.ID, nil)
	spec, err := o.dbSpec(ctx, m, d)
	if err != nil {
		done("failed")
		return d, err
	}
	if _, err := o.eng.Cleanup(ctx, spec, engine.CleanupOptions{RemoveWorkDir: true}); err != nil {
		done("failed: " + err.Error())
		return d, err
	}
	o.endAttempt(ctx, d, nil, "restart from zero by "+a.Username)
	if err := o.clearRunState(ctx, m, d); err != nil {
		done("failed: " + err.Error())
		return d, err
	}
	if err := resetTargetDB(ctx, spec, d.Selection); err != nil {
		done("failed: " + err.Error())
		return d, err
	}
	o.setDB(ctx, d.ID, map[string]any{"state": DPending, "base_copy_done": 0, "last_error": nil, "error_class": nil, "next_retry_at": nil, "retry_count": 0,
		"hb_before_lsn": nil, "hb_token": nil, "endpos": nil, "origin_lsn": nil, "verdict": nil, "in_sync_since": nil, "replay_lsn": nil, "write_lsn": nil, "drained": 0, "auto_restarts": 0, "writes_baseline": nil})
	done("reset")
	o.audit.Append(ctx, a, "database.restart", m.ID, map[string]any{"database": d.SourceName, "state": d.State}, map[string]any{"state": DPending})
	o.Event(ctx, m.ID, d.SourceName, "restart", "warning", d.SourceName+" restarted from zero by "+a.Username, nil)
	o.updateFlags(ctx, m.ID, func(f *Flags) {
		if f.Verdict == "NO-GO" {
			f.Verdict = ""
			f.Cutover = nil
		}
	})
	o.refreshState(ctx, m.ID)
	go o.Tick(context.Background())
	return o.GetDatabase(ctx, m.ID, d.ID)
}

// resetTargetDB drops the migrated objects: the whole database when it holds
// only what came from the source and no grants of its own that the migration
// user could not give back (D142), else only the source's relations.
// A relation the object selection leaves out is not the migration's: the
// target's own table of that name is kept, and keeps the database (D122).
func resetTargetDB(ctx context.Context, spec engine.DatabaseSpec, sel pgpack.Selection) error {
	src, err := pg.Connect(ctx, spec.SourceConn.WithDB(spec.Source), time.Minute)
	if err != nil {
		return err
	}
	srcRels, err := pgpack.MigratedRelations(ctx, src, false)
	if err == nil && (sel.Mode != pgpack.SelectAll || len(sel.Objects) > 0) {
		var res pgpack.Resolved
		if res, err = pgpack.ResolveSelection(ctx, src, sel, nil); err == nil {
			kept := srcRels[:0]
			for _, r := range srcRels {
				if res.Scope.Keeps(r) {
					kept = append(kept, r)
				}
			}
			srcRels = kept
		} else {
			err = fmt.Errorf("resolving the object selection, so nothing was dropped: %w", err)
		}
	}
	src.Close(ctx)
	if err != nil {
		return fmt.Errorf("listing the source's relations: %w", err)
	}
	// No statement timeout: dropping a large table can take a while. A lock
	// timeout instead, so a lock that is never released names its holder.
	dst, err := pg.Connect(ctx, spec.TargetConn.WithDB(spec.Target), 0)
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") {
			return nil
		}
		return err
	}
	// The engine's server sessions outlive it: an index build or a COPY keeps
	// running on the target after pgcopydb dies and holds its locks, so the
	// drops below would wait behind it. End them first (they run as the same
	// user, so no extra privilege is needed).
	if _, err := endEngineSessions(ctx, dst); err != nil {
		dst.Close(ctx)
		return fmt.Errorf("ending the engine's leftover sessions on the target: %w", err)
	}
	if _, err := dst.Exec(ctx, `SET lock_timeout = '2min'`); err != nil {
		dst.Close(ctx)
		return err
	}
	// relkind first, so each object is dropped with the right command.
	dstRels, err := pgpack.MigratedRelations(ctx, dst, true)
	if err != nil {
		dst.Close(ctx)
		return fmt.Errorf("listing the target's relations: %w", err)
	}
	srcSet := map[string]bool{}
	for _, r := range srcRels {
		srcSet[r] = true
	}
	onlyOurs := true
	for _, kr := range dstRels {
		if _, r, _ := strings.Cut(kr, " "); !srcSet[r] {
			onlyOurs = false
		}
	}
	// D142 (Anco failure 16): the database's own grants on pg_catalog
	// functions (the platform's on the replication origin functions) would
	// go with it, and a new database has only what its template has. Keep
	// the database and drop what came from the source; the next launch's
	// restore drops and recreates the rest of the source's objects
	// (--drop-if-exists).
	lost, err := pgpack.GrantsLostWithDatabase(ctx, dst)
	if err != nil {
		dst.Close(ctx)
		return fmt.Errorf("reading the target database's own grants: %w", err)
	}
	// D152: never drop defaultdb or the database the connection opens.
	if !onlyOurs || len(lost) > 0 || !mayDropTargetDatabase(spec.Target, spec.TargetConn.DBName) {
		cmd := map[string]string{"r": "TABLE", "p": "TABLE", "f": "FOREIGN TABLE", "v": "VIEW", "m": "MATERIALIZED VIEW", "S": "SEQUENCE"}
		for _, kr := range dstRels {
			k, r, _ := strings.Cut(kr, " ")
			if !srcSet[r] {
				continue
			}
			if _, err := dst.Exec(ctx, `DROP `+cmd[k]+` IF EXISTS `+r+` CASCADE`); err != nil {
				holders := lockHolders(ctx, spec, r)
				dst.Close(ctx)
				if holders != "" {
					return fmt.Errorf("dropping %s on the target: %w; the lock is held by %s", r, err, holders)
				}
				return fmt.Errorf("dropping %s on the target: %w", r, err)
			}
		}
		if _, err := dst.Exec(ctx, `DROP SCHEMA IF EXISTS upwell CASCADE`); err != nil {
			dst.Close(ctx)
			return fmt.Errorf("dropping the upwell schema on the target: %w", err)
		}
		dst.Close(ctx)
		return nil
	}
	dst.Close(ctx)
	maint, err := pg.Connect(ctx, spec.TargetConn, time.Minute)
	if err != nil {
		return err
	}
	defer maint.Close(ctx)
	if !mayDropTargetDatabase(spec.Target, spec.TargetConn.DBName) { // checked above; never reached
		return fmt.Errorf("refusing to drop target database %s", spec.Target)
	}
	if _, err := maint.Exec(ctx, `DROP DATABASE IF EXISTS `+pg.QuoteIdent(spec.Target)+` WITH (FORCE)`); err != nil {
		return fmt.Errorf("dropping target database %s: %w", spec.Target, err)
	}
	return nil
}

// Pause stops every running database, keeping slots and state.
func (o *Orchestrator) Pause(ctx context.Context, a audit.Actor, id string) (Migration, error) {
	unlock := o.lock(id)
	defer unlock()
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return m, err
	}
	if !m.Flags.Started || m.Flags.Aborted || m.Flags.CleanedUp {
		return m, uerr("not_running", "The migration is not running.", "")
	}
	if m.Flags.Cutover != nil && m.Flags.Cutover.EndedAt == 0 {
		return m, uerr("cutover_running", "A cutover is in progress.", "")
	}
	o.updateFlags(ctx, m.ID, func(f *Flags) { f.Paused = true })
	dbs, _ := o.ListDatabases(ctx, m.ID)
	for _, d := range included(dbs) {
		if activeDB[d.State] || (d.State == DStopped && d.NextRetryAt != nil) {
			if _, err := o.stopUnit(ctx, m, d); err != nil {
				o.Event(ctx, m.ID, d.SourceName, "stop", "critical", "Could not stop "+d.SourceName+": "+err.Error(), nil)
				continue
			}
			o.endAttempt(ctx, d, nil, "paused by "+a.Username)
			st := DStopped
			if !d.BaseCopyDone && d.State != DPending {
				st = DRestartRequired
			}
			o.setDB(ctx, d.ID, map[string]any{"state": st, "next_retry_at": nil})
		}
	}
	o.audit.Append(ctx, a, "migration.pause", m.ID, map[string]any{"state": m.State}, nil)
	o.Event(ctx, m.ID, "", "paused", "warning", "Migration paused by "+a.Username, nil)
	o.refreshState(ctx, m.ID)
	return o.GetMigration(ctx, m.ID)
}

// Resume resumes every stopped database whose base copy finished.
func (o *Orchestrator) Resume(ctx context.Context, a audit.Actor, id string) (Migration, error) {
	unlock := o.lock(id)
	defer unlock()
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return m, err
	}
	if m.Flags.AppsSwitched {
		return m, uerr("apps_switched", appsSwitchedMsg, "")
	}
	if !m.Flags.Started || m.Flags.Aborted || m.Flags.CleanedUp {
		return m, uerr("not_running", "The migration is not running.", "")
	}
	o.updateFlags(ctx, m.ID, func(f *Flags) { f.Paused = false })
	dbs, _ := o.ListDatabases(ctx, m.ID)
	var errs []string
	for _, d := range included(dbs) {
		if d.State == DStopped && d.BaseCopyDone {
			if err := o.resumeDB(ctx, m, d, "migration resumed by "+a.Username); err != nil {
				errs = append(errs, d.SourceName+": "+err.Error())
			}
		}
	}
	o.audit.Append(ctx, a, "migration.resume", m.ID, map[string]any{"state": m.State}, nil)
	o.Event(ctx, m.ID, "", "resumed", "info", "Migration resumed by "+a.Username, nil)
	o.refreshState(ctx, m.ID)
	if len(errs) > 0 {
		return m, errors.New(strings.Join(errs, "; "))
	}
	go o.Tick(context.Background())
	return o.GetMigration(ctx, m.ID)
}

// Abort stops everything for good; cleanup follows.
func (o *Orchestrator) Abort(ctx context.Context, a audit.Actor, id, confirm string) (Migration, error) {
	unlock := o.lock(id)
	defer unlock()
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return m, err
	}
	if confirm != m.Name {
		return m, uerr("confirm", "Type the migration name to confirm aborting it.", "")
	}
	if m.Flags.Aborted || m.Flags.CleanedUp {
		return m, uerr("already_aborted", "The migration is already aborted.", "")
	}
	// Check and mark aborted in one step, so a cutover worker moving to its
	// end positions (a check-and-set on the same flags) either wins and this
	// refuses, or sees the abort and stops.
	tooLate := false
	var cutOp string
	o.updateFlags(ctx, m.ID, func(f *Flags) {
		if c := f.Cutover; c != nil && c.EndedAt == 0 {
			if c.Phase != "readiness" && c.Phase != "writers" && c.Phase != "heartbeat" && c.Phase != "await" {
				tooLate = true
				return
			}
			cutOp = c.OpID
			c.EndedAt = store.Now()
			c.Verdict = "aborted"
		}
		f.Aborted = true
	})
	if tooLate {
		return m, uerr("cutover_running", "End positions are already set; the cutover cannot be aborted now.", "Wait for the verdict.")
	}
	if cancel, ok := cutoverCancels.Load(cutOp); ok && cutOp != "" {
		cutoverCancelReasons.Store(cutOp, "the migration was aborted")
		cancel.(context.CancelFunc)()
	}
	dbs, _ := o.ListDatabases(ctx, m.ID)
	for _, d := range included(dbs) {
		if activeDB[d.State] || d.NextRetryAt != nil {
			if _, err := o.stopUnit(ctx, m, d); err != nil {
				// O8: not Stopped: its engine may still be running. Clean up
				// stops it again before dropping anything.
				o.Event(ctx, m.ID, d.SourceName, "stop", "critical", "Could not stop "+d.SourceName+": "+err.Error()+". Its engine may still be running; Clean up stops it before removing anything.", nil)
				o.setDB(ctx, d.ID, map[string]any{"state": DDegraded, "next_retry_at": nil, "last_error": "Aborted, but the engine could not be stopped: " + trimErr(err)})
				continue
			}
			o.endAttempt(ctx, d, nil, "aborted by "+a.Username)
			o.setDB(ctx, d.ID, map[string]any{"state": DStopped, "next_retry_at": nil})
		}
	}
	o.audit.Append(ctx, a, "migration.abort", m.ID, map[string]any{"state": m.State}, nil)
	if err := o.undoFreeze(ctx, m.ID, a.Username, "the migration was aborted"); err != nil {
		o.Event(ctx, m.ID, "", "write_freeze", "critical", err.Error(), nil)
	}
	o.Event(ctx, m.ID, "", "aborted", "warning", "Migration aborted by "+a.Username+"; clean up removes its slots, publications and origins", nil)
	go o.archiveRun(context.WithoutCancel(ctx), m.ID, "aborted") // D105
	o.refreshState(ctx, m.ID)
	return o.GetMigration(ctx, m.ID)
}

// MarkSwitched records that applications now use the target. Rollback is no
// longer offered after this, and nothing writes to the target again: Resume,
// Restart from zero, Run again and automatic resumes are refused (D153). It
// does not need a GO verdict (an operator may settle a NO-GO's failed check
// by hand), only a started migration with no engine running.
func (o *Orchestrator) MarkSwitched(ctx context.Context, a audit.Actor, id, confirm string) (Migration, error) {
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return m, err
	}
	if confirm != m.Name {
		return m, uerr("confirm", "Type the migration name to confirm.", "")
	}
	if !m.Flags.Started {
		return m, uerr("not_started", "This migration has not started.", "")
	}
	if m.Flags.Cutover != nil && m.Flags.Cutover.EndedAt == 0 {
		return m, uerr("cutover_running", "A cutover is in progress.", "Wait for its verdict, or abort it first.")
	}
	dbs, _ := o.ListDatabases(ctx, m.ID)
	for _, d := range included(dbs) {
		if activeDB[d.State] {
			return m, uerr("engines_running", d.SourceName+" is still streaming into the target.", "Pause the migration first, or finish the cutover.")
		}
	}
	o.updateFlags(ctx, m.ID, func(f *Flags) { f.AppsSwitched = true })
	o.audit.Append(ctx, a, "migration.apps_switched", m.ID, nil, map[string]any{"apps_switched": true})
	o.Event(ctx, m.ID, "", "switched", "info", "Applications marked as switched to the target by "+a.Username, nil)
	return o.GetMigration(ctx, m.ID)
}

// Cleanup removes slots, publications, origins, heartbeat objects, work
// directories and stored credentials. Runs as an operation.
func (o *Orchestrator) Cleanup(ctx context.Context, a audit.Actor, id, key, confirm string) (*Operation, error) {
	m, err := o.GetMigration(ctx, id)
	if err != nil {
		return nil, err
	}
	if confirm != m.Name {
		return nil, uerr("confirm", "Type the migration name to confirm cleanup.", "")
	}
	if m.Flags.CleanedUp {
		return nil, uerr("cleaned", "This migration is already cleaned up.", "")
	}
	if m.Flags.CleanupRunning {
		return nil, uerr("cleanup_running", "Clean up is already running.", "Watch its progress on the migration's overview.")
	}
	ok := m.Flags.Aborted || m.Flags.Verdict != "" || !m.Flags.Started || m.Flags.AppsSwitched
	if !ok {
		return nil, uerr("running", "Clean up is available after the verdict or after aborting.", "Abort the migration first, or finish the cutover.")
	}
	dbs, _ := o.ListDatabases(ctx, m.ID)
	steps := []Step{}
	for _, d := range included(dbs) {
		steps = append(steps, Step{Key: "db:" + d.SourceName, Title: "Clean up " + d.SourceName})
	}
	steps = append(steps, Step{Key: "credentials", Title: "Delete stored credentials"})
	op, err := o.newOp(ctx, m.ID, "cleanup", key, a.Username, steps, nil)
	if err != nil {
		return op, err
	}
	o.audit.Append(ctx, a, "migration.cleanup", m.ID, nil, map[string]any{"operation": op.ID})
	o.updateFlags(ctx, m.ID, func(f *Flags) { f.CleanupRunning = true })
	go func() {
		bg := context.Background()
		// Hold the migration lock for the whole cleanup: the supervisor skips
		// the migration meanwhile, so no automatic resume restarts an engine
		// whose slot and work directory are being removed.
		unlock := o.lock(m.ID)
		defer unlock()
		for _, d := range included(dbs) {
			o.setDB(bg, d.ID, map[string]any{"next_retry_at": nil})
		}
		// The stored credentials are needed to undo a write freeze: undo it
		// before they are deleted, or stop.
		if err := o.undoFreeze(bg, m.ID, a.Username, "the migration is being cleaned up"); err != nil {
			o.updateFlags(bg, m.ID, func(f *Flags) { f.CleanupRunning = false })
			op.Finish(fmt.Errorf("cleanup stopped: %w; the stored credentials are kept so the freeze can still be undone", err), nil)
			return
		}
		var failed []string
		for _, d := range included(dbs) {
			op.StepStart("db:"+d.SourceName, "")
			spec, err := o.dbSpec(bg, m, d)
			if err != nil {
				op.StepEnd("db:"+d.SourceName, "failed", err.Error())
				failed = append(failed, d.SourceName)
				continue
			}
			did, err := o.eng.Cleanup(bg, spec, engine.CleanupOptions{DropHeartbeat: true, RemoveWorkDir: true})
			if err == nil {
				err = o.clearRunState(bg, m, d) // D141
			}
			if err != nil {
				op.StepEnd("db:"+d.SourceName, "failed", err.Error())
				failed = append(failed, d.SourceName)
				continue
			}
			o.endAttempt(bg, d, nil, "cleaned up")
			if d.State != DVerified {
				o.setDB(bg, d.ID, map[string]any{"state": DStopped, "next_retry_at": nil})
			}
			op.StepEnd("db:"+d.SourceName, "done", strings.Join(did, "; "))
		}
		if len(failed) > 0 {
			o.updateFlags(bg, m.ID, func(f *Flags) { f.CleanupRunning = false })
			op.Finish(fmt.Errorf("cleanup failed for %s; nothing was marked cleaned up", strings.Join(failed, ", ")), nil)
			return
		}
		op.StepStart("credentials", "")
		for _, cid := range []string{m.SourceConnID, m.TargetConnID} {
			if c, err := o.GetConnection(bg, cid); err == nil && c.PasswordSecretID != "" {
				_ = o.vault.Delete(bg, c.PasswordSecretID)
				o.st.DB.ExecContext(bg, `UPDATE connections SET password_secret_id=NULL WHERE id=?`, cid)
			}
		}
		// Only this migration's CA files: other migrations' engines read theirs
		// whenever they reconnect.
		for _, cid := range []string{m.SourceConnID, m.TargetConnID} {
			if cid != "" {
				os.Remove(filepath.Join(o.cfg.DataDir, "ca", cid+".pem"))
			}
		}
		os.RemoveAll(filepath.Join(o.cfg.RunsDir(), m.ShortID+"-roles")) // D141
		op.StepEnd("credentials", "done", "")
		o.updateFlags(bg, m.ID, func(f *Flags) { f.CleanupRunning = false; f.CleanedUp = true; f.Paused = false })
		o.Event(bg, m.ID, "", "cleaned_up", "info", "Cleanup finished: slots, publications, origins, heartbeat tables and credentials removed", nil)
		o.refreshState(bg, m.ID)
		op.Finish(nil, map[string]any{"databases": len(included(dbs))})
	}()
	return op, nil
}

func orDash(s string) string {
	if s == "" {
		return "no client address"
	}
	return s
}

// firstErr returns the first non-nil error.
func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// endEngineSessions terminates the engine's leftover sessions in c's
// database: pgcopydb names its sessions "pgcopydb[pid] ...", and pg_dump and
// pg_restore inherit that name; Upwell starts the engine as "upwell-engine".
// Only sessions of the same user are ended. It waits up to 15 s for them to go.
func endEngineSessions(ctx context.Context, c *pgx.Conn) (int, error) {
	const which = `datname = current_database() AND pid <> pg_backend_pid() AND usename = current_user
		AND (application_name LIKE 'pgcopydb%' OR application_name LIKE 'upwell-engine%')`
	var n int
	if err := c.QueryRow(ctx, `SELECT count(*) FROM (SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE `+which+`) t`).Scan(&n); err != nil {
		return 0, err
	}
	for i := 0; i < 30 && n > 0; i++ {
		var left int
		if err := c.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE `+which).Scan(&left); err != nil {
			return n, err
		}
		if left == 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	return n, nil
}

// lockHolders describes the sessions holding a lock on rel, for an error
// message (best effort, on a fresh connection).
func lockHolders(ctx context.Context, spec engine.DatabaseSpec, rel string) string {
	c, err := pg.Connect(ctx, spec.TargetConn.WithDB(spec.Target), 15*time.Second)
	if err != nil {
		return ""
	}
	defer c.Close(ctx)
	h, _ := pg.QueryStrings(ctx, c, `SELECT 'pid '||a.pid||' ('||a.usename||', '||COALESCE(NULLIF(a.application_name,''),'no application name')||', '||a.state||', '||left(regexp_replace(a.query, '\s+', ' ', 'g'), 80)||')'
		FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid WHERE l.relation = $1::regclass AND l.granted AND a.pid <> pg_backend_pid() LIMIT 5`, rel)
	return strings.Join(h, "; ")
}

// mayDropTargetDatabase says whether a reset may drop the target database as
// a whole (D152). Never the platform's own databases (defaultdb on
// DigitalOcean, postgres, the templates, _dodb) nor the database the target
// connection opens: those are reset object by object instead.
func mayDropTargetDatabase(target, maint string) bool {
	switch target {
	case "defaultdb", "postgres", "template0", "template1", "_dodb":
		return false
	}
	return target != maint
}

// appsSwitchedMsg refuses anything that would write to a target that
// applications use (D153).
const appsSwitchedMsg = "Applications were marked as switched to the target, so its databases are live; Upwell will not write to them again."
