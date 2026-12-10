package orch

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pagombin/upwell/internal/engine"
	"github.com/pagombin/upwell/internal/pg"
	"github.com/pagombin/upwell/internal/runner"
	"github.com/pagombin/upwell/internal/store"
)

// Run is the orchestrator loop: reconcile once, then supervise every sample
// interval until ctx ends.
func (o *Orchestrator) Run(ctx context.Context) {
	o.Reconcile(ctx)
	go o.metrics.rollupLoop(ctx)
	go o.netLoop(ctx)
	for {
		o.Tick(ctx)
		iv := o.globalSettings(ctx).Int("sample_interval_seconds")
		if iv < 2 {
			iv = 5
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(iv) * time.Second):
		}
	}
}

// LastLoop returns when the loop last completed a tick (for the watchdog).
func (o *Orchestrator) LastLoop() time.Time {
	o.loopMu.Lock()
	defer o.loopMu.Unlock()
	return o.lastLoop
}

var tickMu = make(chan struct{}, 1)

// Tick supervises every active migration once.
func (o *Orchestrator) Tick(ctx context.Context) {
	select {
	case tickMu <- struct{}{}:
	default:
		return // a tick is already running
	}
	defer func() { <-tickMu }()
	defer func() {
		if r := recover(); r != nil {
			o.logf("error", "orchestrator", "", "", "", "supervision panicked: %v", r)
		}
	}()
	// A deadline per tick: a cluster that is slow to answer (a busy proxy in
	// front of the target, on the droplet) must not stall supervision, whose
	// heartbeat feeds the systemd watchdog.
	tctx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	start := time.Now()
	slowest, slowestFor := "", time.Duration(0)
	ms, err := o.ListMigrations(tctx)
	if err == nil {
		for _, m := range ms {
			if !m.Fixture && !m.Flags.CleanupRunning {
				o.freezeJanitor(tctx, m)
			}
			// D153: a migration whose applications use the target is never
			// resumed or restarted automatically.
			if m.Fixture || !m.Flags.Started || m.Flags.CleanedUp || m.Flags.CleanupRunning || m.Flags.AppsSwitched {
				continue
			}
			t0 := time.Now()
			o.superviseMigration(tctx, m)
			if d := time.Since(t0); d > slowestFor {
				slowest, slowestFor = "migration "+m.Name, d
			}
		}
	}
	o.runLockJanitor(tctx)
	// D88: follow cluster address changes (a failover can move a cluster)
	// and drop the rules of cleaned-up migrations.
	if o.metrics.due("_host|firewall", 5*time.Minute) {
		go func() {
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if _, _, err := o.SyncFirewall(fctx); err != nil {
				o.logf("warn", "orchestrator", "", "", "", "cluster firewall list: %v", err)
			}
		}()
	}
	t0 := time.Now()
	o.metrics.hostSample(tctx)
	if d := time.Since(t0); d > slowestFor {
		slowest, slowestFor = "host metrics", d
	}
	if d := time.Since(start); d > 20*time.Second {
		o.logf("warn", "orchestrator", "", "", "", "a supervision tick took %s (slowest: %s, %s); a cluster may be slow to answer", d.Round(time.Second), slowest, slowestFor.Round(time.Second))
	}
	o.loopMu.Lock()
	o.lastLoop = time.Now()
	o.loopMu.Unlock()
	if o.Heartbeat != nil {
		o.Heartbeat("orchestrator")
	}
}

func (o *Orchestrator) superviseMigration(ctx context.Context, m Migration) {
	// A long operation (pause, abort, restart, cleanup) may hold the lock for
	// minutes; skip this migration rather than block the loop, whose
	// heartbeat feeds the systemd watchdog.
	unlock, ok := o.tryLock(m.ID)
	if !ok {
		return
	}
	defer unlock()
	m, err := o.GetMigration(ctx, m.ID)
	if err != nil {
		return
	}
	dbs, err := o.ListDatabases(ctx, m.ID)
	if err != nil {
		return
	}
	v := o.Settings(ctx, m)
	steps := map[string]time.Duration{}
	timed := func(name string, f func()) {
		t0 := time.Now()
		f()
		steps[name] += time.Since(t0)
	}
	for _, d := range included(dbs) {
		if m.Flags.Aborted {
			break
		}
		timed("engine status of "+d.SourceName, func() { o.superviseDB(ctx, m, d) })
		// A failed base copy's slot only keeps source WAL until someone
		// restarts it from zero, which creates a new slot (D81). Also covers a
		// database that failed before this release, and (O3) every other way
		// into Restart required before the copy finished: a reboot, a failed
		// launch or resume, the disk guard.
		if d.State == DRestartRequired && !d.BaseCopyDone && o.metrics.due(d.ID+"|failslot", 5*time.Minute) {
			go o.releaseFailedCopySlot(context.WithoutCancel(ctx), m, d)
		}
	}
	if !m.Flags.Aborted && !m.Flags.Paused {
		timed("scheduling", func() {
			o.schedule(ctx, m, v.Int("max_concurrent_base_copies"))
			o.retries(ctx, m)
		})
	}
	dbs, _ = o.ListDatabases(ctx, m.ID)
	timed("cluster metrics", func() { o.metrics.sample(ctx, m, included(dbs)) })
	timed("alerts", func() { o.alerts.evaluate(ctx, m, included(dbs)) })
	for name, d := range steps {
		if d > 10*time.Second {
			o.logf("warn", "orchestrator", m.ID, "", "", "supervising %s: %s took %s", m.Name, name, d.Round(time.Second))
		}
	}
	o.refreshState(ctx, m.ID)
	o.bus.Publish("migration", "progress", m.ID, map[string]any{"databases": included(dbs)})
}

