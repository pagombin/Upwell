package orch

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pagombin/upwell/internal/engine"
	"github.com/pagombin/upwell/internal/logx"
)

// classes accumulates what the log of the current attempt says.
type classes struct {
	errors         int
	warnings       int
	lastError      string
	slotLost       bool
	changesLost    bool // D108: the CDC file the target's origin points into is gone
	baseCopyFailed bool
	permanent      bool
	endposReached  bool
	// engineLock: pgcopydb's own SQLite catalog was locked by another of its
	// processes (F12), an engine-internal transient failure.
	engineLock bool
	// fatal or applyGone during streaming: pgcopydb gave up (or its apply
	// process exited) while other processes, such as receive, which ignores
	// SIGTERM (F3), keep the unit looking alive. Nothing is applied any more.
	fatal     bool
	applyGone bool
	// firstError is the attempt's first error line: when pgcopydb fails, its
	// own error handling often logs more errors after the real one (on the
	// droplet: "Failed to close snapshot" after a lost target connection).
	firstError string
	// connLost names a connection that closed under the engine ("source" or
	// "target"), with the error; failedTable is the table being copied.
	connLost, connLostMsg string
	failedTable           string
	failedOID             string
	// pendingLost: a connection error libpq logged without the side, which
	// the next [SOURCE]/[TARGET] line names (D101). failedIndex: the CREATE
	// INDEX the lost connection was running.
	pendingLost string
	failedIndex string
	// failedVacuum: the table whose VACUUM ANALYZE the lost connection ran.
	failedVacuum string
}

var (
	connLostRe    = regexp.MustCompile(`^\[(SOURCE|TARGET)[^\]]*\] (.*(SSL error|SSL SYSCALL|server closed the connection|could not receive data from server|could not send data to server|unexpected eof|terminating connection|connection to server .* failed|no connection to the server).*)$`)
	failedTableRe = regexp.MustCompile(`Failed to copy data for table with oid (\d+)`)
	bareLostRe    = regexp.MustCompile(`^(SSL error|SSL SYSCALL|server closed the connection|could not receive data from server|could not send data to server|unexpected eof|terminating connection|no connection to the server)`)
	sideRe        = regexp.MustCompile(`^\[(SOURCE|TARGET)[^\]]*\] `)
	// pg_restore connects only to the target and pg_dump only to the
	// source; their lines carry no [TARGET]/[SOURCE] prefix. Only transport
	// failures count: a refused password is not a lost connection.
	dumpLostRe  = regexp.MustCompile(`^(pg_restore|pg_dump): (?:error: )?(.*(Connection refused|server closed the connection|could not receive data from server|could not send data to server|SSL error|SSL SYSCALL|unexpected eof|terminating connection|Connection timed out|no connection to the server).*)$`)
	vacuumSQLRe = regexp.MustCompile(`^\[TARGET[^\]]*\] SQL query: VACUUM (?:\(?ANALYZE\)? )?(\S+)`)
	indexSQLRe  = regexp.MustCompile(`^\[TARGET[^\]]*\] SQL query: CREATE (?:UNIQUE )?INDEX (?:IF NOT EXISTS )?(\S+) ON (?:ONLY )?(\S+)`)
)

