package orch

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pagombin/upwell/internal/engine"
	"github.com/pagombin/upwell/internal/pg"
	"github.com/pagombin/upwell/internal/pgpack"
	"github.com/pagombin/upwell/internal/settings"
	"github.com/pagombin/upwell/internal/store"
)

// collector samples metrics into the compact series-plus-samples store (PC7).
type collector struct {
	o         *Orchestrator
	mu        sync.Mutex
	series    map[string]int64
	prev      map[string]prevSample
	slow      map[string]time.Time
	hb        map[string]time.Time
	cpuPrev   [2]uint64
	stale     map[string]int
	last      map[string]float64
	lastWrite time.Time
	drift     map[string]driftSample // database ID -> last schema comparison while streaming
	apply     map[string]applyWatch  // database ID -> apply-progress watchdog (E2)
	netRx     uint64                 // /proc/net/dev counters at netAt (item 11)
	netTx     uint64
	netAt     time.Time
	lastAt    map[string]time.Time // when each series was last sampled
	// copyProg: the latest read of each base-copying database's COPY and
	// index progress on the target, taken in the background (D80);
	// copyBusy: a read in flight.
	copyProg map[string]copyProgSample
	copyBusy map[string]bool
	// snapWait: a database whose slot creation waits for other sessions'
	// transactions, so its base copy has not started (D94).
	snapWait map[string]SnapshotWait
}

// SnapshotWait is a slot creation waiting for open transactions.
type SnapshotWait struct {
	Since    int64                    `json:"since"`
	At       int64                    `json:"at"`
	Blockers []pgpack.SnapshotBlocker `json:"blockers"`
}

// copyProgSample is one read of a database's base-copy progress.
type copyProgSample struct {
	data map[string]any
	at   time.Time
}

// driftSample is one schema comparison: its differences, or the error that
// stopped it, and when.
type driftSample struct {
	diff []string
	err  error
	at   time.Time
}

type prevSample struct {
	lsn string
	ts  time.Time
}

func newCollector(o *Orchestrator) *collector {
	return &collector{o: o, series: map[string]int64{}, prev: map[string]prevSample{}, slow: map[string]time.Time{}, hb: map[string]time.Time{}, stale: map[string]int{}, last: map[string]float64{}, drift: map[string]driftSample{}, apply: map[string]applyWatch{}, lastAt: map[string]time.Time{}, copyProg: map[string]copyProgSample{}, copyBusy: map[string]bool{}, snapWait: map[string]SnapshotWait{}}
}

func (c *collector) seriesID(ctx context.Context, mig, db, name string) int64 {
	k := mig + "|" + db + "|" + name
	c.mu.Lock()
	id, ok := c.series[k]
	c.mu.Unlock()
	if ok {
		return id
	}
	c.o.st.DB.ExecContext(ctx, `INSERT OR IGNORE INTO metric_series(migration_id, database, name) VALUES (?,?,?)`, mig, db, name)
	c.o.st.DB.QueryRowContext(ctx, `SELECT id FROM metric_series WHERE migration_id=? AND database=? AND name=?`, mig, db, name).Scan(&id)
	c.mu.Lock()
	c.series[k] = id
	c.mu.Unlock()
	return id
}

// put writes one sample.
func (c *collector) put(ctx context.Context, mig, db, name string, v float64, ts int64) {
	id := c.seriesID(ctx, mig, db, name)
	c.o.st.DB.ExecContext(ctx, `INSERT OR REPLACE INTO metric_samples(series_id, ts, value) VALUES (?,?,?)`, id, ts, v)
	c.mu.Lock()
	c.last[mig+"|"+db+"|"+name] = v
	c.lastAt[mig+"|"+db+"|"+name] = time.Now()
	c.lastWrite = time.Now()
	c.mu.Unlock()
}

// LastAt returns the most recent value of a series and when it was sampled.
func (c *collector) LastAt(mig, db, name string) (float64, time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := mig + "|" + db + "|" + name
	v, ok := c.last[k]
	return v, c.lastAt[k], ok
}

// Last returns the most recent value of a series in memory.
func (c *collector) Last(mig, db, name string) (float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.last[mig+"|"+db+"|"+name]
	return v, ok
}

func (c *collector) due(k string, every time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.slow[k]) < every {
		return false
	}
	c.slow[k] = time.Now()
	return true
}

func (c *collector) dueHeartbeat(dbID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.hb[dbID]) < 10*time.Second {
		return false
	}
	c.hb[dbID] = time.Now()
	return true
}

func (c *collector) currentLSN(ctx context.Context, conn pg.Conn) (string, error) {
	cn, err := pg.Connect(ctx, conn, 5*time.Second)
	if err != nil {
		return "", err
	}
	defer cn.Close(ctx)
	var s string
	err = pg.QueryRow(ctx, cn, `SELECT pg_current_wal_lsn()::text`).Scan(&s)
	return s, err
}

var stateCode = map[string]float64{DPending: 0, DPreparing: 1, DBaseCopy: 2, DCatchUp: 3, DInSync: 4, DDraining: 5, DDrained: 6, DVerified: 7, DStopped: 8, DFailed: 9, DDegraded: 10, DRestartRequired: 11, DCopied: 12}

