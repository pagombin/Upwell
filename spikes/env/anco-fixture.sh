#!/usr/bin/env bash
# The Anco-like fixture: a PG16 source and target that reproduce the
# conditions of the Anco migration of 9 December 2026.
#
#   source (58432): doadmin owns every table and is not a superuser; a
#     doadmin_group role; pg_cron in pg_catalog with three jobs (one every
#     10 seconds) and its row security; a platform grant on
#     pg_buffercache_pages() to doadmin_group WITH GRANT OPTION; three keyless
#     tables, one pruned by a job; a quoted mixed-case table, an overloaded
#     function, a trigger function that fills a queue table, an expression
#     index on a SQL function; btree_gin, pg_trgm, pg_stat_statements,
#     pg_buffercache and vector; four databases, one idle.
#   target (58433): doadmin owns its databases and is not a superuser;
#     pg_stat_statements already installed in defaultdb by the superuser;
#     pg_cron preloaded as on the platform.
#
# Usage: sudo bash anco-fixture.sh [up|seed|down]
#   up    creates and starts the clusters if needed, then seeds (idempotent)
#   seed  drops and recreates the fixture databases on the source only
# Data lives in ${ANCO_ROOT:-/var/tmp/upwell-anco}.
set -euo pipefail
cd "$(dirname "$0")"

ROOT="${ANCO_ROOT:-/var/tmp/upwell-anco}"
SRC_PORT="${ANCO_SRC_PORT:-58432}"
DST_PORT="${ANCO_DST_PORT:-58433}"
ROWS="${ANCO_ROWS:-20000}"
DBS="defaultdb shop analytics archive"   # archive is the idle one

export PGOPTIONS="-c client_min_messages=warning"
as_pg() { runuser -u postgres -- "$@"; }
su_sql() { local port=$1 db=$2; shift 2; as_pg psql -X -q -v ON_ERROR_STOP=1 -h "$ROOT" -p "$port" -d "$db" "$@"; }
do_sql() { local port=$1 db=$2; shift 2; PGPASSWORD=spike-password-not-secret psql -X -q -v ON_ERROR_STOP=1 -h 127.0.0.1 -p "$port" -U doadmin -d "$db" "$@"; }

up() {
  EXTRA_CONF="shared_preload_libraries = 'pg_cron,pg_stat_statements'
cron.database_name = 'defaultdb'
cron.use_background_workers = on
max_worker_processes = 32" \
  UPWELL_SPIKE_ROOT="$ROOT" SRC_PORT="$SRC_PORT" DST_PORT="$DST_PORT" PGVER=16 bash ./local-clusters.sh up >/dev/null
  # The target's own pg_stat_statements, installed by the superuser.
  su_sql "$DST_PORT" defaultdb -c "CREATE EXTENSION IF NOT EXISTS pg_stat_statements"
  seed
}

seed() {
  # Slots an interrupted run left behind would stop DROP DATABASE.
  su_sql "$SRC_PORT" postgres -c "SELECT pg_terminate_backend(active_pid) FROM pg_replication_slots WHERE active_pid IS NOT NULL" \
    -c "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots" -o /dev/null
  su_sql "$SRC_PORT" postgres <<'SQL'
DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname='doadmin_group') THEN CREATE ROLE doadmin_group NOLOGIN; END IF;
END $$;
GRANT doadmin_group TO doadmin;
SQL
  for db in shop analytics archive; do
    su_sql "$SRC_PORT" postgres -c "DROP DATABASE IF EXISTS $db WITH (FORCE)" -c "CREATE DATABASE $db OWNER doadmin"
  done
  # defaultdb stays (pg_cron's database); empty it instead.
  su_sql "$SRC_PORT" defaultdb <<'SQL'
DROP EXTENSION IF EXISTS pg_cron CASCADE;
DROP SCHEMA IF EXISTS app CASCADE;
DROP SCHEMA IF EXISTS upwell CASCADE;
SELECT 'DROP PUBLICATION ' || quote_ident(pubname) FROM pg_publication \gexec
DROP TABLE IF EXISTS public."CustomerOrders", public.job_queue, public.event_log, public.audit_trail, public.metrics_raw CASCADE;
DROP FUNCTION IF EXISTS public.normalize_name(text), public.normalize_name(integer), public.enqueue_order() CASCADE;
SQL
  for db in $DBS; do
    su_sql "$SRC_PORT" "$db" <<'SQL'
