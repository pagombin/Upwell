//go:build integration

package integration

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pagombin/upwell/internal/pg"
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

// D119: Restart from zero empties the target database by dropping every
// relation that also exists on the source. Objects of an extension, such as
// pg_buffercache's view, exist on both sides, and dropping one is refused:
// the restart failed before it began. They must not be listed.
func TestRestartCleanupSkipsExtensionObjects(t *testing.T) {
	db := uniq("it_extrel")
	seedDB(t, db, 10)
	superSQL(t, srcPort, db, "CREATE EXTENSION pg_buffercache")
	ctx := context.Background()
	c, err := pg.Connect(ctx, srcConn.WithDB(db), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	naive, _ := pg.QueryStrings(ctx, c, `SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind IN ('r','p','v','m','S','f') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%'`)
	if !slices.Contains(naive, "public.pg_buffercache") {
		t.Fatalf("the old query does not list the extension's view, so this test shows nothing: %v", naive)
	}
	for _, target := range []bool{false, true} {
		rels, err := pgpack.MigratedRelations(ctx, c, target)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(rels, ",")
		if strings.Contains(joined, "pg_buffercache") || !strings.Contains(joined, "public.orders") {
			t.Fatalf("target=%v: %v", target, rels)
		}
	}
}