// sample collects per-database and cluster metrics for one migration.
func (c *collector) sample(ctx context.Context, m Migration, dbs []Database) {
	now := time.Now()
	ts := now.UnixMilli()
	src, dst, err := c.o.Conns(ctx, m)
	if err != nil {
		return
	}
	scn, err := pg.Connect(ctx, src, 5*time.Second)
	if err != nil {
		c.markStale(ctx, m, "source", err)
		return
	}
	defer scn.Close(ctx)
	c.clearStale(m.ID, "source")
	var cur string
	if err := pg.QueryRow(ctx, scn, `SELECT pg_current_wal_lsn()::text`).Scan(&cur); err != nil {
		// A sample that could not be taken is stale, never zero.
		c.markStale(ctx, m, "source", err)
		return
	}
	if p, ok := c.prev[m.ID+"|wal"]; ok && cur != "" {
		dt := now.Sub(p.ts).Seconds()
		if dt > 0 {
			c.put(ctx, m.ID, "", "src_wal_rate", float64(pg.LSNDiff(cur, p.lsn))/dt, ts)
		}
	}
	c.prev[m.ID+"|wal"] = prevSample{cur, now}
	var conns, oldestXact, xminAge float64
	pg.QueryRow(ctx, scn, `SELECT count(*), COALESCE(max(extract(epoch FROM now()-xact_start)),0), COALESCE(max(age(backend_xmin)),0) FROM pg_stat_activity`).Scan(&conns, &oldestXact, &xminAge)
	c.put(ctx, m.ID, "", "src_connections", conns, ts)
	c.put(ctx, m.ID, "", "src_oldest_xact_s", oldestXact, ts)
	c.put(ctx, m.ID, "", "src_xmin_age", xminAge, ts)
	slowSizes := c.due(m.ID+"|sizes", 30*time.Second)
	var dcn *pgx.Conn
	dstErr := error(nil)
	if tc, err := pg.Connect(ctx, dst, 5*time.Second); err == nil {
		dcn = tc
		c.clearStale(m.ID, "target")
		var dconns float64
		pg.QueryRow(ctx, tc, `SELECT count(*) FROM pg_stat_activity`).Scan(&dconns)
		c.put(ctx, m.ID, "", "dst_connections", dconns, ts)
		if slowSizes {
			for _, d := range dbs {
				var tsz float64
				if pg.QueryRow(ctx, tc, `SELECT pg_database_size($1)`, d.TargetName).Scan(&tsz) == nil {
					c.put(ctx, m.ID, d.SourceName, "target_size_bytes", tsz, ts)
				}
			}
		}
	} else {
		dstErr = err
		c.markStale(ctx, m, "target", err)
	}
	if dcn != nil {
		defer func() { _ = dcn.Close(ctx) }()
	}
	for _, d := range dbs {
		c.put(ctx, m.ID, d.SourceName, "state", stateCode[d.State], ts)
		if d.BacklogBytes != nil && *d.BacklogBytes >= 0 {
			c.put(ctx, m.ID, d.SourceName, "backlog_bytes", float64(*d.BacklogBytes), ts)
		}
		if d.ReplayLSN != "" && d.ReplayLSN != "0/0" {
			k := m.ID + "|" + d.ID + "|replay"
			if p, ok := c.prev[k]; ok {
				dt := now.Sub(p.ts).Seconds()
				if dt > 0 {
					c.put(ctx, m.ID, d.SourceName, "replay_rate", float64(pg.LSNDiff(d.ReplayLSN, p.lsn))/dt, ts)
				}
			}
			c.prev[k] = prevSample{d.ReplayLSN, now}
		}
		var active *bool
		var walStatus *string
		var retained, safe *float64
		err := pg.QueryRow(ctx, scn, `SELECT active, wal_status, pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)::float8, safe_wal_size::float8 FROM pg_replication_slots WHERE slot_name=$1`, d.SlotName).Scan(&active, &walStatus, &retained, &safe)
		if err == nil {
			a := 0.0
			if active != nil && *active {
				a = 1
			}
			c.put(ctx, m.ID, d.SourceName, "slot_active", a, ts)
			if retained != nil {
				c.put(ctx, m.ID, d.SourceName, "slot_retained_bytes", *retained, ts)
			}
			if safe != nil {
				c.put(ctx, m.ID, d.SourceName, "slot_headroom_bytes", *safe, ts)
			}
			if walStatus != nil {
				c.put(ctx, m.ID, d.SourceName, "slot_wal_status", map[string]float64{"reserved": 0, "extended": 1, "unreserved": 2, "lost": 3}[*walStatus], ts)
			}
		}
		if slowSizes && activeDB[d.State] {
			var ssz float64
			if pg.QueryRow(ctx, scn, `SELECT pg_database_size($1)`, d.SourceName).Scan(&ssz) == nil {
				c.put(ctx, m.ID, d.SourceName, "source_size_bytes", ssz, ts)
			}
		}
		if d.BaseCopyDone && activeDB[d.State] && c.o.Settings(ctx, m).Bool("heartbeat") && c.due(d.ID+"|hblat", 10*time.Second) {
			if s, err := pg.Connect(ctx, src.WithDB(d.SourceName), 5*time.Second); err == nil {
				if t, err := pg.Connect(ctx, dst.WithDB(d.TargetName), 5*time.Second); err == nil {
					var sMax, tMax *time.Time
					pg.QueryRow(ctx, s, `SELECT max(written_at) FROM upwell.heartbeat`).Scan(&sMax)
					pg.QueryRow(ctx, t, `SELECT max(written_at) FROM upwell.heartbeat`).Scan(&tMax)
					if sMax != nil && tMax == nil {
						// No heartbeat has reached the target at all: it is at
						// least as far behind as the oldest one on the source.
						pg.QueryRow(ctx, s, `SELECT min(written_at) FROM upwell.heartbeat`).Scan(&tMax)
					}
					if sMax != nil && tMax != nil {
						c.put(ctx, m.ID, d.SourceName, "heartbeat_latency_s", sMax.Sub(*tMax).Seconds(), ts)
					}
					t.Close(ctx)
				}
				s.Close(ctx)
			}
		}
		if (d.State == DBaseCopy || d.State == DPreparing) && !d.BaseCopyDone && c.due(d.ID+"|snapwait", 10*time.Second) {
			c.snapshotWait(ctx, m, d, scn)
		} else if d.State != DBaseCopy && d.State != DPreparing || d.BaseCopyDone {
			c.endSnapshotWait(ctx, m, d)
		}
		if d.State == DBaseCopy && c.due(d.ID+"|copyprog", 15*time.Second) {
			// Off the sampling path and the page's request: on a busy target
			// connecting alone can take seconds (D80).
			c.readCopyProgress(context.WithoutCancel(ctx), m, d, src, dst)
		}
		if d.BaseCopyDone && activeDB[d.State] && c.due(d.ID+"|watch", time.Minute) {
			// Exact counts take a scan: off the sampling path.
			go c.o.countWatched(context.WithoutCancel(ctx), m, d, src, dst)
		}
		if d.BaseCopyDone && activeDB[d.State] && c.due(d.ID+"|apply", 10*time.Second) {
			c.applySample(ctx, m, d, scn, dcn, dstErr, src)
		}
		// Schema drift: DDL on the source is not streamed. Catch it within a
		// minute instead of at the cutover's verification.
		if d.BaseCopyDone && activeDB[d.State] && c.due(d.ID+"|drift", 60*time.Second) {
			// A failed comparison is recorded as such: readiness must not keep
			// showing the last good result (D50).
			var diff []string
			s, err := pg.Connect(ctx, src.WithDB(d.SourceName), 20*time.Second)
			if err == nil {
				var t *pgx.Conn
				if t, err = pg.Connect(ctx, dst.WithDB(d.TargetName), 20*time.Second); err == nil {
					diff, err = pgpack.SchemaDrift(ctx, s, t, c.o.scopeOf(ctx, m, src, d))
					t.Close(ctx)
				} else {
					err = fmt.Errorf("target: %w", err)
				}
				s.Close(ctx)
			} else {
				err = fmt.Errorf("source: %w", err)
			}
			c.mu.Lock()
			if err != nil {
				prev := c.drift[d.ID]
				c.drift[d.ID] = driftSample{diff: prev.diff, err: err, at: prev.at}
			} else {
				c.drift[d.ID] = driftSample{diff: diff, at: time.Now()}
			}
			c.mu.Unlock()
		}
		var errs float64
		c.o.st.DB.QueryRowContext(ctx, `SELECT count(*) FROM logs WHERE migration_id=? AND database=? AND component='engine' AND level IN ('error','fatal')`, m.ID, d.SourceName).Scan(&errs)
		c.put(ctx, m.ID, d.SourceName, "log_errors", errs, ts)
	}
	c.o.bus.Publish("migration", "metrics", m.ID, map[string]any{"ts": ts})
}