CREATE EXTENSION IF NOT EXISTS btree_gin;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
CREATE EXTENSION IF NOT EXISTS pg_buffercache;
CREATE EXTENSION IF NOT EXISTS vector;
-- The platform's grant that failed the restore on 9 December (failure 12).
GRANT ALL ON FUNCTION pg_buffercache_pages() TO doadmin_group WITH GRANT OPTION;
SQL
    do_sql "$SRC_PORT" "$db" -v rows="$ROWS" <<'SQL'
CREATE TABLE "CustomerOrders"(id bigserial PRIMARY KEY, "Customer" text NOT NULL, amount numeric(12,2), embedding vector(3), created_at timestamptz DEFAULT now());
CREATE TABLE job_queue(id bigserial PRIMARY KEY, order_id bigint, queued_at timestamptz DEFAULT now());
-- Three keyless tables; metrics_raw is pruned by a pg_cron job.
CREATE TABLE event_log(ts timestamptz DEFAULT now(), msg text);
CREATE TABLE audit_trail(ts timestamptz DEFAULT now(), who text, what text);
CREATE TABLE metrics_raw(ts timestamptz DEFAULT now(), metric text, value double precision);
-- An overloaded function, a SQL function behind an expression index.
CREATE FUNCTION normalize_name(text) RETURNS text LANGUAGE sql IMMUTABLE AS $$ SELECT lower(btrim($1)) $$;
CREATE FUNCTION normalize_name(integer) RETURNS text LANGUAGE sql IMMUTABLE AS $$ SELECT 'c' || $1 $$;
CREATE INDEX customer_norm ON "CustomerOrders"(normalize_name("Customer"));
CREATE INDEX customer_trgm ON "CustomerOrders" USING gin ("Customer" gin_trgm_ops);
CREATE INDEX amount_gin ON "CustomerOrders" USING gin (amount);
-- A trigger function that fills a queue table.
CREATE FUNCTION enqueue_order() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN INSERT INTO job_queue(order_id) VALUES (NEW.id); RETURN NEW; END $$;
CREATE TRIGGER orders_enqueue AFTER INSERT ON "CustomerOrders" FOR EACH ROW EXECUTE FUNCTION enqueue_order();
INSERT INTO "CustomerOrders"("Customer", amount, embedding)
  SELECT ' Customer ' || g, (g % 9999) / 100.0, ARRAY[g % 7, g % 11, g % 13]::vector FROM generate_series(1, :rows) g;
INSERT INTO event_log(msg) SELECT 'boot ' || g FROM generate_series(1, 1000) g;
INSERT INTO audit_trail(who, what) SELECT 'user' || g % 10, 'login' FROM generate_series(1, 1000) g;
INSERT INTO metrics_raw(metric, value) SELECT 'cpu', g % 100 FROM generate_series(1, 5000) g;
ANALYZE;
SQL
  done
  # pg_cron in pg_catalog (its control file's schema) with three jobs, as doadmin.
  su_sql "$SRC_PORT" defaultdb <<'SQL'
CREATE EXTENSION pg_cron;
GRANT USAGE ON SCHEMA cron TO doadmin;
SQL
  do_sql "$SRC_PORT" defaultdb -o /dev/null <<'SQL'
SELECT cron.schedule('heartbeat-10s', '10 seconds', $$INSERT INTO event_log(msg) VALUES ('tick')$$);
SELECT cron.schedule('prune-metrics', '* * * * *', $$DELETE FROM metrics_raw WHERE ts < now() - interval '1 day'$$);
SELECT cron.schedule('nightly-vacuum', '0 3 * * *', $$VACUUM ANALYZE audit_trail$$);
SQL
  echo "anco fixture: source 127.0.0.1:$SRC_PORT, target 127.0.0.1:$DST_PORT, databases: $DBS"
}

case "${1:-up}" in
  up) up ;;
  seed) seed ;;
  down) UPWELL_SPIKE_ROOT="$ROOT" bash ./local-clusters.sh down ;;
  *) echo "usage: $0 [up|seed|down]" >&2; exit 2 ;;
esac
