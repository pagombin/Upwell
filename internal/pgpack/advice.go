package pgpack

import (
	"github.com/jackc/pgx/v5"

	"fmt"
	"sort"
	"strings"
)

// identityDetail is one table in the replica_identity evidence (E4).
type identityDetail struct {
	Table      string `json:"table"`
	Owner      string `json:"owner"`
	OwnedByYou bool   `json:"owned_by_you"`
	Identity   string `json:"identity"`
	Updates    int64  `json:"updates"`
	Deletes    int64  `json:"deletes"`
	SizeBytes  int64  `json:"size_bytes"`
	Cost       string `json:"full_cost"`
}

// largeTableBytes is where adding a primary key (a full rewrite under an
// ACCESS EXCLUSIVE lock) stops being a reasonable suggestion.
const largeTableBytes = 1 << 30

// fullCost says plainly what REPLICA IDENTITY FULL costs for one table.
func fullCost(d identityDetail) string {
	if d.Updates == 0 && d.Deletes == 0 {
		return "cheap: no updates or deletes recorded since statistics were last reset, and FULL costs nothing for inserts"
	}
	s := fmt.Sprintf("costly: %d update(s) and %d delete(s) recorded since statistics were last reset; with FULL each one logs the whole old row, and on the target each replayed one compares every column, a scan of the table per row unless the target table has an index the apply can use", d.Updates, d.Deletes)
	if d.SizeBytes >= largeTableBytes {
		s += fmt.Sprintf("; adding a primary key would rewrite this %s table under an exclusive lock, so prefer FULL and an index on the target", humanBytes(float64(d.SizeBytes)))
	} else {
		s += "; a primary key avoids this cost"
	}
	return s
}

// replicaIdentityAdvice builds the replica_identity blocker: the failure as
// it happens under the database's decoding plugin (preflight finding 1),
// who can fix it (5), what each fix costs (2, 4) and copy-ready SQL with a
// lock timeout (3, E3). plugin is "" when the plugin choice is unknown.
func replicaIdentityAdvice(plugin, user string, count int, details []identityDetail) (msg, fix string, ev map[string]any) {
	example := ""
	if len(details) > 0 {
		example = details[0].Table
	}
	msg = fmt.Sprintf("%d table(s) have no usable replica identity: no primary key, REPLICA IDENTITY NOTHING, or an identity index that was dropped (for example %s).", count, example)
	switch plugin {
	case "pgoutput":
		msg += " With pgoutput the migration's publication includes them, so while the migration runs the application's UPDATE and DELETE on them would fail with an error on the source."
	case "":
		msg += " Under pgoutput the application's UPDATE and DELETE on them would fail with an error on the source; under test_decoding they would succeed on the source but cannot be applied on the target."
	default:
		msg += fmt.Sprintf(" This database uses %s, which needs no publication: the application's UPDATE and DELETE on them succeed on the source but are decoded without the old row's key, so they cannot be applied on the target, which would fall behind or differ from the source.", plugin)
	}
	var others []string
	for i := range details {
		details[i].Cost = fullCost(details[i])
		if !details[i].OwnedByYou {
			others = append(others, details[i].Table+" (owner "+details[i].Owner+")")
		}
	}
	if len(others) > 0 {
		msg += fmt.Sprintf(" %d of them are owned by another role, for example %s: ALTER TABLE requires ownership and %s is not a superuser, so their owner (on a customer cluster, the customer) must run the fix.", len(others), others[0], user)
	} else if len(details) > 0 {
		msg += fmt.Sprintf(" %s owns them and can run the fix.", user)
	}
	fix = "Run the fix as each table's owner (ALTER TABLE ... REPLICA IDENTITY requires ownership), then run preflight again. " +
		"For most tables use REPLICA IDENTITY FULL, with a lock timeout: SET lock_timeout = '5s'; ALTER TABLE <table> REPLICA IDENTITY FULL; " +
		"the ALTER needs an ACCESS EXCLUSIVE lock only briefly, but if a transaction holds the table it would wait and every later query on the table would queue behind it; the timeout stops that, so if it times out, retry later. " +
		"FULL logs the whole old row on every UPDATE and DELETE, and on the target each replayed UPDATE or DELETE compares every column, which is a scan per row when the target table has no usable index: cheap for insert-only tables, costly for tables with many updates or deletes (each table's updates, deletes and cost are in the evidence). " +
		"A primary key avoids that cost, but when the table has no natural key, adding one means adding an identity column, which rewrites the whole table under an ACCESS EXCLUSIVE lock; prefer FULL for large tables. " +
		"Copy-ready SQL with every table name quoted is in the evidence (fix_sql)."
	var b strings.Builder
	b.WriteString("-- Run as each table's owner, then run preflight again.\n-- If a statement times out, a transaction is holding the table: retry later.\nSET lock_timeout = '5s';\n")
	for _, d := range details {
		fmt.Fprintf(&b, "ALTER TABLE %s REPLICA IDENTITY FULL;\n", d.Table)
	}
	if count > len(details) {
		fmt.Fprintf(&b, "-- %d more table(s) not listed; run preflight again after these.\n", count-len(details))
	}
	ev = map[string]any{"plugin": plugin, "details": details, "fix_sql": b.String()}
	return msg, fix, ev
}