// applySample takes one apply-watchdog sample (E2): the target origin's
// progress, the source slot's confirmed flush position, and the source's
// row-change counter for logged user tables (unlogged tables are not
// decoded). Any failure is recorded as such, never as progress.
func (c *collector) applySample(ctx context.Context, m Migration, d Database, scn, dcn *pgx.Conn, dstErr error, src pg.Conn) {
	now := time.Now()
	stallAfter := time.Duration(max(c.o.globalSettings(ctx).Int("apply_stall_seconds"), 10)) * time.Second
	fail := func(err error) { c.setApplyWatch(d.ID, func(w applyWatch) applyWatch { return w.failed(now, err) }) }
	if dcn == nil {
		fail(fmt.Errorf("target: %w", dstErr))
		return
	}
	var origin, flush *string
	if err := pg.QueryRow(ctx, dcn, `SELECT pg_replication_origin_progress($1, false)::text`, d.OriginName).Scan(&origin); err != nil {
		fail(fmt.Errorf("target origin %s: %w", d.OriginName, err))
		return
	}
	if err := pg.QueryRow(ctx, scn, `SELECT confirmed_flush_lsn::text FROM pg_replication_slots WHERE slot_name=$1`, d.SlotName).Scan(&flush); err != nil {
		fail(fmt.Errorf("source slot %s: %w", d.SlotName, err))
		return
	}
	s, err := pg.Connect(ctx, src.WithDB(d.SourceName), 5*time.Second)
	if err != nil {
		fail(fmt.Errorf("source: %w", err))
		return
	}
	defer s.Close(ctx)
	var counter int64
	if err := pg.QueryRow(ctx, s, `SELECT coalesce(sum(t.n_tup_ins + t.n_tup_upd + t.n_tup_del), 0)::bigint FROM pg_stat_user_tables t JOIN pg_class c ON c.oid = t.relid WHERE c.relpersistence = 'p'`).Scan(&counter); err != nil {
		fail(fmt.Errorf("source statistics: %w", err))
		return
	}
	w := c.setApplyWatch(d.ID, func(w applyWatch) applyWatch {
		return w.observe(now, deref(origin), counter, deref(flush), stallAfter)
	})
	ts := now.UnixMilli()
	c.put(ctx, m.ID, d.SourceName, "apply_gap_bytes", float64(w.GapBytes), ts)
	c.put(ctx, m.ID, d.SourceName, "apply_idle_s", now.Sub(w.OriginChangedAt).Seconds(), ts)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (c *collector) markStale(ctx context.Context, m Migration, side string, err error) {
	c.mu.Lock()
	c.stale[m.ID+"|"+side]++
	n := c.stale[m.ID+"|"+side]
	c.mu.Unlock()
	if n == 3 {
		c.o.alerts.fire(ctx, m.ID, "cluster_unreachable", side, "critical", fmt.Sprintf("The %s cluster has not answered for 3 samples: %v", side, err))
	}
}

func (c *collector) clearStale(mig, side string) {
	c.mu.Lock()
	n := c.stale[mig+"|"+side]
	c.stale[mig+"|"+side] = 0
	c.mu.Unlock()
	if n >= 3 {
		c.o.alerts.resolve(context.Background(), mig, "cluster_unreachable", side)
	}
}

// hostSample records droplet metrics under the pseudo-migration "_host".
func (c *collector) hostSample(ctx context.Context) {
	ts := store.Now()
	if pct, free, err := diskUsage(c.o.cfg.DataDir); err == nil {
		c.put(ctx, "_host", "", "work_volume_pct", pct, ts)
		c.put(ctx, "_host", "", "work_volume_free_bytes", float64(free), ts)
	}
	if b, err := os.ReadFile("/proc/stat"); err == nil {
		f := strings.Fields(strings.SplitN(string(b), "\n", 2)[0])
		var total, idle uint64
		for i, x := range f[1:] {
			n, _ := strconv.ParseUint(x, 10, 64)
			total += n
			if i == 3 || i == 4 {
				idle += n
			}
		}
		if c.cpuPrev[0] > 0 && total > c.cpuPrev[0] {
			c.put(ctx, "_host", "", "cpu_pct", 100*(1-float64(idle-c.cpuPrev[1])/float64(total-c.cpuPrev[0])), ts)
		}
		c.cpuPrev = [2]uint64{total, idle}
	}
	if f, err := os.Open("/proc/meminfo"); err == nil {
		var total, avail float64
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) >= 2 {
				v, _ := strconv.ParseFloat(fs[1], 64)
				switch fs[0] {
				case "MemTotal:":
					total = v
				case "MemAvailable:":
					avail = v
				}
			}
		}
		f.Close()
		if total > 0 {
			c.put(ctx, "_host", "", "mem_pct", 100*(1-avail/total), ts)
		}
	}
	if b, err := os.ReadFile("/proc/net/dev"); err == nil {
		if rx, tx, ok := parseNetDev(b); ok {
			now := time.Now()
			if !c.netAt.IsZero() && rx >= c.netRx && tx >= c.netTx {
				if dt := now.Sub(c.netAt).Seconds(); dt > 0 {
					c.put(ctx, "_host", "", "net_rx_bps", float64(rx-c.netRx)/dt, ts)
					c.put(ctx, "_host", "", "net_tx_bps", float64(tx-c.netTx)/dt, ts)
				}
			}
			c.netRx, c.netTx, c.netAt = rx, tx, now
		}
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		if v, err := strconv.ParseFloat(strings.Fields(string(b))[0], 64); err == nil {
			c.put(ctx, "_host", "", "load1", v, ts)
		}
	}
	if c.due("_host|staging", 60*time.Second) {
		var total int64
		filepath.Walk(c.o.cfg.RunsDir(), func(_ string, fi os.FileInfo, err error) error {
			if err == nil && !fi.IsDir() {
				total += fi.Size()
			}
			return nil
		})
		c.put(ctx, "_host", "", "staging_bytes", float64(total), ts)
	}
	c.o.alerts.evaluateHost(ctx)
	c.o.bus.Publish("system", "metrics", "", map[string]any{"ts": ts})
}

