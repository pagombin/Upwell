#!/usr/bin/env bash
# Upwell installer for Ubuntu 24.04 (22.04 should work).
#
# Installs or updates everything Upwell needs on a droplet. Every later run
# changes only what differs, so running it twice in a row changes nothing.
#
#   sudo bash deploy/install.sh                  # install or update from this checkout
#   sudo bash deploy/install.sh --check          # print what would change, change nothing
#   sudo bash deploy/install.sh --binary ./upwell  # install a prebuilt binary instead of building
#   sudo bash deploy/install.sh --bundle FILE.tar.gz  # offline: binary + manifest (+ .deb files)
#   sudo bash deploy/install.sh --rollback       # go back to the previous binary
#   sudo bash deploy/install.sh --uninstall [--purge-data]
#
# Everything is also written to /var/log/upwell/install.log.
set -Eeuo pipefail

PGCOPYDB_TAG="v0.18"
# The v0.18 tag plus deploy/pgcopydb/*.patch (D84: without them pgcopydb
# loses transactions that overlap another one). Upwell refuses online
# migrations with an engine that does not report this build.
PGCOPYDB_BUILD="0.18+upwell.14"
GO_VERSION="1.24.4"
PORT_DEFAULT=443

SELF_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO=$(cd "$SELF_DIR/.." && pwd)
BIN=/usr/local/bin/upwell
ETC=/etc/upwell
DATA=/var/lib/upwell
LOGD=/var/log/upwell
CFG=$ETC/config.yaml
STATE=$DATA/installed.json
UNIT_DIR=/etc/systemd/system
POLKIT=/etc/polkit-1/rules.d/50-upwell.rules
LOGROTATE=/etc/logrotate.d/upwell
BUILD_CACHE=/var/cache/upwell-build

MODE=install
BINARY=""
BUNDLE=""
PURGE=0
FORCE=0
CHANGED=0
RESTART=0
RELOAD=0

usage() { sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'; }
while [[ $# -gt 0 ]]; do
  case "$1" in
    --check) MODE=check ;;
    --binary) BINARY=$(realpath "$2"); shift ;;
    --bundle) BUNDLE=$(realpath "$2"); shift ;;
    --rollback) MODE=rollback ;;
    --uninstall) MODE=uninstall ;;
    --purge-data) PURGE=1 ;;
    --force) FORCE=1 ;;
    --version) echo "Release downloads are not available for this build. Install from a checkout of the repository, with --binary, or with --bundle." >&2; exit 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "Unknown option: $1 (see --help)" >&2; exit 2 ;;
  esac
  shift
done

# ---------- output

mkdir -p "$LOGD" 2>/dev/null || true
LOGFILE=$LOGD/install.log
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" >>"$LOGFILE" 2>/dev/null || true; }
say() { printf '%-28s %s\n' "$1" "$2"; log "$1 $2"; }
fail() { printf '\nInstall failed: %s\n' "$*" >&2; log "FAILED: $*"; exit 1; }
trap 'fail "unexpected error on line $LINENO (see $LOGFILE)"' ERR
would() { CHANGED=1; say "$1" "would $2"; }
check() { [[ $MODE == check ]]; }

[[ $EUID -eq 0 ]] || fail "run as root: sudo bash $0"
log "---- install.sh $MODE $*"

if [[ -r /etc/os-release ]]; then
  . /etc/os-release
  if [[ "${ID:-}" != ubuntu ]]; then say "os" "warning: $PRETTY_NAME is not Ubuntu; continuing"; fi
  if [[ "${VERSION_ID:-}" != 24.04 && "${VERSION_ID:-}" != 22.04 ]]; then say "os" "warning: Ubuntu ${VERSION_ID:-?} is untested (24.04 is supported)"; fi
fi

engines_active() { systemctl list-units --no-legend --state=active 'upwell-eng@*' 2>/dev/null | awk '{print $1}' | grep -c . || true; }
sha() { sha256sum "$1" 2>/dev/null | awk '{print $1}'; }
# backup_store DEST: a consistent copy of the store. sqlite3's online backup
# (run as upwell, so no root-owned -wal/-shm files appear) works while the
# service runs; without sqlite3 the service is stopped and the database is
# copied with its WAL (the service is started again further down).
backup_store() {
  local src=$DATA/store.db dest=$1 x
  rm -f "$dest" "$dest-wal" "$dest-shm"
  if command -v sqlite3 >/dev/null 2>&1; then
    runuser -u upwell -- sqlite3 "$src" ".timeout 10000" ".backup '$dest'" >>"$LOGFILE" 2>&1 || return 1
  else
    systemctl stop upwell.service >>"$LOGFILE" 2>&1 || return 1
    cp -p "$src" "$dest" || return 1
    for x in wal shm; do
      if [[ -f $src-$x ]]; then cp -p "$src-$x" "$dest-$x" || return 1; fi
    done
  fi
  [[ -s $dest ]] || return 1
  chmod 0600 "$dest"
}

