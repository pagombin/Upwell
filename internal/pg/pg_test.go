package pg

import (
	"errors"
	"strings"
	"testing"
)

func TestLSN(t *testing.T) {
	v, err := ParseLSN("16/B374D848")
	if err != nil || FormatLSN(v) != "16/B374D848" {
		t.Fatalf("round trip: %v %s", err, FormatLSN(v))
	}
	if _, err := ParseLSN("nonsense"); err == nil {
		t.Fatal("bad LSN accepted")
	}
	if d := LSNDiff("0/2000", "0/1000"); d != 0x1000 {
		t.Fatalf("diff %d", d)
	}
	if d := LSNDiff("1/0", "0/FFFFFFFF"); d != 1 {
		t.Fatalf("diff across the high word %d", d)
	}
	if d := LSNDiff("0/1000", "0/2000"); d != 0 {
		t.Fatalf("negative diff should be 0, got %d", d)
	}
	if !LSNGreaterOrEqual("0/2000", "0/2000") || LSNGreaterOrEqual("0/1FFF", "0/2000") || LSNGreaterOrEqual("bad", "0/0") {
		t.Fatal("LSNGreaterOrEqual")
	}
}

func TestValidDBName(t *testing.T) {
	for _, ok := range []string{"defaultdb", "orders_2024", "db-with-dash", strings.Repeat("a", 63)} {
		if !ValidDBName(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", strings.Repeat("a", 64), "x;DROP DATABASE y", "a b", "quote'name", `dq"name`, "--host"} {
		if ValidDBName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestQuote(t *testing.T) {
	if QuoteIdent(`we"ird`) != `"we""ird"` {
		t.Fatal(QuoteIdent(`we"ird`))
	}
	if QuoteLiteral("it's") != "'it''s'" {
		t.Fatal(QuoteLiteral("it's"))
	}
}

func TestExplainStartupParameter(t *testing.T) {
	err := Explain(errors.New("failed to connect to `user=doadmin database=defaultdb`: 159.89.220.21:5432: server error: FATAL: unsupported startup parameter: statement_timeout (SQLSTATE 08P01)"))
	if strings.Contains(err.Error(), "did not answer in time") || !strings.Contains(err.Error(), "pooler") {
		t.Fatalf("explained as %q", err)
	}
	if err := Explain(errors.New("dial tcp 10.0.0.1:5432: i/o timeout")); !strings.Contains(err.Error(), "did not answer in time") {
		t.Fatalf("a real timeout explained as %q", err)
	}
}

// D130: the Anco target's pooler answered "bouncer config error" for every
// database it did not know; PgBouncer without auth_user answers "no such
// database". PostgreSQL's own "does not exist" is not a pooler.
func TestPoolerRefusal(t *testing.T) {
	for msg, want := range map[string]bool{
		"failed to connect to `user=doadmin database=bluebarrydb`: 10.0.0.5:25061 (10.0.0.5): server error: FATAL: bouncer config error (SQLSTATE 08P01)": true,
		"failed to connect to `user=doadmin database=x`: 127.0.0.1:6436 (127.0.0.1): server error: FATAL: no such database: x (SQLSTATE 08P01)":           true,
		"failed to connect to `user=doadmin database=x`: server error: FATAL: database \"x\" does not exist (SQLSTATE 3D000)":                             false,
		"server error: FATAL: unsupported startup parameter: statement_timeout (SQLSTATE 08P01)":                                                          false,
	} {
		if got := PoolerRefusal(errors.New(msg)); got != want {
			t.Errorf("%s: %v, want %v", msg, got, want)
		}
		if got := strings.Contains(Explain(errors.New(msg)).Error(), PoolerAdvice); got != want {
			t.Errorf("Explain(%s) names the direct primary: %v, want %v", msg, got, want)
		}
	}
}