// rollupLoop aggregates raw samples into 1-minute and 15-minute rollups and
// applies retention.
func (c *collector) rollupLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c.rollup(ctx)
	}
}

func (c *collector) rollup(ctx context.Context) {
	now := store.Now()
	minuteEnd := now - now%60000
	db := c.o.st.DB
	db.ExecContext(ctx, `INSERT OR REPLACE INTO metric_rollups_1m(series_id, ts, vmin, vmax, vavg, vlast)
		SELECT series_id, (ts/60000)*60000 AS m, min(value), max(value), avg(value),
		  (SELECT value FROM metric_samples s2 WHERE s2.series_id=s.series_id AND s2.ts < ? AND s2.ts >= (s.ts/60000)*60000 ORDER BY ts DESC LIMIT 1)
		FROM metric_samples s WHERE ts >= ? AND ts < ? GROUP BY series_id, m`, minuteEnd, minuteEnd-5*60000, minuteEnd)
	q := minuteEnd - minuteEnd%(15*60000)
	db.ExecContext(ctx, `INSERT OR REPLACE INTO metric_rollups_15m(series_id, ts, vmin, vmax, vavg, vlast)
		SELECT series_id, (ts/900000)*900000 AS q, min(vmin), max(vmax), avg(vavg), max(vlast)
		FROM metric_rollups_1m WHERE ts >= ? AND ts < ? GROUP BY series_id, q`, q-2*900000, minuteEnd)
	hours := c.o.globalSettings(ctx).Int("metrics_raw_retention_hours")
	if hours <= 0 {
		hours = 72
	}
	db.ExecContext(ctx, `DELETE FROM metric_samples WHERE ts < ?`, now-int64(hours)*3600*1000)
	db.ExecContext(ctx, `DELETE FROM metric_rollups_1m WHERE ts < ?`, now-90*24*3600*1000)
	days := c.o.globalSettings(ctx).Int("log_retention_days")
	if days > 0 {
		// Keep logs of migrations that are not cleaned up.
		db.ExecContext(ctx, `DELETE FROM logs WHERE ts < ? AND (migration_id IS NULL OR migration_id IN (SELECT id FROM migrations WHERE json_extract(flags,'$.cleaned_up')=1))`, now-int64(days)*86400*1000)
	}
}

// Point is one time-series point.
type Point struct {
	TS  int64    `json:"ts"`
	V   float64  `json:"v"`
	Min *float64 `json:"min,omitempty"`
	Max *float64 `json:"max,omitempty"`
}

// Series is one named series.
type Series struct {
	Name     string  `json:"name"`
	Database string  `json:"database,omitempty"`
	Points   []Point `json:"points"`
}