# ---------- uninstall and rollback

if [[ $MODE == uninstall ]]; then
  n=$(engines_active)
  if [[ $n -gt 0 && $FORCE -eq 0 ]]; then fail "$n engine unit(s) are running. Finish or abort the migrations first, or pass --force."; fi
  systemctl disable --now upwell.service upwell-health.timer upwell-firewall.path upwell-netcapture.service >/dev/null 2>&1 || true
  systemctl stop 'upwell-eng@*' >/dev/null 2>&1 || true
  # The cluster rules Upwell added (D88); the conntrack setting reverts at the next boot.
  ufw show added 2>/dev/null | sed -nE "s/^ufw allow proto tcp from ([0-9a-fA-F.:]+) port ([0-9]+) comment 'upwell cluster'\$/\1 \2/p" | while read -r ip port; do
    ufw delete allow proto tcp from "$ip" port "$port" >/dev/null 2>&1 || true
  done
  rm -f "$UNIT_DIR/upwell.service" "$UNIT_DIR/upwell-eng@.service" "$UNIT_DIR/upwell-health.service" "$UNIT_DIR/upwell-health.timer" "$UNIT_DIR/upwell-firewall.service" "$UNIT_DIR/upwell-firewall.path" /usr/local/lib/upwell/upwell-firewall "$UNIT_DIR/upwell-netcapture.service" /usr/local/lib/upwell/upwell-netcapture /etc/sysctl.d/60-upwell-conntrack.conf /etc/modules-load.d/upwell.conf "$POLKIT" "$LOGROTATE" "$BIN" "$BIN.prev"
  systemctl daemon-reload
  say "uninstall" "removed the service, units, polkit rule and binary"
  if [[ $PURGE -eq 1 ]]; then
    rm -rf "$DATA" "$LOGD" "$ETC" "$BUILD_CACHE"
    userdel upwell >/dev/null 2>&1 || true
    say "purge" "removed $DATA, $LOGD, $ETC and the upwell user"
  else
    say "data" "kept $DATA, $ETC and $LOGD (use --purge-data to remove)"
  fi
  exit 0
fi

if [[ $MODE == rollback ]]; then
  [[ -x $BIN.prev ]] || fail "no previous binary at $BIN.prev"
  "$BIN.prev" selftest --config "$CFG" >/dev/null || fail "the previous binary fails its selftest; not rolling back"
  cp -p "$BIN" "$BIN.rollback-from" 2>/dev/null || true
  mv -f "$BIN.prev" "$BIN"
  [[ -f $BIN.rollback-from ]] && mv -f "$BIN.rollback-from" "$BIN.prev"
  systemctl restart upwell.service
  say "rollback" "now running $($BIN version)"
  exit 0
fi

# ---------- packages