// note records one error line.
func (c *classes) note(msg string) {
	if c.firstError == "" {
		c.firstError = msg
	}
	if m := connLostRe.FindStringSubmatch(msg); m != nil && c.connLost == "" {
		c.connLost, c.connLostMsg = strings.ToLower(m[1]), m[2]
	}
	if m := dumpLostRe.FindStringSubmatch(msg); m != nil && c.connLost == "" {
		c.connLost, c.connLostMsg = "target", m[1]+": "+m[2]
		if m[1] == "pg_dump" {
			c.connLost = "source"
		}
	}
	if bareLostRe.MatchString(msg) && c.pendingLost == "" {
		c.pendingLost = msg
	}
	if m := sideRe.FindStringSubmatch(msg); m != nil && c.pendingLost != "" && c.connLost == "" {
		c.connLost, c.connLostMsg = strings.ToLower(m[1]), c.pendingLost
	}
	if m := indexSQLRe.FindStringSubmatch(msg); m != nil && c.connLost != "" && c.failedIndex == "" {
		c.failedIndex = "index " + m[1] + " on " + m[2]
	}
	if m := vacuumSQLRe.FindStringSubmatch(msg); m != nil && c.connLost != "" && c.failedVacuum == "" {
		c.failedVacuum = m[1]
	}
	if m := failedTableRe.FindStringSubmatch(msg); m != nil && c.failedTable == "" {
		c.failedTable = "table with oid " + m[1]
		c.failedOID = m[1]
	}
}

// rootCause is the reason to show for a failed attempt: a lost connection
// first, else the first error (with the last one when they differ).
func (c classes) rootCause() string {
	if c.connLost != "" {
		return c.connLostSummary("") + ". Something between this droplet and the " + c.connLost + " (a proxy or load balancer, a failover or a restart) ended it; pgcopydb does not retry a table, so the copy must restart"
	}
	if c.firstError != "" && c.firstError != c.lastError {
		return c.firstError + " (later: " + c.lastError + ")"
	}
	return c.lastError
}

// connLostSummary says which connection closed, during which table (table,
// when given, replaces the oid with its name and size), and the error.
func (c classes) connLostSummary(table string) string {
	during := ""
	if table == "" {
		table = c.failedTable
	}
	if table != "" {
		during = " while copying " + table
	} else if c.failedIndex != "" {
		during = " while creating " + c.failedIndex
	} else if c.failedVacuum != "" {
		during = " while running VACUUM ANALYZE on " + c.failedVacuum + " after its copy"
	} else if strings.HasPrefix(c.connLostMsg, "pg_restore:") {
		during = " while pg_restore was restoring the schema on the target (tables, or indexes and constraints after the copy)"
	} else if strings.HasPrefix(c.connLostMsg, "pg_dump:") {
		during = " while pg_dump was dumping the schema from the source"
	}
	return fmt.Sprintf("the connection to the %s was closed under the engine%s (%s)", c.connLost, during, c.connLostMsg)
}

type tailer struct {
	migration, db string
	file          string
	attempt       int
	offset        int64
	inode         uint64
	cls           classes
	// since: lines the engine wrote before the current attempt started (the
	// tail of a stopped run, read late) are indexed but never classified
	// against the new attempt.
	since time.Time
}

type tailers struct {
	o  *Orchestrator
	mu sync.Mutex
	m  map[string]*tailer
}

func newTailers(o *Orchestrator) *tailers { return &tailers{o: o, m: map[string]*tailer{}} }

func key(m, d string) string { return m + "\x00" + d }

// attach starts (or keeps) following file for a database. A new attempt
// number resets the classification.
func (t *tailers) attach(migration, db, file string, attempt int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := key(migration, db)
	if tl, ok := t.m[k]; ok && tl.file == file {
		if tl.attempt != attempt {
			tl.attempt = attempt
			tl.cls = classes{}
			tl.since = time.Now().Add(-2 * time.Second)
		}
		return
	}
	tl := &tailer{migration: migration, db: db, file: file, attempt: attempt, since: time.Now().Add(-2 * time.Second)}
	var inode int64
	t.o.st.DB.QueryRow(`SELECT inode, offset FROM log_offsets WHERE file=?`, file).Scan(&inode, &tl.offset)
	tl.inode = uint64(inode)
	t.m[k] = tl
}

func (t *tailers) reset(migration, db string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if tl, ok := t.m[key(migration, db)]; ok {
		tl.cls = classes{}
		tl.since = time.Now().Add(-2 * time.Second)
	}
}