// Metrics returns series for a migration between from and to (ms). Ranges
// over 6 hours use 1-minute rollups.
func (o *Orchestrator) Metrics(ctx context.Context, mig string, names []string, from, to int64) ([]Series, error) {
	if to == 0 {
		to = store.Now()
	}
	if from == 0 {
		from = to - 3600*1000
	}
	table, valCol := "metric_samples", "value"
	extra := "NULL, NULL"
	if to-from > 6*3600*1000 {
		table, valCol, extra = "metric_rollups_1m", "vavg", "vmin, vmax"
	}
	q := `SELECT s.name, s.database, x.ts, x.` + valCol + `, ` + extra + ` FROM metric_series s JOIN ` + table + ` x ON x.series_id=s.id
		WHERE s.migration_id=? AND x.ts BETWEEN ? AND ?`
	args := []any{mig, from, to}
	if len(names) > 0 {
		q += ` AND s.name IN (` + strings.TrimSuffix(strings.Repeat("?,", len(names)), ",") + `)`
		for _, n := range names {
			args = append(args, n)
		}
	}
	q += ` ORDER BY s.name, s.database, x.ts`
	rows, err := o.st.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Series
	idx := map[string]int{}
	for rows.Next() {
		var name, db string
		var p Point
		var mn, mx sql.NullFloat64
		var v sql.NullFloat64
		if err := rows.Scan(&name, &db, &p.TS, &v, &mn, &mx); err != nil {
			return nil, err
		}
		p.V = v.Float64
		if mn.Valid {
			p.Min, p.Max = &mn.Float64, &mx.Float64
		}
		k := name + "|" + db
		i, ok := idx[k]
		if !ok {
			out = append(out, Series{Name: name, Database: db})
			i = len(out) - 1
			idx[k] = i
		}
		out[i].Points = append(out[i].Points, p)
	}
	return out, rows.Err()
}

// LastWrite returns when the recorder last wrote a sample.
func (o *Orchestrator) LastMetricWrite() time.Time {
	o.metrics.mu.Lock()
	defer o.metrics.mu.Unlock()
	return o.metrics.lastWrite
}

// LastValue returns the newest in-memory value of a series.
func (o *Orchestrator) LastValue(mig, db, name string) (float64, bool) {
	return o.metrics.Last(mig, db, name)
}

// LastValueAt is LastValue with the time the value was sampled.
func (o *Orchestrator) LastValueAt(mig, db, name string) (float64, time.Time, bool) {
	return o.metrics.LastAt(mig, db, name)
}

// StaleSamples is how many samples in a row of one side ("source" or
// "target") of a migration could not be taken.
func (o *Orchestrator) StaleSamples(mig, side string) int {
	o.metrics.mu.Lock()
	defer o.metrics.mu.Unlock()
	return o.metrics.stale[mig+"|"+side]
}

// ---------- alerts

type alerter struct {
	o        *Orchestrator
	mu       sync.Mutex
	backlog  map[string][]backlogSample  // D115: the last backlogWindow of readings
	growing  map[string]bool             // D115: backlog_growing fires for these databases
	headroom map[string][]headroomSample // D113: the slot's safe_wal_size over the last 15 minutes
}

func newAlerter(o *Orchestrator) *alerter {
	return &alerter{o: o, backlog: map[string][]backlogSample{}, growing: map[string]bool{}, headroom: map[string][]headroomSample{}}
}

// slotHeadroom raises an alert when the slot's WAL headroom shrinks fast
// enough to run out within alert_slot_headroom_hours_warn (or _crit): the
// source then invalidates the slot, and the database must restart from zero.
func (a *alerter) slotHeadroom(ctx context.Context, m Migration, d Database, g settings.Values) {
	hours, known := 0.0, false
	// Whatever the database's state: a stopped or failed database's slot
	// holds WAL too, and does not advance at all. A reading older than a
	// minute (the slot is gone, or the source cannot be read) ends it.
	v, at, ok := a.o.metrics.LastAt(m.ID, d.SourceName, "slot_headroom_bytes")
	if ok && time.Since(at) <= time.Minute {
		a.mu.Lock()
		h := a.headroom[d.ID]
		if len(h) == 0 || at.After(h[len(h)-1].at) {
			h = append(h, headroomSample{at: at, bytes: v})
		}
		for len(h) > 1 && at.Sub(h[0].at) > 15*time.Minute {
			h = h[1:]
		}
		a.headroom[d.ID] = h
		a.mu.Unlock()
		hours, known = headroomRunsOut(h)
	} else {
		a.mu.Lock()
		delete(a.headroom, d.ID)
		a.mu.Unlock()
	}
	crit, warn := g.Float("alert_slot_headroom_hours_crit"), g.Float("alert_slot_headroom_hours_warn")
	msg := fmt.Sprintf("%s: the replication slot can hold %s more WAL, which at the current rate runs out in about %s. The source then invalidates the slot and this database must restart from zero. Pause or slow the writes, let the apply catch up, or raise max_slot_wal_keep_size on the source.",
		d.SourceName, humanBytes(v), humanDuration(hours*3600))
	a.cond(ctx, known && hours <= crit, m.ID, "slot_headroom_critical", d.SourceName, "critical", msg)
	a.cond(ctx, known && hours > crit && hours <= warn, m.ID, "slot_headroom_warning", d.SourceName, "warning", msg)
}

// Alert is one alert.
type Alert struct {
	ID          string `json:"id"`
	MigrationID string `json:"migration_id,omitempty"`
	Rule        string `json:"rule"`
	Scope       string `json:"scope"`
	Severity    string `json:"severity"`
	State       string `json:"state"`
	Message     string `json:"message"`
	FirstAt     int64  `json:"first_at"`
	LastAt      int64  `json:"last_at"`
	AckedBy     string `json:"acked_by,omitempty"`
	AckNote     string `json:"ack_note,omitempty"`
	AckedAt     *int64 `json:"acked_at,omitempty"`
	ResolvedAt  *int64 `json:"resolved_at,omitempty"`
}