// EvidenceFor is the evidence with the grant and revoke scripts for user.
func (a ApplyPrivileges) EvidenceFor(user string, verNum int) map[string]any {
	ev := a.Evidence()
	ev["grant_script"], ev["revoke_script"] = ApplyPrivilegeScripts(user, verNum)
	return ev
}

// ApplyPrivilegeScripts returns the SQL the platform runs on the target, as
// a superuser, to give user what pgcopydb's apply needs, and the SQL that
// takes it back after cutover (preflight findings 6 and 8, E3).
func ApplyPrivilegeScripts(user string, verNum int) (grant, revoke string) {
	u := pgx.Identifier{user}.Sanitize()
	var fns []string
	for _, f := range originFuncs {
		fns = append(fns, "pg_catalog."+f)
	}
	list := strings.Join(fns, ",\n  ")
	head := "-- Run on the target as a superuser (the platform).\n" +
		"-- Function grants are per database: run this in every target database that\n" +
		"-- already exists, and in template1 so databases created from it inherit them.\n" +
		"-- A database created from template0 (when the source's encoding or locale\n" +
		"-- differs from template1's) does not inherit them: run this in it as well.\n"
	grant = head + "GRANT EXECUTE ON FUNCTION\n  " + list + "\nTO " + u + ";\n"
	revoke = "-- After cutover: take back what the migration needed. Run in the same\n-- databases as the grant script, including template1.\nREVOKE EXECUTE ON FUNCTION\n  " + list + "\nFROM " + u + ";\n"
	if verNum >= 150000 {
		grant += "-- Cluster-wide, once:\nGRANT SET ON PARAMETER session_replication_role TO " + u + ";\n"
		revoke += "-- Cluster-wide, once:\nREVOKE SET ON PARAMETER session_replication_role FROM " + u + ";\n"
	} else {
		grant += "-- PostgreSQL before 15 cannot grant SET on session_replication_role:\n-- only a superuser can set it. Upgrade the target to PostgreSQL 15 or later.\n"
	}
	return grant, revoke
}

// OriginGrantSQL is the per-database part of the grant script on one line,
// for a message about one database (D142).
func OriginGrantSQL(user string) string {
	var fns []string
	for _, f := range originFuncs {
		fns = append(fns, "pg_catalog."+f)
	}
	return "GRANT EXECUTE ON FUNCTION " + strings.Join(fns, ", ") + " TO " + pgx.Identifier{user}.Sanitize() + ";"
}

// ApplyPrivilegeRemediation explains who runs the grants, where, what they
// allow, and how to take them back.
func ApplyPrivilegeRemediation(user string, verNum int) string {
	s := "Ask the platform to run the grant script from the evidence on the target as a superuser (" + user + " cannot grant these to itself), then run preflight again. "
	if verNum > 0 && verNum < 150000 {
		s = "Before PostgreSQL 15, only a superuser can set session_replication_role, so upgrade the target to PostgreSQL 15 or later; the origin function grants are in the grant script (run by the platform as a superuser). "
	}
	return s + "Run the function grants in each target database and in template1. Databases Upwell creates from template0 (when the source's encoding or locale differs from template1's) do not inherit them, so the launch will stop and ask for the grants in that database. " +
		"Security trade-off: SET on session_replication_role lets " + user + " disable ordinary triggers and foreign-key enforcement in its own sessions (foreign keys are enforced by triggers), and the origin functions let it create, advance and drop any replication origin, including the pg_<oid> origins native logical-replication subscriptions use. " +
		"Take them back after cutover with the revoke script from the evidence (the report's post-cutover checklist lists it)."
}

// readGrant is one object in the read_privs grant script (D133): a table or
// sequence the user cannot read, or a schema it has no USAGE on. Owner and
// Object are quoted identifiers.
type readGrant struct {
	Owner  string `json:"owner"`
	Object string `json:"object"`
	Kind   string `json:"kind"` // table, sequence or schema
}

// readGrantLimit is how many tables and sequences the script lists.
const readGrantLimit = 1000

// grantAbility is what the connected user may grant itself (D133).
type grantAbility struct {
	Super        bool `json:"superuser"`
	ReadAllData  bool `json:"pg_read_all_data_exists"`
	CanGrantRead bool `json:"can_grant_pg_read_all_data"`
}

