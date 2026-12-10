#!/usr/bin/env bash
# Screenshots of the Anco follow-up work, taken against the Anco-like fixture
# (spikes/env/anco-fixture.sh) with a fresh Upwell on port 8544:
#
#   dev/screens-anco.sh                 # prepare, capture, then stop everything
#   SHOTS_KEEP=1 dev/screens-anco.sh    # leave the server and migration running
#
# The state it sets up: one migration of the fixture's four databases, with
# shop's audit_trail left out by an object selection; archive's target cannot
# create vector (as on a target without the platform's allow list), so archive
# fails while the other three stream; a draft migration whose target is a
# pgBouncer that knows only defaultdb. The browser part is dev/screens-anco.mjs.
set -euo pipefail
cd "$(dirname "$0")/.."

DATA=/var/tmp/upwell-shots
PORT=8544
BASE=https://127.0.0.1:$PORT
BIN=$DATA/upwell
JAR=$DATA/cookies
PW='correct-horse-battery-staple'
ROOT=/var/tmp/upwell-anco
SRC=58432
DST=58433
BOUNCER=6439
OUT=${SHOTS_OUT:-docs/screenshots/2026-12-10}
ENGINE=${UPWELL_PGCOPYDB:-/usr/local/bin/pgcopydb}

log() { printf '\n== %s\n' "$*"; }
su_sql() { local port=$1 db=$2; shift 2; PGOPTIONS="-c client_min_messages=warning" runuser -u postgres -- psql -X -q -At -v ON_ERROR_STOP=1 -h "$ROOT" -p "$port" -d "$db" "$@"; }
api() { # METHOD PATH [JSON]
  local m=$1 p=$2 d=${3:-}
  if [[ $m == GET ]]; then curl -sfk -b "$JAR" "$BASE$p"; return; fi
  curl -sk -b "$JAR" -c "$JAR" -X "$m" -H 'Content-Type: application/json' -H "X-CSRF-Token: ${CSRF:-}" \
    -H "Idempotency-Key: $(cat /proc/sys/kernel/random/uuid)" ${d:+-d "$d"} "$BASE$p"
}
json() { python3 -c "import sys,json; d=json.load(sys.stdin); print($1)"; }
totp() {
  python3 -c 'import base64,hashlib,hmac,struct,sys,time
k=base64.b32decode(sys.argv[1]+"="*(-len(sys.argv[1])%8)); s=int(time.time())//30
h=hmac.new(k,struct.pack(">Q",s),hashlib.sha1).digest(); o=h[-1]&15
print("%06d"%((struct.unpack(">I",h[o:o+4])[0]&0x7fffffff)%1000000))' "$1"
}
stop_all() {
  if [[ -f $DATA/serve.pid ]]; then kill "$(cat $DATA/serve.pid)" 2>/dev/null || true; rm -f $DATA/serve.pid; fi
  pgrep -f "^[^ ]*pgcopydb .*$DATA/" | xargs -r kill 2>/dev/null || true
  [[ -f $DATA/bouncer/pgbouncer.pid ]] && kill "$(cat $DATA/bouncer/pgbouncer.pid)" 2>/dev/null || true
}
cleanup() { [[ -n "${SHOTS_KEEP:-}" ]] || stop_all; }
trap cleanup EXIT

log "Build UI and binary"
(cd web && npm run build --silent >/dev/null && git checkout -q -- tsconfig.tsbuildinfo 2>/dev/null || true)
stop_all
rm -rf $DATA && mkdir -p $DATA
go build -o $BIN ./cmd/upwell

log "Anco-like fixture"
bash spikes/env/anco-fixture.sh up >/dev/null
for db in shop analytics archive; do su_sql $DST postgres -c "DROP DATABASE IF EXISTS $db WITH (FORCE)"; done
su_sql $DST defaultdb -c "DROP TABLE IF EXISTS public.\"CustomerOrders\", public.job_queue, public.event_log, public.audit_trail, public.metrics_raw CASCADE" \
  -c "DROP FUNCTION IF EXISTS public.normalize_name(text), public.normalize_name(integer), public.enqueue_order() CASCADE" \
  -c "DROP SCHEMA IF EXISTS upwell CASCADE" -c "DROP EXTENSION IF EXISTS pg_cron CASCADE" -c "DROP EXTENSION IF EXISTS vector CASCADE"
