package orch

import (
	"strings"
	"testing"
	"time"
)

// The droplet's base copy failure (2026-10-11): the target connection was
// lost in the middle of a COPY, then pgcopydb's error handling logged more
// errors, the last of which ("Failed to close snapshot ... on (null)") was
// what Upwell showed.
func TestRootCauseOfDropletFailure(t *testing.T) {
	var c classes
	for _, m := range []string{
		"[TARGET 0] SSL error: unexpected eof while reading",
		"[TARGET 0] Context: Failed to copy data to target",
		"Failed to copy data for table with oid 17013 and part number 0, see above for details",
		"BUG: call to pgsql_commit() without holding an open multi statement connection",
		`Failed to close snapshot "0000034B-00000005-1" on "(null)"`,
	} {
		c.lastError = m
		c.note(m)
	}
	got := c.rootCause()
	for _, want := range []string{"connection to the target was closed", "table with oid 17013", "SSL error: unexpected eof while reading"} {
		if !strings.Contains(got, want) {
			t.Errorf("root cause %q does not contain %q", got, want)
		}
	}
	if strings.Contains(got, "close snapshot") {
		t.Errorf("root cause still names the follow-on error: %q", got)
	}
}

func TestRootCauseFirstError(t *testing.T) {
	var c classes
	for _, m := range []string{"Failed to create index foo: out of memory", "Terminating all processes in our process group"} {
		c.lastError = m
		c.note(m)
	}
	if got := c.rootCause(); !strings.HasPrefix(got, "Failed to create index foo: out of memory") {
		t.Fatalf("root cause %q", got)
	}
}

// The droplet's 240 GB base copy (2026-10-16): both CREATE INDEX connections
// timed out. libpq's error lines carry no [TARGET] prefix; only the lines
// after them do. Upwell missed the lost connection, so no incident report
// was written and the reason named only "Failed to get async query results".
func TestRootCauseOfIndexConnectionTimeout(t *testing.T) {
	var c classes
	for _, m := range []string{
		"Failed to get async query results:",
		"could not receive data from server: Connection timed out",
		"SSL SYSCALL error: Connection timed out",
		"[TARGET 0] connection pointer is NULL",
		"[TARGET 0] SQL query: CREATE INDEX fkey_stock_27 ON public.stock7 USING btree (s_i_id);",
		"[TARGET 0] SQL params:",
		"Failed to create index with oid 17132, see above for details",
	} {
		c.lastError = m
		c.note(m)
	}
	if c.connLost != "target" {
		t.Fatalf("lost connection not detected: %+v", c)
	}
	got := c.rootCause()
	for _, want := range []string{"connection to the target was closed", "creating index fkey_stock_27 on public.stock7", "Connection timed out"} {
		if !strings.Contains(got, want) {
			t.Errorf("root cause %q does not contain %q", got, want)
		}
	}
}

// Full suite, 2026-12-10: the target restarted during the base copy, and
// the first error pgcopydb logged was pg_restore's failed reconnect. That
// line has no [TARGET] prefix, so Upwell missed the lost connection and the
// reason did not say the target had restarted. pg_restore only ever
// connects to the target (pg_dump to the source). The reason names the step
// too: on a small table the cut lands on the post-data restore.
func TestRootCauseOfRestoreConnectionRefused(t *testing.T) {
	for _, tc := range []struct{ line, side, step string }{
		{`pg_restore: error: connection to server at "127.0.0.1", port 57016 failed: Connection refused`, "target", "while pg_restore was restoring the schema"},
		{`pg_restore: error: could not execute query: server closed the connection unexpectedly`, "target", "while pg_restore was restoring the schema"},
		{`pg_restore: error: could not execute query: FATAL:  terminating connection due to administrator command`, "target", "while pg_restore was restoring the schema"},
		{`pg_dump: error: connection to server at "10.0.0.5", port 25060 failed: Connection refused`, "source", "while pg_dump was dumping the schema"},
	} {
		var c classes
		for _, m := range []string{tc.line, "Terminating all processes in our process group"} {
			c.lastError = m
			c.note(m)
		}
		if c.connLost != tc.side {
			t.Errorf("%q: lost connection side %q, want %q", tc.line, c.connLost, tc.side)
		}
		if got := c.rootCause(); !strings.Contains(got, "connection to the "+tc.side+" was closed") || !strings.Contains(got, tc.step) {
			t.Errorf("%q: root cause %q", tc.line, got)
		}
	}
}

// Full suite, 2026-12-10: a server process on the target was killed 43 s
// after the whole server had restarted. Upwell counted a checkpointer start
// within a minute of the postmaster's as the server's own start and said
// the server neither restarted nor reset its connections.
func TestServerEventCrashSoonAfterRestart(t *testing.T) {
	up := time.Date(2026, 12, 10, 16, 58, 6, 0, time.UTC)
	att := up.Add(30 * time.Second)
	reinit := up.Add(43 * time.Second)
	if got := serverEvent(up, &reinit, att); got != "crash" {
		t.Fatalf("crash 43 s after a restart judged %q", got)
	}
	// A restart during the attempt: the checkpointer starts with it.
	up2 := att.Add(10 * time.Second)
	ck := up2.Add(5 * time.Millisecond)
	if got := serverEvent(up2, &ck, att); got != "restart" {
		t.Fatalf("restart judged %q", got)
	}
	// Neither: both started before the attempt.
	ck0 := up.Add(time.Millisecond)
	if got := serverEvent(up, &ck0, att); got != "" {
		t.Fatalf("no event judged %q", got)
	}
	if got := serverEvent(up, nil, att); got != "" {
		t.Fatalf("no checkpointer row judged %q", got)
	}
}

// Full suite, 2026-12-10: the target restarted while the engine ran its
// VACUUM ANALYZE after a table's copy; the reason did not say so.
func TestRootCauseOfVacuumConnectionLost(t *testing.T) {
	var c classes
	for _, m := range []string{
		"[TARGET 14048] FATAL:  terminating connection due to administrator command",
		"[Postgres] server closed the connection unexpectedly",
		"[TARGET 0] connection pointer is NULL",
		"[TARGET 0] SQL query: VACUUM ANALYZE public.orders",
		"[TARGET 0] SQL params: ",
		"Failed to vacuum table with oid 4524000, see above for details",
		"Failed to COPY the data, see above for details",
	} {
		c.lastError = m
		c.note(m)
	}
	if got := c.rootCause(); !strings.Contains(got, "connection to the target was closed") || !strings.Contains(got, "while running VACUUM ANALYZE on public.orders") {
		t.Fatalf("root cause %q", got)
	}
}
