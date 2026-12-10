# Anco follow-up: overnight report, 10 December 2026

Branch `claude/new-session-agkd2d` (contains PR #11). Local clusters only: PostgreSQL 14 to 18 pairs, and the Anco-like PG16 pair built tonight. No customer cluster, credential or live migration was touched. Engine: pgcopydb `0.18+upwell.14`.

Decisions D117 to D149 are in `docs/DECISIONS.md`; each change has a row in `docs/PROGRESS.md` naming its test.

## Step 1: the Anco-like fixture

`spikes/env/anco-fixture.sh up` builds its own PG16 source and target (ports 58432 and 58433, under `/var/tmp/upwell-anco`), so pg_cron can be preloaded without touching the clusters the rest of the suite uses.

- **Source:**
  - doadmin owns every table and is not a superuser; a `doadmin_group` role.
  - pg_cron in `pg_catalog`, with its row security, and three jobs: every 10 seconds, every minute (a prune), and nightly.
  - `GRANT ALL ON FUNCTION pg_buffercache_pages() TO doadmin_group WITH GRANT OPTION`.
  - Three keyless tables, one pruned by a job.
  - A quoted mixed-case table (`"CustomerOrders"`), an overloaded function, a trigger function filling a queue table, and an expression index on a SQL function.
  - btree_gin, pg_trgm, pg_stat_statements, pg_buffercache and vector.
  - Four databases, `archive` idle.
- **Target:**
  - doadmin is not a superuser and owns its databases.
  - pg_stat_statements is preinstalled in defaultdb, and pg_cron is preloaded.
  - The tests create vector and pg_cron as the superuser, as the platform's allow list does.
- **pgBouncer:** `dev/screens-anco.sh` starts one in front of the target that knows only defaultdb.
- **Not covered by the fixture:** PG 17 client tools for version gating. Clients 14 to 18 are installed side by side, and D120 picks the right one per launch (`TestEngineUsesSourceClientVersion`).

`test/integration/anco_test.go` brings the fixture up and resets it for each test.

## Step 3: end-to-end scenarios

| Scenario | Result | Duration | Test | Notes |
| --- | --- | --- | --- | --- |
| Fixture happy path: four databases, base copy, streaming, cutover, verification | pass | 96 s | `TestAncoFixtureHappyPath` | Every object Deployed (17, 15, 15, 15), GO. Found and fixed D144 to D148 on the way. The first cutover is refused, naming the active pg_cron jobs; after pausing them, GO. pg_cron jobs are **not** created on the target (R4.5, open). |
| Pooler endpoint configured as the target | pass | 2 s | `TestPreflightPoolerEndpoint` | One `direct_endpoint` blocker naming the direct primary (D130); screenshot 04. |
| 17 client against the 16 target | pass | 26 s | `TestEngineUsesSourceClientVersion` | Not blocked: since D120 the engine uses the source's own client version, with clients 14 to 18 installed side by side. |
| Failed platform grant mid-copy | pass | 42 s | `TestCompatProviderExtensionsDedicatedUsers` | The `pg_buffercache_pages()` grant no longer fails the restore (D121, engine patch 0015), so there is nothing to Skip. Skip itself (R0.4) is not built. |
| Fixed cause, then Retry | not run |  |  | Not run: Retry (R0.4) is not built. |
| defaultdb fails; the other three continue | pass | 96 s | `TestExcludeFailedDatabase` | Also on the fixture (screenshots 06, 08, 10): archive failed, three stayed in sync, archive was excluded, and the cutover ran for the three. |
| Run again after a failure | pass (unit test) | 0.06 s | `TestFreshStartReadsTheNewLogFromTheStart` | The new run's errors are shown, not the old run's (D119). |
| Copy process killed | pass | 67 s | `TestCopyProcessDiedSilently` | Failed from the process titles, not only the log (D140). |
| Row deleted on the target before cutover | pass | 49 s | `TestVerifyDeletedRowBlocksCutover` | NO-GO; `full_compare` names `public.orders` and the key range. |
| pgbench at 300 TPS during a long base copy | pass | 244 s | `TestEngineKilledUnderLoadLosesNothing` | Not run as written. The nearest test: the engine is killed under pgbench load, with zero rows lost. |
| Daily prune on a keyless table | pass | 201 s | `TestKeylessBulkDeleteApply` | 20 000 deletes on a 40 000-row keyless table had not applied after 3 min. Preflight now warns (D149); the apply itself is still slow (R1.4). |
| Restart from zero after a partial run | pass | 67 s | `TestNothingLeftBehind` | Work directory, spool, catalogs and state on the runner are empty before the new run (D141). |

## Full suite

Two full runs of the integration suite on PostgreSQL 16, each split over two cluster pairs (55432/55433 and 56016/57016), with engine `0.18+upwell.14`, plus `go test ./internal/...` and `go vet`.

**Run 2 (current head, 153 tests):**
- 149 passed, 2 failed, 1 skipped.
- `TestCollationFallbackWarned` and `TestPreflightXMLSupport` failed because of an environment I set up wrongly, not because of the code:
  - Both had always been skipped in this container, because their PG18 target on port 55434 does not exist here.
  - I started a packaged PG18 there for this run. These tests need the custom build without ICU and XML support, whose fallbacks they check.
  - The packaged server has both, and refuses origin grants in databases created from template0. That cluster is stopped again.
- `TestApplyThroughput` is a measurement that runs only on request (`UPWELL_MEASURE=1`).

**Run 1 (the head before the fixture work, 148 tests):**
- 140 passed, 2 failed, 6 skipped.
- `TestEngineConnectionsKeepAlive` needed `ss`, missing in this container until iproute2 was installed.
- `TestBaseCopyTargetRestarted` restarted another pair's target; that harness bug is fixed.
- Both pass on rerun, and again in run 2.

## Bug-hunt log

Every scenario tried tonight, what happened, and for each bug its reproduction and test.

1. **Selection end to end, Restart from zero.**
   - What happened: the restart dropped the whole target database, including a table the target had of its own. That is data loss.
   - Repro: `TestSelectionEndToEnd`, where the target has `public.mine` and the source's `mine` is left out, then restart from zero.
   - Status: fixed (D122). The reset is scoped to the selection.
2. **Selection with quoted names.**
   - What happened: pgcopydb keeps the closing quote of a quoted table name in its filters file, and builds SQL array literals from filter names without escaping (`malformed array literal: "{skip",mine"}"`).
   - Status: worked around (D122). Names are written unquoted. Names it cannot carry (quotes, commas, braces, backslashes, `=`, `;`, `#`, brackets, newlines, edge spaces) are blocking problems that state the fix. Engine bug not patched.
3. **Preflight with a selection.**
   - What happened: `dst_conflicts` and `replica_identity` judged tables the selection leaves out, so the migration was blocked by the target's own table.
   - Repro: `TestPreflightFollowsSelection`.
   - Status: fixed.
4. **Fixture, preflight on defaultdb.**
   - What happened: pg_cron's `cron.job` and `cron.job_run_details` (superuser-owned, with row security) were a hard `row_security` blocker.
   - Repro: `TestExtensionTablesAreNotUserTables`.
   - Status: fixed (D144).
   - Note: my first fix also stopped them from forcing test_decoding. The fixture showed that was wrong: the engine's `FOR TABLE` publication includes an extension's configuration tables (`must be owner of table job`), so that half was reverted before commit.
5. **Fixture, four databases launched.**
   - What happened: the target user could not create `vector` (not a trusted extension). archive failed at launch after a preflight that said nothing.
   - Repro: `TestPreflightNamesUncreatableExtension`.
   - Status: fixed (D145) as a warning, because a platform allow list is not always visible to a session.
6. **Fixture, streaming.**
   - What happened: pg_cron's run history (`cron.job_run_details`) streamed into the target, `permission denied for table job_run_details`, and defaultdb failed 10 seconds after the first job ran. The other three databases kept streaming.
   - Repro: `TestAncoFixtureHappyPath`.
   - Status: fixed (D146). Extension configuration tables go into the engine's exclude filter.
7. **Fixture, cutover sequence step.**
   - What happened: `permission denied for sequence jobid_seq`, NO-GO although the data matched.
   - Repro: `TestSequenceSyncLeavesExtensionSequences`.
   - Status: fixed (D147).
8. **Fixture, verification.**
   - What happened: row counts failed on `cron.job_run_details` ("query would be affected by row-level security policy").
   - Repro: `TestAncoFixtureHappyPath`.
   - Status: fixed (D147).
9. **Fixture, cutover with pg_cron running.**
   - What happened: the "writers stopped" sample saw no row changes, the 10-second job wrote again, and the result was NO-GO after the drain, without naming the writer.
   - Repro: `TestAncoFixtureHappyPath`.
   - Status: fixed (D148). Active jobs in migrated databases fail the writers step by name.
   - Also found: `cron.alter_job` is the superuser's by default in pg_cron 1.6, so the message gives `cron.unschedule` as well.
10. **Fixture, after the cutover.**
    - What happened: the target's `cron.job` is empty. The jobs are not carried over when the target already has pg_cron (as the platform installs it).
    - Status: **open** (R4.5). Recorded in D146 and D148.
11. **Keyless prune.**
    - What happened: 20 000 deletes on a 40 000-row keyless table had not applied after 3 minutes, and nothing warned.
    - Repro: `TestKeylessBulkDeleteApply`.
    - Status: warned in preflight (D149). The apply is still slow (R1.4).
12. **Row deleted on the target before cutover.**
    - What happened: NO-GO, and `full_compare` names `public.orders` and the key range.
    - Repro: `TestVerifyDeletedRowBlocksCutover`.
    - Status: already correct; the test pins it down.
13. **One failed database beside three streaming** (fixture, archive cannot create vector).
    - What happened: the three stayed in sync. After archive was excluded the cutover ran for the three, and a row deleted on the target gave NO-GO for shop.
    - Evidence: screenshots 06, 08 and 10.
    - Status: as designed (D143).
14. **Suite against another cluster pair.**
    - What happened: `TestBaseCopyTargetRestarted` restarted the default pair's target whatever pair the suite used, cutting a concurrent run.
    - Status: fixed in the harness.
15. **An interrupted test run.**
    - What happened: engines keep running after the test process is killed (they are detached units, by design). Their slots then stop the fixture's `DROP DATABASE`, and the target keeps `upwell.heartbeat`.
    - Status: the fixture now drops leftover slots, publications, origins and the upwell schema. Not a product bug: Upwell's own Clean up removes them.
16. **Environment.** `TestEngineConnectionsKeepAlive` needs `ss`, which this container lacked. iproute2 was installed, and it passes.

## Not done, and why

- **R0.4 Retry and Skip on failed objects.**
  - Not built. The failure that motivated it, the platform grant on `pg_buffercache_pages()`, no longer fails at all (D121, engine patch 0015), and the object list shows failed restore statements (D123).
  - Retry and Skip need the engine to re-run single restore items mid-copy. That is a larger engine change than tonight allowed.
- **R0.3 full per-table data view** (mode, copy %, lag, last error per table). Not built: the object list (D123) and watched tables cover part of it.
- **R1.2 apply-progress watchdog test under frozen apply.** Not written tonight. The existing stall tests (`TestApplyStallDetected`, `TestApplyWatchStall`) cover detection.
- **R1.1 pinned-engine qualification** (pgcopydb main with the #1084 fix). Not started; the default engine is unchanged.
- **R1.4 keyless apply modes, and R4.5 moving pg_cron jobs** (paused until cutover). Both found tonight as real gaps (items 10 and 11 above). Both are warned about or blocked on, not solved.
- **Step 3 scenarios not run as written:**
  - pgbench at 300 TPS during a long base copy. The nearest existing test is `TestEngineKilledUnderLoadLosesNothing`.
  - Failed platform grant with Skip, and Retry after a fix (R0.4).
- **Screenshots not captured:**
  - The Retry and Skip dialogs and the per-table data view (not built).
  - The cutover page refusing because of pg_cron: the refusal is in the operation's error, which the script's text wait did not find. The message is in the `TestAncoFixtureHappyPath` log.
  - The preflight keyless-table warning: the fixture's keyless tables are under its 10 000-row threshold.

## Screenshots

In `docs/screenshots/2026-12-10/`, from `dev/screens-anco.sh` against the fixture:

- `01-object-picker.png`: choosing a database's objects in the wizard, in "everything except" mode.
- `02-object-picker-filtered.png`: filtered by name, the quoted mixed-case table ticked, its trigger listed with it.
- `03-object-picker-dependents.png`: back in the wizard: shop shows "1 left out".
- `04-preflight-pooler.png`: a target through a pgBouncer that knows only defaultdb: one endpoint blocker, no cascade.
- `06-databases-one-failed.png`: archive failed (its target cannot create vector), three databases in sync.
- `07-object-status.png`: shop's objects on the target, extensions as single entries, `audit_trail` Skipped ("left out by you").
- `08-exclude-failed-database.png`: excluding the failed archive from the migration, with the typed name.
- `10-verification-no-go.png`: one row deleted on the target: NO-GO for shop, with the failed checks.
- `11-events.png`: events: each database's base copy duration and the timeline (the selection events are further down).
- `12-report.png`: the run report.