su_sql $DST postgres -c "SELECT pg_replication_origin_drop(roname) FROM pg_replication_origin" >/dev/null
# The platform's allow list, by hand: vector (and pg_cron in defaultdb)
# created by the superuser, except in archive.
for db in shop analytics; do su_sql $DST postgres -c "CREATE DATABASE $db OWNER doadmin"; su_sql $DST $db -c "CREATE EXTENSION vector"; done
su_sql $DST defaultdb -c "CREATE EXTENSION vector" -c "CREATE EXTENSION pg_cron" -c "GRANT USAGE ON SCHEMA cron TO doadmin"
for db in defaultdb shop analytics archive; do
  PGPASSWORD=spike-password-not-secret psql -X -q -h 127.0.0.1 -p $SRC -U doadmin -d $db \
    -c "ALTER TABLE event_log REPLICA IDENTITY FULL; ALTER TABLE audit_trail REPLICA IDENTITY FULL; ALTER TABLE metrics_raw REPLICA IDENTITY FULL"
done

log "pgBouncer that knows only defaultdb, in front of the target"
mkdir -p $DATA/bouncer && chown postgres $DATA/bouncer
cat > $DATA/bouncer/pgbouncer.ini <<EOF
[databases]
defaultdb = host=127.0.0.1 port=$DST dbname=defaultdb
[pgbouncer]
listen_addr = 127.0.0.1
listen_port = $BOUNCER
auth_type = plain
auth_file = $DATA/bouncer/users.txt
pool_mode = transaction
logfile = $DATA/bouncer/pgbouncer.log
pidfile = $DATA/bouncer/pgbouncer.pid
unix_socket_dir =
EOF
echo '"doadmin" "spike-password-not-secret"' > $DATA/bouncer/users.txt
chown -R postgres $DATA/bouncer
runuser -u postgres -- pgbouncer -d $DATA/bouncer/pgbouncer.ini

log "Fresh server on $PORT"
cat > $DATA/config.yaml <<EOF
listen_address: 127.0.0.1
https_port: $PORT
http_redirect: false
data_dir: $DATA/data
log_dir: $DATA/logs
tls_cert: $DATA/tls/cert.pem
tls_key: $DATA/tls/key.pem
master_key: $DATA/master.key
setup_token_file: $DATA/setup-token
dev: true
engine:
  runner: local
  pgcopydb: $ENGINE
  pg_bin_dir: /usr/lib/postgresql/16/bin
EOF
UPWELL_LOG_STDERR=1 setsid $BIN serve --config $DATA/config.yaml >>$DATA/serve.log 2>&1 < /dev/null &
echo $! > $DATA/serve.pid
for _ in $(seq 1 100); do curl -sk $BASE/readyz | grep -q '"ok":true' && break; sleep 0.2; done
TOKEN=$(cat $DATA/setup-token)
curl -sk -H 'Content-Type: application/json' -H "Idempotency-Key: setup-1" -d "{\"setup_token\":\"$TOKEN\",\"username\":\"admin\",\"password\":\"$PW\",\"time_zone\":\"UTC\"}" $BASE/api/v1/setup >/dev/null
CSRF=$(curl -sk -c "$JAR" -H 'Content-Type: application/json' -H "Idempotency-Key: login-1" -d "{\"username\":\"admin\",\"password\":\"$PW\"}" $BASE/api/v1/auth/login | json 'd["csrf_token"]')
SECRET=$(api POST /api/v1/auth/totp/enroll '{}' | json 'd["secret"]')
RECOVERY=$(api POST /api/v1/auth/totp/confirm "{\"code\":\"$(totp "$SECRET")\"}" | json 'd["recovery_codes"][0]')
api PATCH /api/v1/settings '{"mfa_required_for_admins":false}' >/dev/null
api POST /api/v1/auth/totp/disable "{\"code\":\"$RECOVERY\"}" >/dev/null
api PATCH /api/v1/settings '{"sample_interval_seconds":2,"wal_sample_seconds":10,"alert_disk_warn_pct":98,"alert_disk_crit_pct":99,"disk_guard_stop_pct":99}' >/dev/null || true