func (a *alerter) fire(ctx context.Context, mig, rule, scope, severity, msg string) {
	var id, state string
	err := a.o.st.DB.QueryRowContext(ctx, `SELECT id, state FROM alerts WHERE COALESCE(migration_id,'')=? AND rule=? AND scope=? AND state<>'resolved'`, mig, rule, scope).Scan(&id, &state)
	now := store.Now()
	if err == nil {
		a.o.st.DB.ExecContext(ctx, `UPDATE alerts SET last_at=?, message=?, severity=? WHERE id=?`, now, msg, severity, id)
		return
	}
	id = store.NewID()
	a.o.st.DB.ExecContext(ctx, `INSERT INTO alerts(id,migration_id,rule,scope,severity,state,message,first_at,last_at) VALUES (?,?,?,?,?,?,?,?,?)`, id, store.NullString(mig), rule, scope, severity, "firing", msg, now, now)
	a.o.Event(ctx, mig, "", "alert", severity, "Alert: "+msg, map[string]any{"rule": rule, "scope": scope, "alert_id": id})
	a.o.bus.Publish("alerts", "alert", mig, map[string]any{"id": id, "state": "firing"})
}

func (a *alerter) resolve(ctx context.Context, mig, rule, scope string) {
	var id string
	if a.o.st.DB.QueryRowContext(ctx, `SELECT id FROM alerts WHERE COALESCE(migration_id,'')=? AND rule=? AND scope=? AND state<>'resolved'`, mig, rule, scope).Scan(&id) != nil {
		return
	}
	a.o.st.DB.ExecContext(ctx, `UPDATE alerts SET state='resolved', resolved_at=? WHERE id=?`, store.Now(), id)
	a.o.Event(ctx, mig, "", "alert_resolved", "info", "Resolved: "+rule+" ("+scope+")", map[string]any{"rule": rule, "scope": scope, "alert_id": id})
	a.o.bus.Publish("alerts", "alert", mig, map[string]any{"id": id, "state": "resolved"})
}

func (a *alerter) cond(ctx context.Context, on bool, mig, rule, scope, sev, msg string) {
	if on {
		a.fire(ctx, mig, rule, scope, sev, msg)
	} else {
		a.resolve(ctx, mig, rule, scope)
	}
}

func (a *alerter) evaluate(ctx context.Context, m Migration, dbs []Database) {
	g := a.o.globalSettings(ctx)
	for _, d := range dbs {
		a.cond(ctx, d.State == DFailed, m.ID, "engine_failed", d.SourceName, "critical", d.SourceName+": the engine failed: "+d.LastError)
		a.cond(ctx, d.State == DDegraded, m.ID, "engine_degraded", d.SourceName, "critical", d.SourceName+": the engine's main process died while sub-processes ran")
		ws, ok := a.o.metrics.Last(m.ID, d.SourceName, "slot_wal_status")
		a.cond(ctx, d.ErrorClass == "slot_lost" || (ok && ws == 3), m.ID, "slot_invalidated", d.SourceName, "critical", d.SourceName+": the replication slot was invalidated")
		a.cond(ctx, ok && ws == 2 && activeDB[d.State], m.ID, "slot_at_risk", d.SourceName, "critical", d.SourceName+": the slot's WAL is no longer reserved and may be removed")
		a.slotHeadroom(ctx, m, d, g)
		if d.BacklogBytes != nil && activeDB[d.State] && d.BaseCopyDone {
			now := time.Now()
			a.mu.Lock()
			h := append(a.backlog[d.ID], backlogSample{at: now, bytes: float64(*d.BacklogBytes)})
			for len(h) > 1 && now.Sub(h[0].at) > backlogWindow {
				h = h[1:]
			}
			a.backlog[d.ID] = h
			growing := backlogGrowing(h, a.growing[d.ID])
			a.growing[d.ID] = growing
			a.mu.Unlock()
			growth, span, _ := backlogGrowth(h)
			a.cond(ctx, growing, m.ID, "backlog_growing", d.SourceName, "warning", fmt.Sprintf("%s: the change backlog grew by %s in the last %s, to %s: the apply is not keeping up with the source's writes",
				d.SourceName, humanBytes(growth), humanDuration(span.Seconds()), humanBytes(h[len(h)-1].bytes)))
		} else {
			a.mu.Lock()
			delete(a.backlog, d.ID)
			delete(a.growing, d.ID)
			a.mu.Unlock()
			a.resolve(ctx, m.ID, "backlog_growing", d.SourceName)
		}
		drift := a.o.metrics.Drift(d.ID)
		a.cond(ctx, len(drift) > 0 && activeDB[d.State], m.ID, "schema_drift", d.SourceName, "critical",
			fmt.Sprintf("%s: the schema changed on the source while streaming (%s). Schema changes are not streamed: apply the same change on the target, or restart this database from zero, before the cutover.", d.SourceName, strings.Join(limitStrings(drift, 3), "; ")))
		w, _ := a.o.metrics.ApplyWatch(d.ID)
		a.cond(ctx, w.Stalled && activeDB[d.State], m.ID, "apply_stalled", d.SourceName, "critical",
			fmt.Sprintf("%s: the target has applied nothing for %s while the source's tables changed %d time(s) (target origin at %s, source slot confirmed through %s). The engine may be stuck without logging it (Phase 0 finding F2): look for locks on the target and at the engine's log, or restart this database.",
				d.SourceName, humanDuration(time.Since(w.OriginChangedAt).Seconds()), w.ChangesSince(), orNone(w.Origin), orNone(w.ConfirmedFlush)))
		if lat, ok := a.o.metrics.Last(m.ID, d.SourceName, "heartbeat_latency_s"); ok {
			lim := float64(g.Int("alert_heartbeat_seconds"))
			a.cond(ctx, d.State == DInSync && lim > 0 && lat > lim, m.ID, "heartbeat_latency", d.SourceName, "warning", fmt.Sprintf("%s: heartbeat latency is %.0f s", d.SourceName, lat))
		}
	}
}

