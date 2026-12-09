//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/pagombin/upwell/internal/pgpack"
)

// D119: pg_cron lives in pg_catalog on DigitalOcean clusters. Before
// creating an extension on the target, Upwell ran CREATE SCHEMA IF NOT
// EXISTS for its schema, which PostgreSQL refuses for any pg_ name, so the
// database failed with "unacceptable schema name" before the extension's own
// creation could even be tried. An extension in an existing schema must go
// straight to CREATE EXTENSION.
func TestExtensionInPgCatalog(t *testing.T) {
	db := uniq("it_extcat")
	seedDB(t, db, 10)
	superSQL(t, srcPort, db, "CREATE EXTENSION pg_trgm SCHEMA pg_catalog")
	dropDB(t, db+"_t")
	exec1(t, dstConn, "defaultdb", "CREATE DATABASE "+db+"_t")
	t.Cleanup(func() { dropDB(t, db+"_t") })
	_, err := pgpack.EnsureExtensions(context.Background(), srcConn.WithDB(db), dstConn.WithDB(db+"_t"))
	if err != nil && strings.Contains(err.Error(), "unacceptable schema name") {
		t.Fatalf("the schema step failed for pg_catalog: %v", err)
	}
	t.Logf("result: %v", err)
}