# sqlite3 takes consistent backups of the store before an upgrade.
PKGS=(curl ca-certificates gnupg ufw chrony jq openssl sqlite3 iproute2 tcpdump)
# polkit lets the upwell user start and stop its engine units (the rule below).
if apt-cache show polkitd >/dev/null 2>&1; then PKGS+=(polkitd); else PKGS+=(policykit-1); fi
missing=()
for p in "${PKGS[@]}"; do dpkg-query -W -f='${Status}' "$p" 2>/dev/null | grep -q "install ok installed" || missing+=("$p"); done
if [[ ${#missing[@]} -eq 0 ]]; then say "os packages" "unchanged"
elif check; then would "os packages" "install ${missing[*]}"
else
  DEBIAN_FRONTEND=noninteractive apt-get update -qq >>"$LOGFILE" 2>&1
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "${missing[@]}" >>"$LOGFILE" 2>&1 || fail "apt-get install ${missing[*]} failed"
  say "os packages" "installed ${missing[*]}"; CHANGED=1
fi

# ---------- PostgreSQL clients (every supported major, side by side)

# The engine runs the client tools of each source's own major version (D120):
# a newer pg_dump/pg_restore writes settings an older target refuses (17's
# transaction_timeout failed every restore into a version 16 target). PGDG
# installs them side by side in /usr/lib/postgresql/N/bin; the newest also
# serves Upwell's own commands through /usr/bin.
PG_CLIENT_MIN=17
PG_CLIENTS=(18 17 16 15 14)
# has_candidate: apt can install package $1. Not "apt-cache policy | grep -q":
# under pipefail, grep -q exits at its match and apt-cache, still writing the
# version table, dies of SIGPIPE, so the check failed with the package there.
has_candidate() { local out; out=$(apt-cache policy "$1" 2>/dev/null) || return 1; [[ $out =~ Candidate:\ [0-9] ]]; }
client_installed() { [[ $(dpkg-query -W -f='${Status}' "postgresql-client-$1" 2>/dev/null) == "install ok installed" ]]; }
client_major() { for v in "${PG_CLIENTS[@]}"; do client_installed "$v" && { echo "$v"; return; }; done; }
missing_clients=()
for v in "${PG_CLIENTS[@]}"; do client_installed "$v" || missing_clients+=("$v"); done
if [[ ${#missing_clients[@]} -eq 0 ]]; then say "postgresql clients" "unchanged (${PG_CLIENTS[*]})"
elif check; then would "postgresql clients" "add the PGDG repository if needed and install clients ${missing_clients[*]}"
else
  if ! has_candidate "postgresql-client-$PG_CLIENT_MIN"; then
    DEBIAN_FRONTEND=noninteractive apt-get install -y -qq postgresql-common >>"$LOGFILE" 2>&1 || fail "installing postgresql-common failed"
    # -y answers its prompt. Not "yes | ...": under pipefail, yes is killed by
    # SIGPIPE once the script exits, and the line failed after the
    # repository had been added.
    /usr/share/postgresql-common/pgdg/apt.postgresql.org.sh -y </dev/null >>"$LOGFILE" 2>&1 || fail "could not add the PGDG apt repository"
  fi
  added=(); unavailable=()
  for v in "${missing_clients[@]}"; do
    if has_candidate "postgresql-client-$v"; then
      DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "postgresql-client-$v" >>"$LOGFILE" 2>&1 || fail "installing postgresql-client-$v failed"
      added+=("$v")
    else
      unavailable+=("$v")
    fi
  done
  newest=""
  for v in "${PG_CLIENTS[@]}"; do client_installed "$v" && { newest=$v; break; }; done
  [[ -n $newest && $newest -ge $PG_CLIENT_MIN ]] || fail "no PostgreSQL client $PG_CLIENT_MIN or newer is available; apt-cache policy postgresql-client-18 shows what apt sees"
  say "postgresql clients" "installed ${added[*]:-none}${unavailable[*]:+ (not available from apt: ${unavailable[*]}; preflight blocks sources of those versions)}"; CHANGED=1
fi

# ---------- pgcopydb (pinned)

pgcopydb_version() {
  local b
  b=$(command -v /usr/local/bin/pgcopydb || command -v pgcopydb || true)
  [[ -n $b ]] || return 0
  "$b" --version 2>&1 | grep -oE 'pgcopydb version [^ ]+' | awk '{print $3}' | head -1
}
vge() { [[ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -1)" == "$2" ]]; }
cur=$(pgcopydb_version || true)
if [[ $cur == "$PGCOPYDB_BUILD" ]]; then say "pgcopydb" "unchanged ($cur)"
elif [[ $(engines_active) -gt 0 ]]; then fail "pgcopydb needs an update ($PGCOPYDB_BUILD, found ${cur:-none}) but engine units are running; finish or pause the migrations first (the engine is never swapped under a running copy)"
elif check; then would "pgcopydb" "build $PGCOPYDB_BUILD (found ${cur:-none})"
else
  # Always built from source: the packages (PGDG included) lack the fixes
  # in deploy/pgcopydb.
  say "pgcopydb" "building $PGCOPYDB_BUILD from source (found ${cur:-none})"
  dev=$(client_major); dev=${dev:-16}
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq git build-essential "postgresql-server-dev-$dev" libpq-dev libgc-dev libncurses-dev libedit-dev libssl-dev libkrb5-dev zlib1g-dev liblz4-dev libzstd-dev libxslt1-dev libselinux1-dev libpam0g-dev libsqlite3-dev libreadline-dev libnuma-dev >>"$LOGFILE" 2>&1 || fail "installing build dependencies for pgcopydb failed"
  # pgcopydb links every library PostgreSQL itself was built with (pg_config
  # --libs; PostgreSQL 18 added -lnuma). Name any the linker cannot find
  # before building, instead of failing at the link step.
  pgc=/usr/lib/postgresql/$dev/bin/pg_config
  [[ -x $pgc ]] || pgc=$(command -v pg_config || true)
  nolib=()
  for l in $("$pgc" --libs 2>/dev/null | grep -oE -- '-l[A-Za-z0-9_+]+' | sed 's/^-l//' | sort -u); do
    found=0
    for d in "$("$pgc" --libdir 2>/dev/null)" "$("$pgc" --pkglibdir 2>/dev/null)"; do
      [[ -n $d && ( -e $d/lib$l.so || -e $d/lib$l.a ) ]] && found=1
    done
    for ext in so a; do [[ $(gcc -print-file-name="lib$l.$ext") == /* ]] && found=1; done
    [[ $found -eq 1 ]] || nolib+=("$l")
  done
  [[ ${#nolib[@]} -eq 0 ]] || fail "building pgcopydb needs development files for: ${nolib[*]} (install the matching lib*-dev packages; pg_config --libs asks for them)"
  src=/usr/local/src/pgcopydb-$PGCOPYDB_BUILD
  rm -rf "$src"
  git clone -q --depth 1 --branch "$PGCOPYDB_TAG" https://github.com/dimitri/pgcopydb "$src" >>"$LOGFILE" 2>&1 || fail "cloning pgcopydb failed"
  for p in "$SELF_DIR"/pgcopydb/*.patch; do
    git -C "$src" apply "$p" >>"$LOGFILE" 2>&1 || fail "applying $(basename "$p") to pgcopydb $PGCOPYDB_TAG failed"
  done
  VERSION="$PGCOPYDB_BUILD" make -C "$src" -j"$(nproc)" >>"$LOGFILE" 2>&1 || fail "building pgcopydb failed (see $LOGFILE)"
  # Replace a link to a package's binary too (rm first: install would write through it).
  rm -f /usr/local/bin/pgcopydb
  install -m 0755 "$src/src/bin/pgcopydb/pgcopydb" /usr/local/bin/pgcopydb
  got=$(pgcopydb_version || true)
  [[ $got == "$PGCOPYDB_BUILD" ]] || fail "/usr/local/bin/pgcopydb reports version ${got:-unknown}, not $PGCOPYDB_BUILD"
  say "pgcopydb" "installed $got from source"
  CHANGED=1
fi
# The config names /usr/local/bin/pgcopydb; a pgcopydb that was already
# installed elsewhere (for example the PGDG package in /usr/bin) is linked there.
if [[ ! -x /usr/local/bin/pgcopydb ]]; then
  found=$(command -v pgcopydb || true)
  if [[ -z $found ]]; then
    if check; then would "pgcopydb link" "link /usr/local/bin/pgcopydb after installing it"; else fail "pgcopydb is not on the PATH after installing it"; fi
  elif check; then would "pgcopydb link" "link /usr/local/bin/pgcopydb to $found"
  else ln -sf "$found" /usr/local/bin/pgcopydb; say "pgcopydb link" "linked /usr/local/bin/pgcopydb to $found"; CHANGED=1
  fi
fi

# ---------- user and directories

if id upwell >/dev/null 2>&1; then say "service user" "unchanged"
elif check; then would "service user" "create upwell"
else useradd --system --home-dir "$DATA" --shell /usr/sbin/nologin upwell; say "service user" "created upwell"; CHANGED=1
fi
# The app reads its engine units' journal to explain failures before pgcopydb logs anything.
if id upwell >/dev/null 2>&1 && ! id -nG upwell | grep -qw systemd-journal; then
  if check; then would "service user" "add upwell to systemd-journal"; else usermod -aG systemd-journal upwell; say "service user" "added to systemd-journal"; CHANGED=1; fi
fi
dirs_ok=1
for d in "$DATA" "$DATA/runs" "$LOGD"; do [[ -d $d && $(stat -c %U "$d" 2>/dev/null) == upwell ]] || dirs_ok=0; done
[[ -d $ETC ]] || dirs_ok=0
if [[ $dirs_ok -eq 1 ]]; then say "directories" "unchanged"
elif check; then would "directories" "create $DATA, $LOGD, $ETC"
else
  install -d -o upwell -g upwell -m 0750 "$DATA" "$DATA/runs" "$LOGD"
  install -d -o root -g upwell -m 0750 "$ETC"
  say "directories" "created"; CHANGED=1
fi

# ---------- config (never overwritten)

if [[ -f $CFG ]]; then say "config" "unchanged ($CFG)"
elif check; then would "config" "write $CFG"
else
  cat >"$CFG" <<EOF
# Upwell configuration. install.sh writes this once and never overwrites it.
listen_address: 0.0.0.0
https_port: $PORT_DEFAULT
http_redirect: true
http_port: 80
data_dir: $DATA
log_dir: $LOGD
tls_cert: $ETC/tls/cert.pem
tls_key: $ETC/tls/key.pem
master_key: $ETC/master.key
setup_token_file: $DATA/setup-token
engine:
  runner: systemd
  pgcopydb: /usr/local/bin/pgcopydb
EOF
  chown root:upwell "$CFG"; chmod 0640 "$CFG"
  say "config" "written ($CFG)"; CHANGED=1
fi
PORT=$(awk '/^https_port:/ {print $2}' "$CFG" 2>/dev/null || echo $PORT_DEFAULT); PORT=${PORT:-$PORT_DEFAULT}

# ---------- binary

NEW=""
if [[ -n $BUNDLE ]]; then
  tmpd=$(mktemp -d); tar -xzf "$BUNDLE" -C "$tmpd"
  [[ -x $tmpd/upwell ]] || fail "the bundle has no upwell binary"
  if [[ -f $tmpd/manifest.json ]]; then
    want=$(jq -r '.components[] | select(.name=="upwell") | .sha256' "$tmpd/manifest.json")
    [[ -z $want || $want == "$(sha "$tmpd/upwell")" ]] || fail "the bundle's binary does not match its manifest checksum"
  fi
  ls "$tmpd"/*.deb >/dev/null 2>&1 && ! check && dpkg -i "$tmpd"/*.deb >>"$LOGFILE" 2>&1
  NEW=$tmpd/upwell
elif [[ -n $BINARY ]]; then
  NEW=$BINARY
else
  # Build from this checkout. The UI is committed prebuilt (internal/webui/dist).
  [[ -f $REPO/go.mod && -d $REPO/cmd/upwell ]] || fail "no --binary given and $REPO is not an Upwell checkout"
  # The build runs with GOTOOLCHAIN=local, so the Go found must be at least
  # the version go.mod asks for (an apt golang can be older).
  go_need=$(awk '$1 == "go" {print $2; exit}' "$REPO/go.mod")
  go_need=${go_need:-1.0}
  vge "$GO_VERSION" "$go_need" || fail "go.mod needs Go $go_need but this installer downloads Go $GO_VERSION; update GO_VERSION"
  go_ok() { local v; v=$("$1" env GOVERSION 2>/dev/null) || return 1; v=${v#go}; v=${v%%[!0-9.]*}; [[ -n $v ]] && vge "$v" "$go_need"; }
  GO=""
  for g in "$(command -v go || true)" /usr/local/go/bin/go; do
    if [[ -n $g && -x $g ]] && go_ok "$g"; then GO=$g; break; fi
  done
  if [[ -z $GO ]]; then
    old_go=$(command -v go || true)
    if [[ -n $old_go ]]; then say "go toolchain" "$old_go is $("$old_go" env GOVERSION 2>/dev/null || echo unknown), older than go.mod's $go_need"; fi
    if check; then would "go toolchain" "install Go $GO_VERSION to /usr/local/go to build Upwell"; GO=""
    else
      arch=$(dpkg --print-architecture)
      file="go$GO_VERSION.linux-$arch.tar.gz"
      # The checksum comes from go.dev's release list over TLS.
      sum=$(curl -fsSL "https://go.dev/dl/?mode=json&include=all" | jq -r --arg f "$file" '.[].files[] | select(.filename==$f) | .sha256' | sed -n 1p)
      [[ -n $sum ]] || fail "could not read the checksum for $file from go.dev"
      curl -fsSL -o /tmp/go.tgz "https://go.dev/dl/$file" || fail "downloading Go failed"
      echo "$sum  /tmp/go.tgz" | sha256sum -c --quiet - || fail "the Go download does not match its checksum"
      rm -rf /usr/local/go && tar -C /usr/local -xzf /tmp/go.tgz && rm -f /tmp/go.tgz
      GO=/usr/local/go/bin/go
      say "go toolchain" "installed $GO_VERSION"
    fi
  fi
  if [[ -n $GO ]]; then
    mkdir -p "$BUILD_CACHE"
    ver=$(cd "$REPO" && git describe --tags --always --dirty 2>/dev/null || echo dev)
    (cd "$REPO" && GOTOOLCHAIN=local GOCACHE=$BUILD_CACHE/cache GOMODCACHE=$BUILD_CACHE/mod CGO_ENABLED=0 \
      "$GO" build -trimpath -buildvcs=false -ldflags "-s -w -X main.Version=$ver" -o "$BUILD_CACHE/upwell" ./cmd/upwell) >>"$LOGFILE" 2>&1 || fail "building Upwell failed (see $LOGFILE)"
    NEW=$BUILD_CACHE/upwell
  fi
fi
if [[ -n $NEW ]]; then
  if [[ "$(sha "$NEW")" == "$(sha "$BIN")" ]]; then say "upwell binary" "unchanged ($($BIN version 2>/dev/null | awk '{print $2}'))"
  elif check; then would "upwell binary" "install $("$NEW" version | awk '{print $2}')"
  else
    install -m 0755 "$NEW" "$BIN.new"
    [[ -x $BIN ]] && cp -p "$BIN" "$BIN.prev"
    # Store schema changes are forward-only: keep a copy of the store first.
    if [[ -f $DATA/store.db ]]; then
      bak="$DATA/store.db.bak-$($BIN version 2>/dev/null | awk '{print $2}' || true)"
      [[ $bak != *- ]] || bak="${bak}prev"
      backup_store "$bak" || { rm -f "$BIN.new"; fail "could not back up $DATA/store.db; nothing was changed"; }
      say "store backup" "$bak"
    fi
    mv -f "$BIN.new" "$BIN"
    say "upwell binary" "installed $($BIN version | awk '{print $2}')"; CHANGED=1; RESTART=1
  fi
fi

# ---------- systemd units, polkit rule, log rotation

place() { # src dst mode label
  if cmp -s "$1" "$2"; then say "$4" "unchanged"; return; fi
  if check; then would "$4" "install $2"; return; fi
  install -m "$3" "$1" "$2"; say "$4" "installed $2"; CHANGED=1; RELOAD=1
}
place "$SELF_DIR/systemd/upwell.service" "$UNIT_DIR/upwell.service" 0644 "unit upwell.service"
place "$SELF_DIR/systemd/upwell-eng@.service" "$UNIT_DIR/upwell-eng@.service" 0644 "unit upwell-eng@.service"
place "$SELF_DIR/systemd/upwell-health.service" "$UNIT_DIR/upwell-health.service" 0644 "unit upwell-health.service"
place "$SELF_DIR/systemd/upwell-health.timer" "$UNIT_DIR/upwell-health.timer" 0644 "unit upwell-health.timer"
# Cluster firewall rules and the conntrack setting (D88): Upwell lists the
# clusters' addresses in $DATA/firewall/clusters; this root unit applies them.
place "$SELF_DIR/systemd/upwell-firewall.service" "$UNIT_DIR/upwell-firewall.service" 0644 "unit upwell-firewall.service"
place "$SELF_DIR/systemd/upwell-firewall.path" "$UNIT_DIR/upwell-firewall.path" 0644 "unit upwell-firewall.path"
mkdir -p /usr/local/lib/upwell
place "$SELF_DIR/firewall/upwell-firewall" /usr/local/lib/upwell/upwell-firewall 0755 "firewall helper"
place "$SELF_DIR/firewall/60-upwell-conntrack.conf" /etc/sysctl.d/60-upwell-conntrack.conf 0644 "conntrack setting"
place "$SELF_DIR/firewall/upwell-modules.conf" /etc/modules-load.d/upwell.conf 0644 "conntrack module at boot"
# Network diagnostics (D97): packet headers of the cluster connections.
place "$SELF_DIR/systemd/upwell-netcapture.service" "$UNIT_DIR/upwell-netcapture.service" 0644 "unit upwell-netcapture.service"
place "$SELF_DIR/netcapture/upwell-netcapture" /usr/local/lib/upwell/upwell-netcapture 0755 "capture helper"
mkdir -p "$(dirname "$POLKIT")"
place "$SELF_DIR/polkit/50-upwell.rules" "$POLKIT" 0644 "polkit rule"
place "$SELF_DIR/logrotate/upwell" "$LOGROTATE" 0644 "log rotation"
if [[ $RELOAD -eq 1 ]]; then systemctl daemon-reload; RESTART=1; fi
health_env="UPWELL_PORT=$PORT"
if [[ "$(cat $ETC/health.env 2>/dev/null)" != "$health_env" ]]; then
  if check; then would "health check" "write $ETC/health.env"; else echo "$health_env" >"$ETC/health.env"; say "health check" "port $PORT"; fi
fi

# ---------- key, certificate, setup token (never replaced)

if check; then
  [[ -f $ETC/master.key ]] && say "master key" "unchanged" || would "master key" "create $ETC/master.key"
  [[ -f $ETC/tls/cert.pem ]] && say "tls certificate" "unchanged" || would "tls certificate" "create a self-signed certificate"
else
  had_key=0; [[ -f $ETC/master.key ]] && had_key=1
  had_cert=0; [[ -f $ETC/tls/cert.pem ]] && had_cert=1
  out=$("$BIN" init --config "$CFG" 2>&1) || fail "upwell init: $out"
  log "$out"
  chown upwell:upwell "$ETC/master.key" && chmod 0600 "$ETC/master.key"
  install -d -o root -g upwell -m 0750 "$ETC/tls"
  chown upwell:upwell "$ETC/tls/key.pem" "$ETC/tls/cert.pem" && chmod 0600 "$ETC/tls/key.pem" && chmod 0644 "$ETC/tls/cert.pem"
  chown -R upwell:upwell "$DATA" "$LOGD"
  [[ $had_key -eq 1 ]] && say "master key" "unchanged" || { say "master key" "created"; CHANGED=1; }
  [[ $had_cert -eq 1 ]] && say "tls certificate" "unchanged" || { say "tls certificate" "created (self-signed)"; CHANGED=1; }
fi

# ---------- firewall: SSH and the HTTPS port only

# SSH may listen on another port than 22: ask sshd itself, then the ssh.socket
# unit (socket activation on Ubuntu 24.04), then the listening sockets. ufw is
# never enabled while the SSH port is unknown, so this cannot lock anyone out.
ports_of() { grep -oE '[0-9]+$' | sort -un | xargs; }
ssh_ports=$(sshd -T 2>/dev/null | awk '$1 == "port" {print $2}' | ports_of || true)
if [[ -z $ssh_ports ]]; then
  ssh_ports=$(systemctl show -p Listen ssh.socket 2>/dev/null | grep -oE ':[0-9]+ \(Stream\)' | grep -oE '[0-9]+' | ports_of || true)
fi
if [[ -z $ssh_ports ]]; then
  ssh_ports=$(ss -Hltnp 2>/dev/null | awk '/"sshd"/ {print $4}' | ports_of || true)
fi
ssh_unknown=0
if [[ -z $ssh_ports ]]; then
  if ss -Hltn 2>/dev/null | awk '{print $4}' | grep -qE ':22$'; then ssh_ports=22
  elif command -v sshd >/dev/null 2>&1; then ssh_unknown=1
  fi
fi
need=()
st=$(ufw status 2>/dev/null || true)
for p in $ssh_ports; do
  if [[ $p == 22 ]]; then grep -qE '^(22|OpenSSH)(/tcp)? +ALLOW' <<<"$st" || need+=("22/tcp")
  else grep -qE "^$p(/tcp)? +ALLOW" <<<"$st" || need+=("$p/tcp")
  fi
done
grep -qE "^$PORT/tcp +ALLOW" <<<"$st" || need+=("$PORT/tcp")
if grep -q 'http_redirect: true' "$CFG" 2>/dev/null; then grep -qE '^80/tcp +ALLOW' <<<"$st" || need+=("80/tcp"); fi
active=1; grep -q 'Status: active' <<<"$st" || active=0
if [[ $active -eq 0 && $ssh_unknown -eq 1 ]]; then
  say "firewall" "not enabled: could not find sshd's port (sshd -T failed) and SSH is not on 22; allow your SSH port with ufw, then run install.sh again"
elif [[ ${#need[@]} -eq 0 && $active -eq 1 ]]; then say "firewall" "unchanged (ssh ${ssh_ports:-unknown})"
elif check; then would "firewall" "allow ${need[*]:-nothing new}$([[ $active -eq 0 ]] && echo ' and enable ufw')"
else
  for r in "${need[@]}"; do ufw allow "$r" >>"$LOGFILE" 2>&1 || fail "ufw allow $r failed"; done
  if [[ $active -eq 0 ]]; then ufw --force enable >>"$LOGFILE" 2>&1 || fail "ufw enable failed"; fi
  say "firewall" "allowed ${need[*]:-existing rules} (ssh ${ssh_ports:-none}); ufw active"; CHANGED=1
fi

# ---------- conntrack and cluster rules (D88)

liberal=$(cat /proc/sys/net/netfilter/nf_conntrack_tcp_be_liberal 2>/dev/null || echo "")
if [[ $liberal == 1 ]]; then say "conntrack" "unchanged (nf_conntrack_tcp_be_liberal = 1)"
elif check; then would "conntrack" "set nf_conntrack_tcp_be_liberal = 1 (was ${liberal:-not loaded})"
else
  modprobe nf_conntrack >>"$LOGFILE" 2>&1 || true
  sysctl -q -p /etc/sysctl.d/60-upwell-conntrack.conf >>"$LOGFILE" 2>&1 || fail "setting net.netfilter.nf_conntrack_tcp_be_liberal failed"
  say "conntrack" "nf_conntrack_tcp_be_liberal = 1 (was ${liberal:-not loaded})"; CHANGED=1
fi
if ! check; then
  install -d -m 0750 -o upwell -g upwell "$DATA/firewall"
  touch "$DATA/firewall/clusters" && chown upwell:upwell "$DATA/firewall/clusters"
  systemctl enable --now upwell-firewall.path >>"$LOGFILE" 2>&1 || fail "enabling upwell-firewall.path failed"
  systemctl start upwell-firewall.service >>"$LOGFILE" 2>&1 || fail "upwell-firewall.service failed: journalctl -u upwell-firewall -n 20"
  say "cluster firewall" "$(grep -c '^allowed' "$DATA/firewall/status" 2>/dev/null || echo 0) cluster address(es) allowed"
fi

# ---------- network diagnostics (D97)

if check; then
  systemctl is-active upwell-netcapture.service >/dev/null 2>&1 && say "network capture" "unchanged (running)" || would "network capture" "enable and start upwell-netcapture.service"
else
  install -d -m 0750 -o upwell -g upwell "$DATA/diag" "$DATA/diag/capture" "$DATA/diag/net"
  systemctl enable upwell-netcapture.service >>"$LOGFILE" 2>&1 || fail "enabling upwell-netcapture.service failed"
  # Restarted so a changed helper takes effect; it captures headers only.
  systemctl restart upwell-netcapture.service >>"$LOGFILE" 2>&1 || fail "upwell-netcapture.service failed: journalctl -u upwell-netcapture -n 20"
  say "network capture" "running (headers of SYN, FIN, RST, zero-window and ICMP packets to the clusters; $DATA/diag/capture)"
fi

# ---------- service

if check; then
  systemctl is-enabled upwell.service >/dev/null 2>&1 && say "service" "unchanged" || would "service" "enable and start upwell.service"
  echo
  [[ $CHANGED -eq 0 ]] && echo "Nothing would change." || echo "Run without --check to apply."
  exit 0
fi
if ! systemctl is-enabled upwell.service >/dev/null 2>&1 || ! systemctl is-enabled upwell-health.timer >/dev/null 2>&1; then
  systemctl enable upwell.service upwell-health.timer >>"$LOGFILE" 2>&1; CHANGED=1
fi
if ! systemctl is-active upwell.service >/dev/null 2>&1; then
  "$BIN" selftest --config "$CFG" >>"$LOGFILE" 2>&1 || fail "upwell selftest failed (see $LOGFILE)"
  systemctl start upwell.service upwell-health.timer || fail "upwell.service did not start: journalctl -u upwell -n 50"
  say "service" "started"; CHANGED=1
elif [[ $RESTART -eq 1 ]]; then
  "$BIN" selftest --config "$CFG" >>"$LOGFILE" 2>&1 || { [[ -x $BIN.prev ]] && mv -f "$BIN.prev" "$BIN"; fail "the new binary failed its selftest; the previous binary was restored"; }
  systemctl restart upwell.service || fail "upwell.service did not restart: journalctl -u upwell -n 50"
  say "service" "restarted (engine units keep running)"
else
  say "service" "unchanged (running)"
fi
systemctl is-active upwell-health.timer >/dev/null 2>&1 || systemctl start upwell-health.timer

# Wait for readiness.
for _ in $(seq 1 60); do curl -fsk --max-time 2 "https://127.0.0.1:$PORT/readyz" >/dev/null 2>&1 && break; sleep 1; done

jq -n --arg upwell "$($BIN version | awk '{print $2}')" --arg sha "$(sha "$BIN")" --arg pgcopydb "$(pgcopydb_version)" --arg pg "$(client_major)" --arg at "$(date -u +%FT%TZ)" \
  '{installed_at: $at, components: [{name: "upwell", version: $upwell, sha256: $sha}, {name: "pgcopydb", version: $pgcopydb}, {name: "postgresql-client", version: $pg}]}' >"$STATE.tmp"
if ! cmp -s <(jq 'del(.installed_at)' "$STATE.tmp") <(jq 'del(.installed_at)' "$STATE" 2>/dev/null); then mv -f "$STATE.tmp" "$STATE"; chown upwell:upwell "$STATE"; else rm -f "$STATE.tmp"; fi

# ---------- summary

ip=$(curl -fs --max-time 2 http://169.254.169.254/metadata/v1/interfaces/public/0/ipv4/address 2>/dev/null || hostname -I | awk '{print $1}')
fp=$(openssl x509 -in "$ETC/tls/cert.pem" -noout -fingerprint -sha256 2>/dev/null | cut -d= -f2)
echo
[[ $CHANGED -eq 0 ]] && echo "Everything is up to date; nothing changed."
echo "Upwell:       https://$ip$([[ $PORT != 443 ]] && echo ":$PORT")/"
echo "Certificate:  SHA-256 $fp"
# The token is wherever the config says (setup_token_file), else under data_dir.
token_file=$(awk '/^setup_token_file:/ {print $2; exit}' "$CFG" 2>/dev/null | tr -d "\"'" || true)
if [[ -z $token_file ]]; then
  data_dir=$(awk '/^data_dir:/ {print $2; exit}' "$CFG" 2>/dev/null | tr -d "\"'" || true)
  token_file=${data_dir:-$DATA}/setup-token
fi
if [[ -f $token_file ]]; then
  echo "First sign-in: open the URL, check the fingerprint above, and use this setup token:"
  echo "               $(cat "$token_file")"
fi
echo "Logs:         journalctl -u upwell -f   and   $LOGD/"