func (a *alerter) evaluateHost(ctx context.Context) {
	g := a.o.globalSettings(ctx)
	pct, ok := a.o.metrics.Last("_host", "", "work_volume_pct")
	if !ok {
		return
	}
	crit, warn := float64(g.Int("alert_disk_crit_pct")), float64(g.Int("alert_disk_warn_pct"))
	a.cond(ctx, pct >= crit, "", "work_volume_critical", "host", "critical", fmt.Sprintf("The work volume is %.0f%% full", pct))
	a.cond(ctx, pct >= warn && pct < crit, "", "work_volume_warning", "host", "warning", fmt.Sprintf("The work volume is %.0f%% full", pct))
	// Disk guard: stop the fastest-growing database (largest work directory).
	if guard := float64(g.Int("disk_guard_stop_pct")); guard > 0 && pct >= guard {
		a.o.diskGuard(ctx, pct)
	}
}

// diskGuard stops the database with the largest staging directory.
func (o *Orchestrator) diskGuard(ctx context.Context, pct float64) {
	// O4: one database per 2 minutes (the volume's use is sampled every
	// 30 s and a stopped engine's files stay until cleanup), not one per
	// evaluation until every engine is stopped.
	if !o.metrics.due("_host|disk-guard", 2*time.Minute) {
		return
	}
	ms, _ := o.ListMigrations(ctx)
	var bestM Migration
	var bestD Database
	var best int64 = -1
	for _, m := range ms {
		if m.Fixture || !m.Flags.Started || m.Flags.CleanedUp {
			continue
		}
		// Never in a running cutover: a database draining to its end position
		// (or past it) is decided by the cutover, which ends NO-GO if needed.
		if c := m.Flags.Cutover; c != nil && c.EndedAt == 0 {
			continue
		}
		dbs, _ := o.ListDatabases(ctx, m.ID)
		for _, d := range included(dbs) {
			if !activeDB[d.State] || d.State == DDraining || d.State == DPreparing {
				continue
			}
			var size int64
			filepath.Walk(filepath.Join(o.cfg.RunsDir(), d.Instance), func(_ string, fi os.FileInfo, err error) error {
				if err == nil && !fi.IsDir() {
					size += fi.Size()
				}
				return nil
			})
			if size > best {
				best, bestM, bestD = size, m, d
			}
		}
	}
	if best < 0 {
		return
	}
	// Under the migration's lock, like every other stop; skipped (and tried
	// again in 2 minutes) while a long operation holds it.
	unlock, ok := o.tryLock(bestM.ID)
	if !ok {
		return
	}
	defer unlock()
	if cur, err := o.GetDatabase(ctx, bestM.ID, bestD.ID); err != nil || cur.State != bestD.State {
		return
	} else {
		bestD = cur
	}
	o.mustStop(ctx, bestM, bestD, "disk guard")
	o.endAttempt(ctx, bestD, nil, "disk guard")
	msg := fmt.Sprintf("Stopped by the disk guard: the work volume reached %.0f%%", pct)
	if !bestD.BaseCopyDone {
		// A stopped base copy cannot resume: say so, and release its slot
		// instead of leaving a Stopped database that resuming would break (O4).
		o.setDB(ctx, bestD.ID, map[string]any{"state": DRestartRequired, "error_class": engine.FailBaseCopy, "next_retry_at": nil,
			"last_error": msg + " during the base copy, which cannot resume. Free space on the work volume, then restart it from zero."})
		go o.releaseFailedCopySlot(context.WithoutCancel(ctx), bestM, bestD)
	} else {
		o.setDB(ctx, bestD.ID, map[string]any{"state": DStopped, "next_retry_at": nil, "last_error": msg + ". Free space on the work volume, then resume it."})
	}
	o.Event(ctx, bestM.ID, bestD.SourceName, "disk_guard", "critical", fmt.Sprintf("Disk guard stopped %s (largest staging, %s) at %.0f%% work-volume use", bestD.SourceName, humanSize(best), pct), nil)
}

func orNone(s string) string {
	if s == "" {
		return "none yet"
	}
	return s
}

