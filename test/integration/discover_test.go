//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/pagombin/upwell/internal/pgpack"
)

// D117: a migration user that may not connect to every database (a new
// user on a DigitalOcean cluster cannot reach its internal databases) got
// an empty database list: the size of every database was read in one query,
// and one refused database failed it. The others must be listed, and the
// refused one shown with the reason.
func TestDiscoverWithUnreachableDatabase(t *testing.T) {
	db := uniq("it_discover")
	seedDB(t, db, 100)
	blocked := uniq("it_noconnect")
	dropDB(t, blocked)
	superSQL(t, srcPort, "postgres", "CREATE DATABASE "+blocked)
	t.Cleanup(func() { dropDB(t, blocked) })
	superSQL(t, srcPort, "postgres", "REVOKE CONNECT ON DATABASE "+blocked+" FROM PUBLIC")
	superSQL(t, srcPort, "postgres", "DROP ROLE IF EXISTS it_migrator")
	superSQL(t, srcPort, "postgres", "CREATE ROLE it_migrator LOGIN REPLICATION PASSWORD '"+password+"'")
	superSQL(t, srcPort, "postgres", "GRANT pg_read_all_data TO it_migrator")
	t.Cleanup(func() {
		superSQL(t, srcPort, "postgres", "REVOKE ALL ON DATABASE "+db+" FROM it_migrator")
		superSQL(t, srcPort, "postgres", "DROP ROLE IF EXISTS it_migrator")
	})
	src := srcConn
	src.User = "it_migrator"
	found, err := pgpack.Discover(context.Background(), src, dstConn)
	if err != nil {
		t.Fatalf("discovery failed: %v", err)
	}
	var sawDB, sawBlocked bool
	for _, d := range found {
		switch d.Name {
		case db:
			sawDB = true
			if !d.Include || d.SizeBytes <= 0 {
				t.Errorf("%s: include %v, size %d, skip %q", db, d.Include, d.SizeBytes, d.SkipReason)
			}
		case blocked:
			sawBlocked = true
			if d.Include || !strings.Contains(d.SkipReason, "cannot connect") {
				t.Errorf("%s: include %v, skip %q; want it skipped with the reason", blocked, d.Include, d.SkipReason)
			}
		}
	}
	if !sawDB || !sawBlocked {
		t.Fatalf("listed %v %v of %d databases", sawDB, sawBlocked, len(found))
	}
}
