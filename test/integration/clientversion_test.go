//go:build integration

package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pagombin/upwell/internal/orch"
)

// D120: the engine took pg_dump and pg_restore from the PATH, where the
// installer puts the newest client. Client 17 and later write
// transaction_timeout into the schema restore, so every migration into a
// PostgreSQL 16 target failed before copying anything. The engine must use
// the source's own client version.
func TestEngineUsesSourceClientVersion(t *testing.T) {
	e := newEnv(t, "", orch.TestHooks{})
	db := uniq("it_clientver")
	id := streamingMigration(t, e, "Client version", db)
	major := strings.SplitN(q(t, srcConn, "defaultdb", `SELECT current_setting('server_version_num')`), "", 3)[0:2]
	want := fmt.Sprintf("/usr/lib/postgresql/%s/bin/pg_dump", strings.Join(major, ""))
	log, err := os.ReadFile(filepath.Join(e.Cfg.RunsDir(), e.db(id, db).Instance, "engine.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), want+" ") {
		var used string
		for _, l := range strings.Split(string(log), "\n") {
			if strings.Contains(l, "pg_dump -Fc") {
				used = l
				break
			}
		}
		t.Fatalf("the engine did not run %s: %s", want, used)
	}
	e.abortAndClean(id, "Client version")
}
