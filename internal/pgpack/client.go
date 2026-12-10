package pgpack

import (
	"os"
	"path/filepath"
	"strconv"
)

// ClientRoot holds one directory of PostgreSQL client tools per major
// version, as the PGDG packages install them (/usr/lib/postgresql/16/bin).
var ClientRoot = "/usr/lib/postgresql"

// ClientDirFor picks the client tools the engine uses for a source of major
// version srcMajor (D120): that major's own, else the oldest newer one
// installed. pg_dump cannot read a newer server, and a newer pg_dump and
// pg_restore write settings an older target refuses (PostgreSQL 17's
// transaction_timeout made a version 16 target fail every schema restore
// once the installer put client 18 first on the PATH). The source's own
// version restores into any target of that version or newer, which
// preflight already requires.
func ClientDirFor(srcMajor int) (dir string, major int, ok bool) {
	for m := srcMajor; m <= srcMajor+10; m++ {
		d := filepath.Join(ClientRoot, strconv.Itoa(m), "bin")
		complete := true
		for _, tool := range []string{"pg_config", "psql", "pg_dump", "pg_dumpall", "pg_restore"} {
			if _, err := os.Stat(filepath.Join(d, tool)); err != nil {
				complete = false
				break
			}
		}
		if complete {
			return d, m, true
		}
	}
	return "", 0, false
}
