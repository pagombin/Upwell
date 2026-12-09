#!/bin/bash
# provider-extensions.sh: make the local clusters install extensions the way
# managed platforms do (D121). DigitalOcean lets doadmin create pg_buffercache
# and pg_stat_statements, which are not trusted upstream: the platform
# installs them as a superuser, so their functions and views belong to the
# superuser, not to the migration user. Marking them trusted reproduces that:
# a non-superuser may create them, and their objects belong to the bootstrap
# superuser. Run as root; affects every installed PostgreSQL version.
set -euo pipefail
for d in /usr/share/postgresql/*/extension; do
  for ext in pg_buffercache pg_stat_statements; do
    f="$d/$ext.control"
    [[ -f $f ]] || continue
    grep -q '^trusted' "$f" || echo "trusted = true" >>"$f"
  done
done
echo "marked trusted: pg_buffercache, pg_stat_statements"
