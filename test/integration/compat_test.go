//go:build integration

package integration

import (
	"fmt"
	"testing"
)

const (
	compatSrcUser = "it_migrator_src"
	compatDstUser = "it_migrator_dst"
)

// compatUsers creates dedicated migration users the way a customer would
// (bundle mvj4bs-20261209): on the source LOGIN REPLICATION with
// pg_read_all_data, on the target LOGIN CREATEDB CREATEROLE with the grant
// script, neither the cluster's admin.
func compatUsers(t *testing.T) {
	t.Helper()
	for _, port := range []int{srcPort, dstPort} {
		superSQL(t, port, "postgres", fmt.Sprintf(`DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%[1]s') THEN CREATE ROLE %[1]s LOGIN REPLICATION PASSWORD '%[3]s'; END IF;
			IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%[2]s') THEN CREATE ROLE %[2]s LOGIN CREATEDB CREATEROLE PASSWORD '%[3]s'; END IF;
			IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'doadmin_group') THEN CREATE ROLE doadmin_group; END IF;
		END $$`, compatSrcUser, compatDstUser, password))
	}
	superSQL(t, srcPort, "postgres", "GRANT pg_read_all_data, pg_read_all_stats TO "+compatSrcUser)
	superSQL(t, srcPort, "postgres", "GRANT CONNECT ON DATABASE defaultdb TO "+compatSrcUser)
	for _, tdb := range []string{"template1", "postgres", "defaultdb"} {
		superSQL(t, dstPort, tdb, `GRANT EXECUTE ON FUNCTION
			pg_replication_origin_create(text), pg_replication_origin_drop(text), pg_replication_origin_oid(text),
			pg_replication_origin_session_setup(text), pg_replication_origin_session_reset(), pg_replication_origin_session_is_setup(),
			pg_replication_origin_session_progress(boolean), pg_replication_origin_xact_setup(pg_lsn, timestamptz),
			pg_replication_origin_xact_reset(), pg_replication_origin_advance(text, pg_lsn), pg_replication_origin_progress(text, boolean)
			TO `+compatDstUser)
	}
	if superSQL(t, dstPort, "postgres", "SHOW server_version_num") >= "150000" {
		superSQL(t, dstPort, "postgres", "GRANT SET ON PARAMETER session_replication_role TO "+compatDstUser)
	}
}

// D121: the customer's setup. The platform installs pg_buffercache and
// pg_stat_statements as a superuser and grants their functions to its own
// group WITH GRANT OPTION; the migration runs as dedicated users on both
// sides. The schema restore replayed that grant as the target user, which
// may not grant on the superuser's functions, and the whole copy failed.
// Common trusted extensions are used by real columns.
func TestCompatProviderExtensionsDedicatedUsers(t *testing.T) {
	if q(t, srcConn, "defaultdb", `SELECT COALESCE(bool_and(trusted), false)::text FROM pg_available_extension_versions WHERE name = 'pg_buffercache'`) != "true" {
		t.Skip("pg_buffercache is not trusted here: run spikes/env/provider-extensions.sh")
	}
	compatUsers(t)
	runScenario(t, "auto", scenario{name: "provider", wantGO: true,
		settings: map[string]any{"_source_user": compatSrcUser, "_target_user": compatDstUser},
		schema: `DO $$ BEGIN EXECUTE format('GRANT CREATE ON DATABASE %I TO ` + compatSrcUser + `', current_database()); END $$;
			CREATE EXTENSION pg_buffercache; CREATE EXTENSION pg_stat_statements;
			CREATE EXTENSION pgcrypto; CREATE EXTENSION citext; CREATE EXTENSION hstore; CREATE EXTENSION "uuid-ossp";
			CREATE TABLE account(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email citext UNIQUE, attrs hstore, token text DEFAULT encode(gen_random_bytes(8), 'hex'), legacy uuid DEFAULT uuid_generate_v4());
			INSERT INTO account(email, attrs) SELECT 'user' || g || '@Example.com', hstore('plan', 'p' || (g % 3)) FROM generate_series(1, 500) g;`,
		before: func(t *testing.T, e *Env, id, db string) func() {
			superSQL(t, srcPort, db, "GRANT ALL ON FUNCTION pg_buffercache_pages() TO doadmin_group WITH GRANT OPTION")
			superSQL(t, srcPort, db, "GRANT SELECT ON pg_stat_statements TO doadmin_group WITH GRANT OPTION")
			return nil
		},
		streaming: func(t *testing.T, e *Env, id, db string) func() {
			exec1(t, srcConn, db, `INSERT INTO account(email, attrs) SELECT 'new' || g || '@example.com', hstore('plan', 'x') FROM generate_series(1, 200) g;
				UPDATE account SET attrs = attrs || hstore('seen', 'yes') WHERE email LIKE 'user1%';
				DELETE FROM account WHERE email LIKE 'user2%';`)
			return nil
		},
		check: func(t *testing.T, e *Env, id, db string) {},
	})
}
