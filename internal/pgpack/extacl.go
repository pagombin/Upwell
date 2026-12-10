package pgpack

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/pagombin/upwell/internal/pg"
)

// extensionACLsQuery lists the grants a platform changed on an extension's
// own functions and relations on the source (D121): pg_dump writes an ACL
// entry for them only when they differ from what the extension installed
// (pg_init_privs). Each row gives the ACL entry's restore list name, as
// pg_restore --list prints it, and the GRANT statements that reproduce it.
const extensionACLsQuery = `
WITH members AS (
	SELECT 'pg_proc'::regclass AS cls, p.oid, n.nspname,
		CASE p.prokind WHEN 'p' THEN 'PROCEDURE' ELSE 'FUNCTION' END AS kind,
		p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')' AS tag,
		p.oid::regprocedure::text AS target, p.proowner AS owner, p.proacl AS acl
	FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
	UNION ALL
	SELECT 'pg_class'::regclass, c.oid, n.nspname,
		CASE c.relkind WHEN 'S' THEN 'SEQUENCE' ELSE 'TABLE' END,
		c.relname, CASE c.relkind WHEN 'S' THEN 'SEQUENCE ' ELSE 'TABLE ' END || format('%I.%I', n.nspname, c.relname),
		c.relowner, c.relacl
	FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	WHERE c.relkind IN ('r', 'v', 'm', 'S', 'f', 'p')
)
SELECT m.nspname || ' ' || m.kind || ' ' || m.tag || ' ' || pg_get_userbyid(m.owner),
	COALESCE((SELECT array_agg(format('GRANT %s ON %s%s TO %s%s', a.privilege_type,
			CASE WHEN m.kind IN ('FUNCTION', 'PROCEDURE') THEN m.kind || ' ' ELSE '' END, m.target,
			CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(a.grantee)) END,
			CASE WHEN a.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END) ORDER BY a.grantee, a.privilege_type)
		FROM aclexplode(m.acl) a WHERE a.grantee <> m.owner), '{}')
FROM members m
JOIN pg_depend d ON d.classid = m.cls AND d.objid = m.oid AND d.deptype = 'e'
LEFT JOIN pg_init_privs ip ON ip.classoid = m.cls AND ip.objoid = m.oid AND ip.objsubid = 0
WHERE m.acl IS DISTINCT FROM ip.initprivs AND m.acl IS NOT NULL
ORDER BY 1`

// ExtensionACLs is what the restore leaves out and Upwell applies itself.
type ExtensionACLs struct {
	SkipNames []string // restore list names of the ACL entries
	Grants    []string // GRANT statements for the target
}

// ExtensionACLsOf reads the source's changed grants on extension objects.
func ExtensionACLsOf(ctx context.Context, c *pgx.Conn) (ExtensionACLs, error) {
	var out ExtensionACLs
	rows, err := pg.Query(ctx, c, extensionACLsQuery)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var grants []string
		if err := rows.Scan(&name, &grants); err != nil {
			return out, err
		}
		out.SkipNames = append(out.SkipNames, name)
		out.Grants = append(out.Grants, grants...)
	}
	return out, rows.Err()
}

// ApplyGrants runs each statement on the target, and returns those the
// target refused with the reason.
func ApplyGrants(ctx context.Context, c *pgx.Conn, grants []string) (applied int, failed []string) {
	for _, g := range grants {
		if _, err := c.Exec(ctx, g); err != nil {
			failed = append(failed, g+" ("+err.Error()+")")
			continue
		}
		applied++
	}
	return applied, failed
}