// poll reads new lines, indexes them and returns the attempt's classes.
func (t *tailers) poll(migration, db string) classes {
	t.mu.Lock()
	tl, ok := t.m[key(migration, db)]
	t.mu.Unlock()
	if !ok {
		return classes{}
	}
	t.read(tl)
	t.mu.Lock()
	defer t.mu.Unlock()
	return tl.cls
}

func (t *tailers) read(tl *tailer) {
	f, err := os.Open(tl.file)
	if err != nil {
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return
	}
	var ino uint64
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		ino = st.Ino
	}
	if (tl.inode != 0 && ino != tl.inode) || fi.Size() < tl.offset {
		tl.offset = 0 // rotated or truncated
	}
	tl.inode = ino
	if fi.Size() == tl.offset {
		return
	}
	if _, err := f.Seek(tl.offset, io.SeekStart); err != nil {
		return
	}
	r := bufio.NewReaderSize(f, 64*1024)
	eng := t.o.eng
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			break // partial last line: read it next time
		}
		tl.offset += int64(len(line))
		raw := line[:len(line)-1]
		if raw == "" {
			continue
		}
		rec := eng.ParseLog(raw)
		cls := eng.Classify(rec)
		t.mu.Lock()
		// Only minutes-old lines are a stopped run's tail; anything hours off is a
		// clock or time-zone difference and must still be classified.
		stale := !rec.TS.IsZero() && rec.TS.Before(tl.since) && tl.since.Sub(rec.TS) < 30*time.Minute
		switch {
		case stale:
		case rec.Level == "error" || rec.Level == "fatal":
			tl.cls.errors++
			tl.cls.lastError = rec.Msg
			tl.cls.note(rec.Msg)
			if strings.Contains(rec.Msg, "database is locked") {
				tl.cls.engineLock = true
			}
			if rec.Level == "fatal" {
				tl.cls.fatal = true
			}
		case rec.Level == "warn":
			tl.cls.warnings++
		}
		if stale {
			cls = engine.FailNone
		}
		if !stale && strings.Contains(rec.Msg, "Apply process has terminated") {
			tl.cls.applyGone = true
		}
		switch cls {
		case engine.FailSlotLost:
			tl.cls.slotLost = true
			tl.cls.lastError = rec.Msg
		case engine.FailChangesLost:
			tl.cls.changesLost = true
			tl.cls.lastError = rec.Msg
		case engine.FailBaseCopy:
			tl.cls.baseCopyFailed = true
		case engine.FailPermanent:
			tl.cls.permanent = true
		case engine.FailEndposReached:
			tl.cls.endposReached = true
		}
		attempt := tl.attempt
		t.mu.Unlock()
		ts := int64(0)
		if !rec.TS.IsZero() {
			ts = rec.TS.UnixMilli()
		}
		t.o.log.Write(logx.Record{TS: ts, Level: rec.Level, Component: "engine", Migration: tl.migration, Database: tl.db, Attempt: attempt, Step: rec.Step, Table: rec.Table, Msg: rec.Msg, Raw: raw})
	}
	t.o.st.DB.Exec(`INSERT INTO log_offsets(file,inode,offset) VALUES (?,?,?) ON CONFLICT(file) DO UPDATE SET inode=excluded.inode, offset=excluded.offset`, tl.file, int64(tl.inode), tl.offset)
}

// forgetRunLog drops the read position in a database's engine log when a
// fresh start replaces its run directory (D119). The reader takes a smaller
// file or a new inode as a new log, but a new engine.log can reuse the old
// one's inode and grow past the old position before the next read: the
// reader then skipped its first lines, where a failed base copy's errors
// are.
func (o *Orchestrator) forgetRunLog(migration, db, file string) {
	o.tails.mu.Lock()
	if tl, ok := o.tails.m[key(migration, db)]; ok && tl.file == file {
		delete(o.tails.m, key(migration, db))
	}
	o.tails.mu.Unlock()
	o.st.DB.Exec(`DELETE FROM log_offsets WHERE file=?`, file)
}