// readPrivsAdvice builds the read_privs remediation (D133, Anco failure 2):
// the advice was "Grant SELECT on them to the admin user", which nobody
// could run as written. The script is grouped by the role that can run each
// part (a table's owner, a schema's owner), and the remediation says plainly
// when user cannot grant itself pg_read_all_data, with the cluster's admin
// credential as an explicit alternative. u and qdb are the user and the
// database quoted as identifiers (by quote_ident, so only where needed).
func readPrivsAdvice(user, u, qdb string, grants []readGrant, can grantAbility) (fix, sql string) {
	byOwner := map[string][]readGrant{}
	var owners []string
	for _, g := range grants {
		if _, ok := byOwner[g.Owner]; !ok {
			owners = append(owners, g.Owner)
		}
		byOwner[g.Owner] = append(byOwner[g.Owner], g)
	}
	sort.Strings(owners)
	var b strings.Builder
	fmt.Fprintf(&b, "-- Grants for %s in database %s. Run each block as the role named in\n-- its header (the objects' owner) or as a superuser, then run preflight again.\n", u, qdb)
	for _, o := range owners {
		gs := byOwner[o]
		sort.SliceStable(gs, func(i, j int) bool { return (gs[i].Kind == "schema") && gs[j].Kind != "schema" })
		fmt.Fprintf(&b, "-- run as %s\n", o)
		for _, g := range gs {
			switch g.Kind {
			case "schema":
				fmt.Fprintf(&b, "GRANT USAGE ON SCHEMA %s TO %s;\n", g.Object, u)
			case "sequence":
				fmt.Fprintf(&b, "GRANT SELECT ON SEQUENCE %s TO %s;\n", g.Object, u)
			default:
				fmt.Fprintf(&b, "GRANT SELECT ON %s TO %s;\n", g.Object, u)
			}
		}
	}
	listed := 0
	for _, g := range grants {
		if g.Kind != "schema" {
			listed++
		}
	}
	if listed >= readGrantLimit {
		fmt.Fprintf(&b, "-- Only the first %d objects are listed; run preflight again after these.\n", readGrantLimit)
	}
	if can.ReadAllData {
		fmt.Fprintf(&b, "-- Alternative for every table at once, by a superuser (or a role with\n-- ADMIN OPTION on pg_read_all_data):\n-- GRANT pg_read_all_data TO %s;\n", u)
	}
	fix = fmt.Sprintf("Run the grant script from the evidence (fix_sql) in database %s: each block as the role in its header (%s), or as a superuser; then run preflight again. ", qdb, strings.Join(limitList(owners, 5), ", "))
	switch {
	case can.CanGrantRead:
		fix += fmt.Sprintf("Or grant pg_read_all_data, which reads every table: %s holds ADMIN OPTION on it and can run GRANT pg_read_all_data TO %s itself.", user, u)
	case can.ReadAllData:
		fix += fmt.Sprintf("%s cannot grant pg_read_all_data (only a superuser or a role with ADMIN OPTION on it can; DigitalOcean's doadmin is not a superuser) and cannot grant on tables it does not own, so it cannot fix this alone. ", user)
		fix += "Either the owners run the script, or " + adminCredentialChoice(user)
	default:
		fix += fmt.Sprintf("%s cannot grant on tables it does not own, so it cannot fix this alone. ", user) + "Either the owners run the script, or " + adminCredentialChoice(user)
	}
	return fix, b.String()
}

// adminCredentialChoice is the explicit alternative when the connected user
// cannot be given what it needs (D133): on Anco, a user created through the
// API could not be granted pg_read_all_data by doadmin, and the customer's
// doadmin credential was used in the end.
func adminCredentialChoice(user string) string {
	if user == "doadmin" {
		return "choose to migrate with a credential that has these privileges: the cluster's admin credential, doadmin, is the one connected and is not enough, so the objects' owner or a superuser from the platform. Change the source connection's user (recorded in the audit log) and run preflight again."
	}
	return "choose to migrate with the cluster's admin credential (on DigitalOcean, doadmin, which owns what was created through it) instead of " + user + ": change the source connection's user, which is recorded in the audit log, and run preflight again."
}

// createDatabaseAdvice is the heartbeat_possible remediation (D133, Anco
// failure 3): only the database owner or a superuser can grant CREATE on it.
func createDatabaseAdvice(user, u, qdb, owner string) (fix, sql string) {
	sql = fmt.Sprintf("-- Lets %s create the upwell schema for the heartbeat table.\n-- run as %s\nGRANT CREATE ON DATABASE %s TO %s;\n", u, owner, qdb, u)
	fix = fmt.Sprintf("Run the fix SQL from the evidence as the database owner (%s) or a superuser: GRANT CREATE ON DATABASE %s TO %s; %s cannot grant it itself. Or ", owner, qdb, u, user) +
		adminCredentialChoice(user) + " Or turn the heartbeat off in Options (recorded as an accepted risk)."
	return fix, sql
}