// superviseDB checks one database's unit, progress and log.
func (o *Orchestrator) superviseDB(ctx context.Context, m Migration, d Database) {
	if !activeDB[d.State] {
		return
	}
	if d.State == DPreparing {
		return // launch is in progress in this tick or another goroutine
	}
	spec, err := o.dbSpec(ctx, m, d)
	if err != nil {
		return
	}
	plan, perr := o.eng.Plan(spec, d.BaseCopyDone)
	if perr != nil {
		o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "engine command could not be prepared, skipping this check: %v", perr)
		return
	}
	// New log lines: classify since the attempt started.
	o.tails.attach(m.ID, d.SourceName, plan.LogFile, o.attemptNumber(ctx, d.ID))
	classes := o.tails.poll(m.ID, d.SourceName)
	st, serr := o.run.Status(ctx, d.Instance)
	if serr != nil {
		// O1: an unreadable unit state is not "exited": acting on it would
		// restart (or fail) a database whose engine may still be running.
		if o.metrics.due(d.ID+"|status-error", 5*time.Minute) {
			o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "could not read the engine unit's state, skipping this check: %v", serr)
		}
		return
	}

	if st.Active {
		// Degraded: main process dead while the unit still has processes.
		if !st.MainLive && len(st.Procs) > 0 && st.MainPID > 0 {
			o.Event(ctx, m.ID, d.SourceName, "degraded", "critical", fmt.Sprintf("%s is degraded: the engine's main process died but %d sub-process(es) still run; stopping the unit", d.SourceName, len(st.Procs)), nil)
			o.setDB(ctx, d.ID, map[string]any{"state": DDegraded})
			o.mustStop(ctx, m, d, "degraded")
			o.endAttempt(ctx, d, nil, "degraded: main process died")
			if !d.BaseCopyDone {
				// A base copy cannot be resumed consistently: restart required.
				o.afterExit(ctx, m, d, engine.FailBaseCopy, "the engine's main process died during the base copy")
				return
			}
			o.afterExit(ctx, m, d, engine.FailTransient, "the engine's main process died")
			return
		}
		// D108: once the engine reports its end position reached, its main
		// process still copies the sequences through its own catalog and
		// can wait there for minutes. Upwell syncs the sequences itself, and
		// the origin and data checks that follow confirm the end position:
		// take the engine's word and stop it.
		if d.State == DDraining && d.EndPos != "" && classes.endposReached {
			o.logf("info", "orchestrator", m.ID, d.SourceName, "", "the engine reached its end position; stopping it without waiting for its own sequence step")
			o.mustStop(ctx, m, d, "end position reached")
			o.endAttempt(ctx, d, nil, "reached its end position")
			o.afterExit(ctx, m, d, engine.FailEndposReached, "reached its end position")
			return
		}
		// D90: an apply that has applied nothing for a long time while the
		// source changed is usually waiting on a connection that died on the
		// way to the target (the droplet: 33 minutes until the engine saw
		// it). Restart the engine; the next attempt ends the old session on
		// the target (D89) and continues from the staged changes.
		if after := o.globalSettings(ctx).Int("apply_stall_restart_seconds"); after > 0 && d.BaseCopyDone && (d.State == DInSync || d.State == DCatchUp) && d.EndPos == "" {
			if w, ok := o.metrics.ApplyWatch(d.ID); ok && w.Stalled && time.Since(w.OriginChangedAt) >= time.Duration(after)*time.Second {
				// At most once per window: the restarted engine needs that long
				// to show progress before it is judged again.
				if c := m.Flags.Cutover; (c == nil || c.EndedAt != 0) && o.metrics.due(d.ID+"|stall-restart", time.Duration(after)*time.Second) {
					why := fmt.Sprintf("the target applied nothing for %s while the source changed %d time(s); restarting the engine (a connection to the target may have died without the engine noticing)", time.Since(w.OriginChangedAt).Round(time.Second), w.ChangesSince())
					o.Event(ctx, m.ID, d.SourceName, "apply_stalled_restart", "warning", d.SourceName+": "+why, map[string]any{"origin": w.Origin, "since": w.OriginChangedAt.UnixMilli()})
					o.mustStop(ctx, m, d, "apply stalled")
					o.endAttempt(ctx, d, nil, "apply stalled")
					o.afterExit(ctx, m, d, engine.FailTransient, why)
					return
				}
			}
		}
		if classes.slotLost {
			o.mustStop(ctx, m, d, "slot lost")
			o.endAttempt(ctx, d, nil, "replication slot invalidated")
			o.afterExit(ctx, m, d, engine.FailSlotLost, classes.lastError)
			return
		}
		if classes.changesLost && d.BaseCopyDone {
			o.mustStop(ctx, m, d, "changes lost")
			o.endAttempt(ctx, d, nil, "the changes the target still needs are gone")
			o.afterExit(ctx, m, d, engine.FailChangesLost, classes.lastError)
			return
		}
		// During streaming: if pgcopydb gave up or its apply process exited
		// outside a cutover's end position, the unit can still look alive
		// (receive ignores SIGTERM) while nothing is applied. Stop it and let
		// the retry policy resume it.
		// Not during a drain: with an end position set, apply exiting is the
		// expected end, and the drain step decides what it means.
		if d.BaseCopyDone && d.EndPos == "" && d.State != DDraining && d.State != DDrained && (classes.fatal || classes.applyGone) && !classes.endposReached {
			why := firstNonEmpty(o.failureReason(ctx, m, d, classes), "the apply process exited")
			o.Event(ctx, m.ID, d.SourceName, "engine_failed", "critical", fmt.Sprintf("%s: the engine stopped applying changes (%s) while parts of it kept running; stopping the unit and resuming", d.SourceName, why), nil)
			o.mustStop(ctx, m, d, "engine stopped applying")
			o.endAttempt(ctx, d, nil, "engine stopped applying: "+why)
			cls := engine.FailTransient
			if classes.permanent && !classes.engineLock {
				cls = engine.FailPermanent
			}
			o.afterExit(ctx, m, d, cls, "the engine stopped applying changes: "+why)
			return
		}
		// F10: a failed base copy leaves the run streaming. Detect it from the log.
		if !d.BaseCopyDone && (classes.baseCopyFailed || classes.errors > 0) {
			// The root cause, not pgcopydb's last error (on the droplet,
			// "Failed to close snapshot" after a lost target connection, D78).
			reason := o.failureReason(ctx, m, d, classes)
			o.Event(ctx, m.ID, d.SourceName, "base_copy_failed", "critical", "The base copy of "+d.SourceName+" failed: "+reason+". Stopping the unit, because pgcopydb keeps streaming after such a failure.", nil)
			o.mustStop(ctx, m, d, "base copy failed")
			o.endAttempt(ctx, d, nil, "base copy failed: "+reason)
			if classes.engineLock {
				reason = engineLockReason + " (" + reason + ")"
			}
			o.afterExit(ctx, m, d, engine.FailBaseCopy, reason)
			return
		}
		// D140 (R7.1, Anco failure 14): the copy runs in a process of its own
		// beside the streaming ones. When it dies and nothing reaches the log
		// (there, the log scanner was blind after Run again), the receiver
		// keeps the unit alive and the database stayed in Base copy. The
		// processes say it: streaming started, the copy process is gone, and
		// the engine never enabled the apply, which the copy does just before
		// it exits.
		if !d.BaseCopyDone {
			if cw, ok := o.eng.(engine.CopyWatcher); ok && cw.CopyProcessGone(runner.ProcTitles(st.Procs)) {
				if pr, err := o.eng.Observe(ctx, plan, spec); err == nil && !pr.ApplyEnabled {
					// An error in the log would have been handled just above.
					reason := "the engine's copy process exited before the base copy finished, while its streaming processes kept running; the engine logged no error, so its log may not show the cause"
					o.Event(ctx, m.ID, d.SourceName, "base_copy_failed", "critical", "The base copy of "+d.SourceName+" failed: "+reason+". Stopping the unit.", map[string]any{"processes": runner.ProcTitles(st.Procs)})
					o.mustStop(ctx, m, d, "copy process gone")
					o.endAttempt(ctx, d, nil, "base copy failed: "+reason)
					o.afterExit(ctx, m, d, engine.FailBaseCopy, reason)
					return
				}
			}
		}
		pr, err := o.eng.Observe(ctx, plan, spec)
		if err != nil {
			return
		}
		cols := map[string]any{"write_lsn": pr.WriteLSN, "replay_lsn": pr.ReplayLSN}
		if pr.ApplyEnabled && !d.BaseCopyDone {
			cols["base_copy_done"] = 1
			d.BaseCopyDone = true
			o.baseCopyDone(ctx, m, d)
		}
		if d.BaseCopyDone && d.State != DDraining {
			backlog := o.backlog(ctx, spec, pr.ReplayLSN)
			cols["backlog_bytes"] = backlog
			o.cdcProgress(ctx, m, d, pr.WriteLSN, pr.ReplayLSN, backlog)
			thr := int64(o.Settings(ctx, m).Int("cutover_lag_threshold_mb")) << 20
			if thr == 0 {
				thr = 16 << 20
			}
			if (backlog >= 0 && backlog < thr) || o.heartbeatCurrent(ctx, m, d) {
				if d.State != DInSync {
					cols["state"] = DInSync
					cols["in_sync_since"] = store.Now()
					o.Event(ctx, m.ID, d.SourceName, "db_state", "info", d.SourceName+" is in sync", nil)
				}
			} else if d.State != DCatchUp {
				cols["state"] = DCatchUp
				cols["in_sync_since"] = nil
			}
		}
		o.setDB(ctx, d.ID, cols)
		o.maybeHeartbeat(ctx, m, d, spec)
		return
	}

	// The unit is no longer running.
	if spec.Offline && st.ExitCode != nil && *st.ExitCode == 0 && classes.errors == 0 && !classes.baseCopyFailed && !classes.fatal {
		// An offline copy ends by exiting: on a clean exit with no error in
		// its log, the copy is done. Verification decides the rest (D65).
		o.endAttempt(ctx, d, st.ExitCode, "copy finished")
		if prior, frozen := m.Flags.Freeze.dbPrior(d.SourceName); frozen && prior != "" {
			// The source had its own default_transaction_read_only before the
			// freeze: give the target the same.
			if tc, err := pg.Connect(ctx, spec.TargetConn, 30*time.Second); err == nil {
				if _, err := pg.Exec(ctx, tc, `ALTER DATABASE `+pg.QuoteIdent(d.TargetName)+` SET default_transaction_read_only = `+pg.QuoteLiteral(prior)); err != nil {
					o.Event(ctx, m.ID, d.SourceName, "db_properties", "warning", "Could not set default_transaction_read_only = "+prior+" on the target: "+err.Error(), nil)
				}
				tc.Close(ctx)
			}
		}
		o.setDB(ctx, d.ID, map[string]any{"state": DCopied, "base_copy_done": 1, "drained": 1, "last_error": nil, "error_class": nil})
		o.Event(ctx, m.ID, d.SourceName, "db_state", "info", "Offline copy of "+d.SourceName+" finished", nil)
		return
	}
	var reason, cls string
	switch {
	case classes.endposReached || (d.State == DDraining && d.EndPos != "" && classes.errors == 0 && st.ExitCode != nil && *st.ExitCode == 0):
		// Drained only on the engine's own word or a clean exit while
		// draining: a unit that was not running when the end position was set,
		// or one killed during the drain, is not drained.
		cls = engine.FailEndposReached
		reason = "reached its end position"
	case classes.slotLost:
		cls, reason = engine.FailSlotLost, classes.lastError
	case classes.changesLost && d.BaseCopyDone:
		cls, reason = engine.FailChangesLost, classes.lastError
	case !d.BaseCopyDone:
		cls, reason = engine.FailBaseCopy, firstNonEmpty(o.failureReason(ctx, m, d, classes), "the engine exited during the base copy")
		if classes.engineLock {
			reason = engineLockReason + " (" + reason + ")"
		}
	case classes.permanent:
		cls, reason = engine.FailPermanent, classes.lastError
	default:
		cls, reason = engine.FailTransient, firstNonEmpty(o.failureReason(ctx, m, d, classes), "the engine exited unexpectedly")
	}
	if classes.lastError == "" && st.Detail != "" {
		reason += " (" + st.Detail + ")"
	}
	o.endAttempt(ctx, d, st.ExitCode, reason)
	if st.ExitCode != nil {
		reason = fmt.Sprintf("%s (exit code %d)", reason, *st.ExitCode)
	}
	o.afterExit(ctx, m, d, cls, reason)
}