conn() { echo "{\"host\":\"127.0.0.1\",\"port\":$1,\"user\":\"doadmin\",\"password\":\"spike-password-not-secret\",\"dbname\":\"defaultdb\",\"sslmode\":\"disable\",\"storage_gb\":20}"; }
perm='{"customer":"Example Customer","account_id":"acct-0001","ticket":"SUP-1234","granted_by":"Jamie Customer","granted_at":"2026-12-09","scope":"Copy the four databases to the target and cut over."}'
define() { # name target-port databases...
  local name=$1 tport=$2 id; shift 2
  local want="$*"
  id=$(api POST /api/v1/migrations "{\"name\":\"$name\"}" | json 'd["id"]')
  api PUT /api/v1/migrations/$id/permission "$perm" >/dev/null
  api PUT /api/v1/migrations/$id/connections/source "$(conn $SRC)" >/dev/null
  api PUT /api/v1/migrations/$id/connections/target "$(conn $tport)" >/dev/null
  sel=$(api POST /api/v1/migrations/$id/discover | python3 -c "import sys,json; w='$want'.split(); print(json.dumps([{'source_name':d['source_name'],'target_name':d['source_name'],'include':d['source_name'] in w} for d in json.load(sys.stdin) if not d.get('skip_reason')]))")
  api PUT /api/v1/migrations/$id/databases "$sel" >/dev/null
  echo "$id"
}
wait_preflight() {
  for _ in $(seq 1 180); do
    st=$(api GET /api/v1/migrations/$1/preflight/latest 2>/dev/null | json '(d["run"] or {}).get("state","")' 2>/dev/null || true)
    [[ $st != running && -n $st ]] && return 0
    sleep 1
  done
  return 1
}
dbstate() { api GET /api/v1/migrations/$1 | python3 -c "import sys,json; print(' '.join(d['source_name']+'='+d['state'] for d in json.load(sys.stdin)['databases'] if d.get('include')))"; }

log "Migrations"
MIG_NAME="Example Customer: Anco-like, four databases"
MIG=$(define "$MIG_NAME" $DST defaultdb shop analytics archive)
api PUT /api/v1/migrations/$MIG/databases/shop/selection '{"mode":"exclude","objects":[{"kind":"table","schema":"public","name":"audit_trail"}]}' >/dev/null
api POST /api/v1/migrations/$MIG/preflight >/dev/null
DRAFT=$(define "Draft: target through pgBouncer" $BOUNCER shop)
api POST /api/v1/migrations/$DRAFT/preflight >/dev/null
OBJS=$(define "Draft: choose objects" $DST shop analytics)
wait_preflight $MIG; wait_preflight $DRAFT
api POST /api/v1/migrations/$MIG/start '{"warnings_reviewed":true}' >/dev/null
for _ in $(seq 1 300); do
  s=$(dbstate $MIG); [[ $s == *"shop=in_sync"* && $s == *"analytics=in_sync"* && $s == *"defaultdb=in_sync"* && $s == *"archive=failed"* ]] && break
  sleep 2
done
log "States: $(dbstate $MIG)"

short() { api GET /api/v1/migrations/$1 | json 'd["migration"]["short_id"]'; }
export SHOTS_BASE=$BASE SHOTS_PASSWORD=$PW SHOTS_OUT=$(pwd)/$OUT SHOTS_MIG=$(short $MIG) SHOTS_DRAFT=$(short $DRAFT) SHOTS_OBJS=$(short $OBJS)
mkdir -p $OUT
log "Browser, part 1: picker, preflight, databases, objects, exclude"
node dev/screens-anco.mjs part1

log "Exclude archive, try the cutover with pg_cron active"
api POST /api/v1/migrations/$MIG/databases/archive/exclude '{"confirm":"archive"}' >/dev/null
cut() {
  local op
  for _ in $(seq 1 300); do
    [[ $(api GET /api/v1/migrations/$MIG/cutover/readiness | json 'd["ready"]') == True ]] && break; sleep 2
  done
  op=$(api POST /api/v1/migrations/$MIG/cutover '{"confirm_writers_stopped":true}' | json 'd.get("operation_id","")')
  for _ in $(seq 1 600); do
    st=$(api GET /api/v1/operations/$op | json 'd["state"]'); [[ $st != running ]] && break; sleep 1
  done
  echo "cutover: $st"
}
cut
node dev/screens-anco.mjs refused
log "Pause the jobs, delete one row on the target, cut over"
su_sql $SRC defaultdb -c "SELECT cron.alter_job(jobid, active := false) FROM cron.job" >/dev/null
sleep 12
su_sql $DST shop -c 'SET session_replication_role = replica; DELETE FROM "CustomerOrders" WHERE id = 4242'
cut
node dev/screens-anco.mjs nogo
log "Screenshots in $OUT"
ls -1 $OUT