func humanSize(b int64) string {
	f := float64(b)
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// ListAlerts returns alerts (state filter optional).
func (o *Orchestrator) ListAlerts(ctx context.Context, state string, limit int) ([]Alert, error) {
	q := `SELECT id, COALESCE(migration_id,''), rule, scope, severity, state, message, first_at, last_at, COALESCE(acked_by,''), COALESCE(ack_note,''), acked_at, resolved_at FROM alerts`
	var args []any
	if state != "" {
		q += ` WHERE state=?`
		args = append(args, state)
	}
	q += ` ORDER BY CASE state WHEN 'firing' THEN 0 WHEN 'acknowledged' THEN 1 ELSE 2 END, last_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := o.st.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Alert{}
	for rows.Next() {
		var a Alert
		var acked, resolved sql.NullInt64
		if err := rows.Scan(&a.ID, &a.MigrationID, &a.Rule, &a.Scope, &a.Severity, &a.State, &a.Message, &a.FirstAt, &a.LastAt, &a.AckedBy, &a.AckNote, &acked, &resolved); err != nil {
			return nil, err
		}
		if acked.Valid {
			a.AckedAt = &acked.Int64
		}
		if resolved.Valid {
			a.ResolvedAt = &resolved.Int64
		}
		out = append(out, a)
	}
	return out, nil
}

// AckAlert acknowledges a firing alert.
func (o *Orchestrator) AckAlert(ctx context.Context, id, by, note string) error {
	res, err := o.st.DB.ExecContext(ctx, `UPDATE alerts SET state='acknowledged', acked_by=?, ack_note=?, acked_at=? WHERE id=? AND state='firing'`, by, note, store.Now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return uerr("not_firing", "That alert is not firing.", "")
	}
	o.bus.Publish("alerts", "alert", "", map[string]any{"id": id, "state": "acknowledged"})
	return nil
}

func humanDuration(s float64) string {
	d := time.Duration(s * float64(time.Second)).Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%d s", int(d.Seconds()))
	}
	return d.String()
}

// Drift returns the schema differences last seen for a database while it
// streamed.
// forgetDB drops what was measured of a database's earlier attempts (D141):
// a fresh start must not be judged by them (an apply watchdog's old origin
// would read as stalled, an old heartbeat lag as current).
func (c *collector) forgetDB(mig string, d Database) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.drift, d.ID)
	delete(c.apply, d.ID)
	delete(c.copyProg, d.ID)
	delete(c.copyBusy, d.ID)
	delete(c.snapWait, d.ID)
	delete(c.hb, d.ID)
	delete(c.prev, mig+"|"+d.ID+"|replay")
	prefix := mig + "|" + d.SourceName + "|"
	for k := range c.last {
		if strings.HasPrefix(k, prefix) {
			delete(c.last, k)
			delete(c.lastAt, k)
		}
	}
	cdcMarks.Delete(d.ID)
}

// forgetDB drops the alert windows of a database's earlier attempts.
func (a *alerter) forgetDB(dbID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.backlog, dbID)
	delete(a.growing, dbID)
	delete(a.headroom, dbID)
}

func (c *collector) Drift(dbID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.drift[dbID].diff...)
}

// DriftSample returns the last schema comparison (its time is zero until one
// succeeded) and the error of the latest attempt, if it failed.
func (c *collector) DriftSample(dbID string) (diff []string, at time.Time, lastErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	x := c.drift[dbID]
	return append([]string(nil), x.diff...), x.at, x.err
}

// snapshotWait records whether the database's slot creation waits for
// other sessions' transactions, with an event when it starts and ends.
func (c *collector) snapshotWait(ctx context.Context, m Migration, d Database, scn *pgx.Conn) {
	waiting, bl, err := pgpack.SlotCreationBlockers(ctx, scn, d.SlotName)
	if err != nil {
		c.o.logf("warn", "collector", m.ID, d.SourceName, "", "checking whether the slot creation waits: %v", err)
		return
	}
	now := time.Now().UnixMilli()
	c.mu.Lock()
	prev, was := c.snapWait[d.ID]
	if waiting {
		since := now
		if was {
			since = prev.Since
		}
		c.snapWait[d.ID] = SnapshotWait{Since: since, At: now, Blockers: bl}
	}
	c.mu.Unlock()
	switch {
	case !waiting && was:
		c.endSnapshotWait(ctx, m, d)
	case waiting && !was:
		var names []string
		for _, b := range bl {
			names = append(names, snapshotBlockerText(b))
		}
		c.o.Event(ctx, m.ID, d.SourceName, "snapshot_wait", "warning", "The base copy cannot start: creating the replication slot waits for open transactions to end: "+strings.Join(names, "; ")+".", map[string]any{"blockers": bl})
	}
}

// endSnapshotWait forgets a database's slot-creation wait, with an event.
func (c *collector) endSnapshotWait(ctx context.Context, m Migration, d Database) {
	c.mu.Lock()
	prev, was := c.snapWait[d.ID]
	delete(c.snapWait, d.ID)
	c.mu.Unlock()
	if was {
		c.o.Event(ctx, m.ID, d.SourceName, "snapshot_wait", "info", fmt.Sprintf("The transactions holding the slot creation ended after %s; the base copy can start.", (time.Duration(time.Now().UnixMilli()-prev.Since)*time.Millisecond).Round(time.Second)), nil)
	}
}

func snapshotBlockerText(b pgpack.SnapshotBlocker) string {
	s := fmt.Sprintf("PID %d", b.PID)
	if b.App != "" {
		s += " (" + b.App + ")"
	}
	s += fmt.Sprintf(", %s in %s, transaction open %s, %s", b.User, b.Database, time.Duration(b.OpenSeconds)*time.Second, b.State)
	if b.Client != "" {
		s += ", from " + b.Client
	}
	return s
}

// SnapshotWaits returns the databases (by ID) whose slot creation waits.
func (o *Orchestrator) SnapshotWaits() map[string]SnapshotWait {
	c := o.metrics
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]SnapshotWait, len(c.snapWait))
	for k, v := range c.snapWait {
		out[k] = v
	}
	return out
}

// readCopyProgress starts a background read of a database's base-copy
// progress unless one is still running.
func (c *collector) readCopyProgress(ctx context.Context, m Migration, d Database, src, dst pg.Conn) {
	c.mu.Lock()
	if c.copyBusy[d.ID] {
		c.mu.Unlock()
		return
	}
	c.copyBusy[d.ID] = true
	c.mu.Unlock()
	go func() {
		rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		p := pgpack.CopyProgress(rctx, src.WithDB(d.SourceName), dst.WithDB(d.TargetName))
		if e, ok := p["error"].(string); ok && e != "" {
			c.o.logf("warn", "collector", m.ID, d.SourceName, "", "reading the base copy progress from the target: %s", e)
		}
		c.mu.Lock()
		c.copyProg[d.ID] = copyProgSample{data: p, at: time.Now()}
		c.copyBusy[d.ID] = false
		c.mu.Unlock()
	}()
}

// CopyProgress returns the latest base-copy progress read for a database,
// with "at" (when it was read); false until the first read finished.
func (o *Orchestrator) CopyProgress(dbID string) (map[string]any, bool) {
	c := o.metrics
	c.mu.Lock()
	defer c.mu.Unlock()
	x, ok := c.copyProg[dbID]
	if !ok {
		return nil, false
	}
	out := map[string]any{"at": x.at.UnixMilli()}
	for k, v := range x.data {
		out[k] = v
	}
	return out, true
}

func limitStrings(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return append(append([]string(nil), s[:n]...), fmt.Sprintf("and %d more", len(s)-n))
}