// engineLockReason marks a base-copy failure caused by pgcopydb's internal
// SQLite lock (F12).
const engineLockReason = "the engine's internal catalog was locked"

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (o *Orchestrator) attemptNumber(ctx context.Context, dbID string) int {
	var n int
	o.st.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(number),0) FROM attempts WHERE database_id=?`, dbID).Scan(&n)
	return n
}

// afterExit applies the retry policy to a database whose unit ended.
func (o *Orchestrator) afterExit(ctx context.Context, m Migration, d Database, cls, reason string) {
	o.tails.reset(m.ID, d.SourceName)
	switch cls {
	case engine.FailEndposReached:
		if d.State == DDraining {
			o.setDB(ctx, d.ID, map[string]any{"state": DDrained, "drained": 1})
			o.Event(ctx, m.ID, d.SourceName, "db_state", "info", d.SourceName+" reached its end position", nil)
			return
		}
		// An end position reached outside a cutover: treat as stopped.
		o.setDB(ctx, d.ID, map[string]any{"state": DStopped, "last_error": "the engine reached an end position outside a cutover"})
	case engine.FailSlotLost:
		o.setDB(ctx, d.ID, map[string]any{"state": DRestartRequired, "error_class": cls, "last_error": "The replication slot was invalidated (wal_status lost): " + reason})
		o.Event(ctx, m.ID, d.SourceName, "slot_lost", "critical", d.SourceName+": the replication slot was invalidated, so this database must restart from zero. Upwell never does this automatically.", map[string]any{"reason": reason})
	case engine.FailChangesLost:
		// D108: the target's replication origin points before what the
		// source slot still sends, into a CDC file that is gone: those
		// changes exist nowhere any more, and resuming would skip them.
		o.setDB(ctx, d.ID, map[string]any{"state": DRestartRequired, "error_class": cls, "next_retry_at": nil,
			"last_error": "The changes the target still needs (from its replication origin onward) are gone: the engine removed the file holding them and the source slot has moved past them (" + reason + "). Restart this database from zero; resuming would skip those changes."})
		o.Event(ctx, m.ID, d.SourceName, "changes_lost", "critical", d.SourceName+": the changes the target still needs are no longer available, so this database must restart from zero. Upwell never does this automatically.", map[string]any{"reason": reason})
	case engine.FailBaseCopy:
		v := o.globalSettings(ctx)
		underLimit := d.SizeBytes <= int64(v.Int("auto_restart_base_copy_max_gb"))<<30
		// F12: pgcopydb's own SQLite catalog lock is an engine-internal
		// transient fault, so it gets one automatic restart from zero (the
		// copy had not finished, so nothing on the target is kept).
		engineFlake := strings.HasPrefix(reason, engineLockReason) && d.AutoRestarts == 0
		// A deterministic failure (a full disk, a table that cannot be
		// copied) would otherwise loop: drop the target, copy, fail, forever.
		const maxAutoRestarts = 3
		if (v.Bool("auto_restart_base_copy") || engineFlake) && underLimit && d.AutoRestarts >= maxAutoRestarts {
			reason += fmt.Sprintf("; already restarted from zero automatically %d times, so Upwell stopped", d.AutoRestarts)
		} else if (v.Bool("auto_restart_base_copy") || engineFlake) && underLimit {
			o.setDB(ctx, d.ID, map[string]any{"auto_restarts": d.AutoRestarts + 1})
			o.Event(ctx, m.ID, d.SourceName, "auto_restart", "warning", d.SourceName+": base copy failed ("+reason+"); restarting from zero automatically (under the size limit)", nil)
			// O5: the reset runs outside the supervision tick (its 50 s
			// deadline cut it off on a slow target). Until it succeeds the
			// database stays in Restart required, so a console restart part-way
			// never copies into a target that was not reset.
			o.setDB(ctx, d.ID, map[string]any{"state": DRestartRequired, "error_class": cls, "last_error": "The base copy failed (" + reason + "); restarting it from zero automatically."})
			go o.autoRestart(context.WithoutCancel(ctx), m, d, cls, reason)
			return
		}
		o.setDB(ctx, d.ID, map[string]any{"state": DRestartRequired, "error_class": cls, "last_error": "The base copy failed: " + reason})
		o.Event(ctx, m.ID, d.SourceName, "base_copy_failed", "critical", d.SourceName+": the base copy failed ("+reason+"). Restart it from zero; resuming a base copy cannot guarantee consistency.", nil)
		go o.releaseFailedCopySlot(context.WithoutCancel(ctx), m, d)
	case engine.FailPermanent:
		o.setDB(ctx, d.ID, map[string]any{"state": DFailed, "error_class": cls, "last_error": reason})
		o.Event(ctx, m.ID, d.SourceName, "failed", "critical", d.SourceName+" failed: "+reason, nil)
	default:
		// Transient during CDC: automatic resume with backoff.
		v := o.globalSettings(ctx)
		now := store.Now()
		window := int64(0)
		if d.RetryWindow != nil {
			window = *d.RetryWindow
		}
		count := d.RetryCount
		if now-window > int64(time.Hour/time.Millisecond) {
			window, count = now, 0
		}
		maxPerHour := v.Int("retry_max_per_hour")
		if count >= maxPerHour {
			o.setDB(ctx, d.ID, map[string]any{"state": DFailed, "error_class": cls, "last_error": fmt.Sprintf("%s; %d automatic resumes in the last hour, so Upwell stopped retrying", reason, count), "next_retry_at": nil})
			o.Event(ctx, m.ID, d.SourceName, "failed", "critical", fmt.Sprintf("%s needs attention: %d automatic resumes in an hour (%s)", d.SourceName, count, reason), nil)
			return
		}
		base := float64(v.Int("retry_base_seconds"))
		cp := float64(v.Int("retry_cap_seconds"))
		delay := base
		for i := 0; i < count; i++ {
			delay *= 2
		}
		if delay > cp {
			delay = cp
		}
		delay = delay * (0.8 + 0.4*rand.Float64())
		next := now + int64(delay*1000)
		o.setDB(ctx, d.ID, map[string]any{"state": DStopped, "error_class": cls, "last_error": reason, "next_retry_at": next, "retry_count": count + 1, "retry_window_start": window})
		o.Event(ctx, m.ID, d.SourceName, "retry", "warning", fmt.Sprintf("%s stopped (%s); resuming automatically in %.0f s (attempt %d of %d this hour)", d.SourceName, reason, delay, count+1, maxPerHour), nil)
	}
}

// retries resumes databases whose automatic retry is due.
func (o *Orchestrator) retries(ctx context.Context, m Migration) {
	dbs, _ := o.ListDatabases(ctx, m.ID)
	now := store.Now()
	for _, d := range included(dbs) {
		if d.State == DStopped && d.NextRetryAt != nil && *d.NextRetryAt <= now {
			if err := o.resumeDB(ctx, m, d, "automatic resume"); err != nil {
				o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "automatic resume failed: %v", err)
				// A failed resume goes through the same policy as a failed run:
				// backoff and the hourly cap, or Restart required during the base copy.
				cls := engine.FailTransient
				if !d.BaseCopyDone {
					cls = engine.FailBaseCopy
				}
				o.afterExit(ctx, m, d, cls, "automatic resume failed: "+err.Error())
			}
		}
	}
}

// schedule starts pending databases up to the concurrency limit.
func (o *Orchestrator) schedule(ctx context.Context, m Migration, limit int) {
	if limit < 1 {
		limit = 4
	}
	// No launches during a cutover, except an offline migration's copy step
	// (D65), whose run is kept in the cutover state.
	if c := m.Flags.Cutover; c != nil && c.EndedAt == 0 && c.Phase != "copy" {
		return
	}
	dbs, _ := o.ListDatabases(ctx, m.ID)
	running := 0
	for _, d := range included(dbs) {
		if d.State == DPreparing || d.State == DBaseCopy {
			running++
		}
	}
	for _, d := range included(dbs) {
		if running >= limit {
			return
		}
		if d.State == DPending {
			running++
			o.launchAsync(ctx, m, d)
		}
	}
}

// autoRestart resets a failed base copy and queues it again (O5).
func (o *Orchestrator) autoRestart(ctx context.Context, m Migration, d Database, cls, reason string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	unlock := o.lock(m.ID)
	defer unlock()
	cur, err := o.GetDatabase(ctx, m.ID, d.ID)
	if err != nil || cur.State != DRestartRequired {
		return // restarted, aborted or cleaned up meanwhile
	}
	spec, err := o.dbSpec(ctx, m, cur)
	if err == nil {
		if _, err = o.eng.Cleanup(ctx, spec, engine.CleanupOptions{RemoveWorkDir: true}); err == nil {
			if err = o.clearRunState(ctx, m, cur); err == nil {
				err = resetTargetDB(ctx, spec, cur.Selection)
			}
		}
	}
	if err == nil {
		o.setDB(ctx, d.ID, map[string]any{"state": DPending, "base_copy_done": 0, "last_error": reason, "error_class": cls})
		return
	}
	// Copying again into a target that was not reset would mix data.
	reason += "; the automatic restart could not reset the target: " + err.Error()
	o.setDB(ctx, d.ID, map[string]any{"state": DRestartRequired, "error_class": cls, "last_error": "The base copy failed: " + reason})
	o.Event(ctx, m.ID, d.SourceName, "base_copy_failed", "critical", d.SourceName+": the base copy failed ("+reason+"). Restart it from zero; resuming a base copy cannot guarantee consistency.", nil)
}

// launching holds the database IDs whose launch goroutine is running.
var launching sync.Map

// launchAsync launches a database outside the supervision tick (O2): a launch
// (creating the target database, extensions, privilege checks, roles) can
// take longer than the tick's 50 s deadline, which cut it off half-way. The
// database is marked Preparing first, so neither the next tick nor
// reconciliation launches it twice; the goroutine then waits for the
// migration's lock (released when this tick ends) and launches only if the
// migration was not paused or aborted meanwhile.
func (o *Orchestrator) launchAsync(ctx context.Context, m Migration, d Database) {
	if _, busy := launching.LoadOrStore(d.ID, true); busy {
		return
	}
	o.setDB(ctx, d.ID, map[string]any{"state": DPreparing})
	go func() {
		defer launching.Delete(d.ID)
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Minute)
		defer cancel()
		unlock := o.lock(m.ID)
		defer unlock()
		cur, err := o.GetMigration(lctx, m.ID)
		dc, derr := o.GetDatabase(lctx, m.ID, d.ID)
		if err != nil || derr != nil || dc.State != DPreparing {
			return
		}
		if cur.Flags.Paused || cur.Flags.Aborted || (cur.Flags.Cutover != nil && cur.Flags.Cutover.EndedAt == 0 && cur.Flags.Cutover.Phase != "copy") {
			o.setDB(lctx, d.ID, map[string]any{"state": DPending})
			return
		}
		if err := o.launch(lctx, cur, dc); err != nil {
			o.logf("error", "orchestrator", m.ID, d.SourceName, "", "launch failed: %v", err)
		}
	}()
}

// dbFailed marks a database failed with a class.
func (o *Orchestrator) dbFailed(ctx context.Context, m Migration, d Database, cls, msg string) error {
	st := DFailed
	if cls == engine.FailTransient {
		st = DRestartRequired
	}
	o.setDB(ctx, d.ID, map[string]any{"state": st, "error_class": cls, "last_error": msg})
	o.Event(ctx, m.ID, d.SourceName, "failed", "critical", d.SourceName+": "+msg, nil)
	return fmt.Errorf("%s", msg)
}

// backlog is the source's current WAL position minus the engine's replay
// position (progress, not proof).
func (o *Orchestrator) backlog(ctx context.Context, spec engine.DatabaseSpec, replay string) int64 {
	if replay == "" || replay == "0/0" {
		return -1
	}
	cur, err := o.metrics.currentLSN(ctx, spec.SourceConn.WithDB(spec.Source))
	if err != nil {
		return -1
	}
	return pg.LSNDiff(cur, replay)
}

// heartbeatCurrent reports whether the latest heartbeat measurement, taken
// in the last minute, shows the target at most 30 s behind (three heartbeat
// intervals). WAL is the whole cluster's: a database without writes of its
// own streams its neighbours' changes too, and its byte backlog swings by
// hundreds of megabytes between the engine's position reports although
// nothing of its own is waiting (D109).
func (o *Orchestrator) heartbeatCurrent(ctx context.Context, m Migration, d Database) bool {
	if !o.Settings(ctx, m).Bool("heartbeat") {
		return false
	}
	lag, at, ok := o.metrics.LastAt(m.ID, d.SourceName, "heartbeat_latency_s")
	return ok && time.Since(at) <= time.Minute && lag <= 30
}

// maybeHeartbeat writes a periodic heartbeat every 10 s while streaming.
func (o *Orchestrator) maybeHeartbeat(ctx context.Context, m Migration, d Database, spec engine.DatabaseSpec) {
	if !o.Settings(ctx, m).Bool("heartbeat") || !d.BaseCopyDone || d.State == DDraining {
		return
	}
	if m.Flags.Cutover != nil && m.Flags.Cutover.EndedAt == 0 {
		return // no periodic heartbeats once a cutover begins
	}
	if !o.metrics.dueHeartbeat(d.ID) {
		return
	}
	c, err := pg.Connect(ctx, spec.SourceConn.WithDB(spec.Source), 10*time.Second)
	if err != nil {
		return
	}
	defer c.Close(ctx)
	c.Exec(ctx, `INSERT INTO upwell.heartbeat(kind, token) VALUES ('periodic', $1)`, store.NewID())
	c.Exec(ctx, `DELETE FROM upwell.heartbeat WHERE kind='periodic' AND written_at < now() - interval '1 hour'`)
}

// Reconcile runs once at startup: re-attach to running units, finish or roll
// back open intents, and resume what is safe after a reboot.
func (o *Orchestrator) Reconcile(ctx context.Context) {
	defer func() { o.Reconciled = true }()
	boot := bootID()
	var last string
	o.st.DB.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='_boot_id'`).Scan(&last)
	o.Rebooted = last != "" && last != `"`+boot+`"`
	o.st.DB.ExecContext(ctx, `INSERT INTO settings(key,value,updated_at) VALUES ('_boot_id',?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, `"`+boot+`"`, store.Now())
	// Open intents: record what the real world shows now.
	rows, err := o.st.DB.QueryContext(ctx, `SELECT id, action, target FROM intents WHERE outcome IS NULL`)
	if err == nil {
		type it struct{ id, action, target string }
		var open []it
		for rows.Next() {
			var x it
			rows.Scan(&x.id, &x.action, &x.target)
			open = append(open, x)
		}
		rows.Close()
		for _, x := range open {
			o.st.DB.ExecContext(ctx, `UPDATE intents SET outcome=?, outcome_at=? WHERE id=?`, "reconciled after restart", store.Now(), x.id)
		}
	}
	// Interrupted operations.
	o.st.DB.ExecContext(ctx, `UPDATE operations SET state='interrupted', ended_at=?, error='The app restarted while this operation ran; run it again to continue.' WHERE state='running'`, store.Now())
	ms, _ := o.ListMigrations(ctx)
	g := o.globalSettings(ctx)
	for _, m := range ms {
		if !m.Fixture && o.IsOffline(ctx, m) && m.Flags.Cutover != nil && m.Flags.Cutover.EndedAt == 0 && m.Flags.Cutover.Phase != "writers" && m.Flags.Cutover.Phase != "" {
			// The copy runs on in its units: continue the run, keeping the
			// freeze; the writes check at verification still decides.
			o.resumeOffline(ctx, m)
		} else if !m.Fixture && m.Flags.Freeze.Active() && m.Flags.Verdict != "GO" {
			// No cutover survives a restart: give the source its writes back.
			// Continuing the cutover re-checks that writes stopped (D48).
			if err := o.undoFreeze(ctx, m.ID, "Upwell", "Upwell restarted during the cutover"); err != nil {
				o.logf("error", "orchestrator", m.ID, "", "", "%v", err)
			}
		}
		if m.Fixture || !m.Flags.Started || m.Flags.CleanedUp {
			continue
		}
		o.updateFlags(ctx, m.ID, func(f *Flags) {
			f.PreflightRunning = false
			f.Verifying = false
			f.CleanupRunning = false
		})
		dbs, _ := o.ListDatabases(ctx, m.ID)
		var resumed, attention []string
		for _, d := range included(dbs) {
			if !activeDB[d.State] {
				continue
			}
			st, serr := o.run.Status(ctx, d.Instance)
			if serr != nil {
				// O1: decided by the next supervision pass instead.
				o.logf("warn", "orchestrator", m.ID, d.SourceName, "", "could not read the engine unit's state at startup: %v", serr)
				continue
			}
			if st.Active {
				// Engines outlive the app: re-attach the log tailer at its stored offset.
				o.tails.attach(m.ID, d.SourceName, o.runLog(d), o.attemptNumber(ctx, d.ID))
				if d.State == DPreparing {
					// The app stopped between starting the unit and recording it.
					o.setDB(ctx, d.ID, map[string]any{"state": DBaseCopy})
				}
				continue
			}
			if d.State == DPreparing && !o.Rebooted {
				// The app stopped while preparing the launch, before the engine
				// started: nothing was copied yet, so launch it again.
				o.endAttempt(ctx, d, nil, "console restarted while preparing")
				o.setDB(ctx, d.ID, map[string]any{"state": DPending, "last_error": "The console restarted while preparing this database; it is launched again."})
				continue
			}
			if !o.Rebooted {
				continue // supervision classifies the exit from the log
			}
			o.endAttempt(ctx, d, nil, "droplet rebooted")
			switch {
			case d.State == DPreparing || !d.BaseCopyDone:
				o.setDB(ctx, d.ID, map[string]any{"state": DRestartRequired, "last_error": "The droplet rebooted during the base copy."})
				attention = append(attention, d.SourceName)
			case g.Bool("auto_resume_after_reboot") && !m.Flags.Paused && !m.Flags.Aborted:
				o.setDB(ctx, d.ID, map[string]any{"state": DStopped, "next_retry_at": store.Now(), "last_error": "The droplet rebooted; resuming once the clusters are reachable."})
				resumed = append(resumed, d.SourceName)
			default:
				o.setDB(ctx, d.ID, map[string]any{"state": DStopped, "last_error": "The droplet rebooted; resume when ready."})
				attention = append(attention, d.SourceName)
			}
		}
		if o.Rebooted {
			o.Event(ctx, m.ID, "", "rebooted", "warning", fmt.Sprintf("The droplet rebooted. Resuming: %v. Needs attention: %v.", resumed, attention), map[string]any{"resumed": resumed, "attention": attention})
		} else {
			o.Event(ctx, m.ID, "", "app_restarted", "info", "Console restarted at "+time.Now().UTC().Format("15:04")+" UTC; migrations continued without interruption", nil)
		}
		o.refreshState(ctx, m.ID)
	}
}

func (o *Orchestrator) runLog(d Database) string {
	return o.cfg.RunsDir() + "/" + d.Instance + "/engine.log"
}

func diskUsage(path string) (pct float64, free int64, err error) {
	var st syscall.Statfs_t
	if err = syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	total := float64(st.Blocks) * float64(st.Bsize)
	avail := float64(st.Bavail) * float64(st.Bsize)
	if total == 0 {
		return 0, 0, nil
	}
	return (total - avail) / total * 100, int64(avail), nil
}

var _ = os.Getpid
