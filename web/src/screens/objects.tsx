import { Fragment, useEffect, useMemo, useState } from "react";
import { api, ApiError } from "../lib/api";
import { bytes, count } from "../lib/format";
import type { Database, InventoryItem, ObjRef, Selection, SelectionPreview } from "../lib/types";
import { Card, Dialog, Empty, ErrorState, Skeleton } from "../components/ui";

// D122: choose which of a database's objects the migration carries.

const KIND_LABEL: Record<string, string> = { schema: "Schema", table: "Table", view: "View", matview: "Materialized view", function: "Function", procedure: "Procedure", trigger: "Trigger" };

export function objKey(o: ObjRef): string {
  return [o.kind, o.schema, o.table || "", o.name, o.args || ""].join("\u0001");
}

export function objLabel(o: ObjRef): string {
  if (o.kind === "schema") return o.schema;
  if (o.kind === "function" || o.kind === "procedure") return `${o.schema}.${o.name}(${o.args || ""})`;
  if (o.kind === "trigger") return `${o.name} on ${o.schema}.${o.table}`;
  return `${o.schema}.${o.name}`;
}

export function selectionSummary(s?: Selection): string {
  const n = s?.objects?.length || 0;
  if (!s || !s.mode || n === 0) return "All objects";
  return s.mode === "only" ? `Only ${n} chosen` : `${n} left out`;
}

export function SelectionButton({ migrationId, db, onSaved, disabled }: { migrationId: string; db: Database; onSaved: () => void; disabled?: boolean }) {
  const [open, setOpen] = useState(false);
  return (
    <>
      <button className="ghost small" onClick={() => setOpen(true)} disabled={disabled} aria-label={`Choose objects of ${db.source_name}`}>{selectionSummary(db.selection)}</button>
      {open && <ObjectPicker migrationId={migrationId} db={db} onClose={() => setOpen(false)} onSaved={() => { setOpen(false); onSaved(); }} />}
    </>
  );
}

function ObjectPicker({ migrationId, db, onClose, onSaved }: { migrationId: string; db: Database; onClose: () => void; onSaved: () => void }) {
  const base = `/api/v1/migrations/${migrationId}/databases/${encodeURIComponent(db.source_name)}`;
  const [items, setItems] = useState<InventoryItem[]>();
  const [err, setErr] = useState<ApiError>();
  const [mode, setMode] = useState<Selection["mode"]>(db.selection?.mode || "");
  const [chosen, setChosen] = useState<Set<string>>(new Set((db.selection?.objects || []).map(objKey)));
  const [filter, setFilter] = useState("");
  const [kind, setKind] = useState("all");
  const [busy, setBusy] = useState(false);
  const [preview, setPreview] = useState<SelectionPreview>();
  useEffect(() => {
    api.get<InventoryItem[]>(`${base}/objects`).then(setItems, (e) => setErr(e as ApiError));
  }, [base]);
  const shown = useMemo(() => {
    const f = filter.trim().toLowerCase();
    return (items || []).filter((o) => (kind === "all" || o.kind === kind) && (mode !== "only" || o.kind === "schema" || o.kind === "table") && (!f || objLabel(o).toLowerCase().includes(f)));
  }, [items, filter, kind, mode]);
  const toggle = (o: ObjRef) => {
    const k = objKey(o);
    const n = new Set(chosen);
    if (n.has(k)) n.delete(k); else n.add(k);
    setChosen(n);
    setPreview(undefined);
  };
  const allShown = shown.length > 0 && shown.every((o) => chosen.has(objKey(o)));
  const toggleShown = () => {
    const n = new Set(chosen);
    for (const o of shown) { if (allShown) n.delete(objKey(o)); else n.add(objKey(o)); }
    setChosen(n);
    setPreview(undefined);
  };
  const sel = (): Selection => {
    if (!mode) return { mode: "" };
    const objs = (items || []).filter((o) => chosen.has(objKey(o)) && (mode !== "only" || o.kind === "schema" || o.kind === "table"))
      .map(({ kind: k, schema, name, args, table }) => ({ kind: k, schema, name, args, table }));
    return { mode, objects: objs };
  };
  const save = async () => {
    setBusy(true); setErr(undefined);
    try {
      const p = await api.put<SelectionPreview>(`${base}/selection`, sel());
      setPreview(p);
      if (p.problems.length === 0) onSaved();
    } catch (e) { setErr(e as ApiError); } finally { setBusy(false); }
  };
  const nChosen = sel().objects?.length || 0;
  return (
    <Dialog wide title={`Objects of ${db.source_name}`} onClose={onClose} footer={
      <>
        <span className="muted small" style={{ marginRight: "auto" }}>{!mode ? "Every object is migrated." : mode === "only" ? `${nChosen} table(s) or schema(s) chosen; everything else is left out.` : `${nChosen} object(s) left out.`}</span>
        <button className="ghost" onClick={onClose}>Cancel</button>
        <button className="primary" onClick={save} disabled={busy || (mode === "only" && nChosen === 0)}>{busy && <span className="spin" />}Save selection</button>
      </>
    }>
      <div className="stack">
        <fieldset className="row" style={{ gap: 16, border: 0, padding: 0 }}>
          <legend className="sr-only">What to migrate</legend>
          <label><input type="radio" name="selmode" checked={!mode} onChange={() => { setMode(""); setPreview(undefined); }} /> Everything</label>
          <label><input type="radio" name="selmode" checked={mode === "exclude"} onChange={() => { setMode("exclude"); setPreview(undefined); }} /> Everything except the objects ticked</label>
          <label><input type="radio" name="selmode" checked={mode === "only"} onChange={() => { setMode("only"); setPreview(undefined); }} /> Only the tables and schemas ticked</label>
        </fieldset>
        <p className="muted small">Objects that need something left out go with it (a view on a table left out, a trigger whose function is left out) and are listed when you save. Changes to tables left out are not streamed, and the cutover's verification compares only what is migrated. The selection can be changed until the migration starts.</p>
        {mode && (
          <>
            <div className="row" style={{ gap: 8 }}>
              <input type="search" placeholder="Filter by name" aria-label="Filter objects" value={filter} onChange={(e) => setFilter(e.target.value)} style={{ flex: 1 }} />
              <select aria-label="Object kind" value={kind} onChange={(e) => setKind(e.target.value)}>
                <option value="all">All kinds</option>
                {Object.entries(KIND_LABEL).filter(([k]) => mode !== "only" || k === "schema" || k === "table").map(([k, l]) => <option key={k} value={k}>{l}</option>)}
              </select>
            </div>
            {err && <ErrorState error={err} />}
            {!items && !err ? <Skeleton lines={6} /> : shown.length === 0 ? <Empty title="No objects match" /> : (
              <div className="tablewrap" style={{ maxHeight: 380, overflow: "auto" }}>
                <table className="data" aria-label={`Objects of ${db.source_name}`}>
                  <thead><tr>
                    <th style={{ width: 40 }}><input type="checkbox" aria-label="Tick every object shown" checked={allShown} onChange={toggleShown} /></th>
                    <th>Kind</th><th>Name</th><th>Owner</th><th className="num">Size</th><th className="num">Rows (est.)</th>
                  </tr></thead>
                  <tbody>
                    {shown.slice(0, 1000).map((o) => (
                      <tr key={objKey(o)}>
                        <td><input type="checkbox" aria-label={`${KIND_LABEL[o.kind]} ${objLabel(o)}`} checked={chosen.has(objKey(o))} onChange={() => toggle(o)} /></td>
                        <td className="muted">{KIND_LABEL[o.kind] || o.kind}</td>
                        <td className="mono">{objLabel(o)}</td>
                        <td className="muted">{o.owner}</td>
                        <td className="num">{o.size_bytes ? bytes(o.size_bytes) : ""}</td>
                        <td className="num">{o.rows ? count(o.rows) : ""}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
            {shown.length > 1000 && <div className="muted small">Showing 1,000 of {shown.length}; filter to find the rest.</div>}
          </>
        )}
        {preview && preview.problems.length > 0 && (
          <div className="callout crit" role="alert">
            <div className="body">
              <strong>This selection cannot be migrated as chosen.</strong>
              <span>It is saved, and preflight blocks the start until it is fixed:</span>
              <ul>{preview.problems.map((p) => <li key={p}>{p}</li>)}</ul>
            </div>
          </div>
        )}
        {preview && preview.skipped.length > 0 && (
          <details open={preview.problems.length > 0}>
            <summary>{preview.skipped.length} object(s) left out</summary>
            <ul className="small">{preview.skipped.map((s) => <li key={s.kind + s.name}><span className="mono">{s.name}</span> <span className="muted">({s.kind}): {s.reason}</span></li>)}</ul>
          </details>
        )}
      </div>
    </Dialog>
  );
}

// D123: each source object's status on the target, from both catalogs.
export interface ObjectState extends InventoryItem { display: string; status: "pending" | "deployed" | "failed" | "skipped"; reason?: string; statement?: string; error?: string; target_rows?: number; target_size_bytes?: number }

const STATUS_KIND: Record<string, string> = { deployed: "ok", pending: "neutral", failed: "crit", skipped: "warn" };
const STATUS_LABEL: Record<string, string> = { deployed: "Deployed", pending: "Pending", failed: "Failed", skipped: "Skipped" };

export function ObjectStatusCard({ mig, db }: { mig: string; db: string }) {
  const [rows, setRows] = useState<ObjectState[]>();
  const [err, setErr] = useState<ApiError>();
  const [status, setStatus] = useState("all");
  const [kind, setKind] = useState("all");
  const [q, setQ] = useState("");
  const [open, setOpen] = useState<string>();
  const load = () => api.get<ObjectState[]>(`/api/v1/migrations/${mig}/databases/${encodeURIComponent(db)}/objects/status`).then((r) => { setRows(r); setErr(undefined); }, (e) => setErr(e as ApiError));
  useEffect(() => { load(); const t = setInterval(load, 30000); return () => clearInterval(t); // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mig, db]);
  const counts: Record<string, number> = {};
  for (const r of rows || []) counts[r.status] = (counts[r.status] || 0) + 1;
  const f = q.trim().toLowerCase();
  const shown = (rows || []).filter((r) => (status === "all" || r.status === status) && (kind === "all" || r.kind === kind) && (!f || objLabel(r).toLowerCase().includes(f)))
    .sort((a, b) => (a.status === "failed" ? 0 : 1) - (b.status === "failed" ? 0 : 1));
  return (
    <Card title="Objects" actions={<button className="ghost" onClick={load}>Refresh</button>}>
      <p className="muted small">Every schema object of the source database and where it stands on the target, from the catalogs of both sides (refreshed every 30 seconds). Extensions are single entries. Skipped objects were left out by the object selection; a failed one is missing on the target after the copy, with the restore statement and error when the engine logged one.</p>
      <div className="row" style={{ gap: 8, flexWrap: "wrap" }} role="group" aria-label="Filter by status">
        {["all", "failed", "skipped", "pending", "deployed"].map((s) => (
          <button key={s} className={status === s ? "primary small" : "ghost small"} aria-pressed={status === s} onClick={() => setStatus(s)}>
            {s === "all" ? `All ${rows?.length ?? ""}` : `${STATUS_LABEL[s]} ${counts[s] || 0}`}
          </button>
        ))}
        <select aria-label="Object kind" value={kind} onChange={(e) => setKind(e.target.value)}>
          <option value="all">All kinds</option>
          {["extension", ...Object.keys(KIND_LABEL)].map((k) => <option key={k} value={k}>{k === "extension" ? "Extension" : KIND_LABEL[k]}</option>)}
        </select>
        <input type="search" placeholder="Filter by name" aria-label="Filter objects by name" value={q} onChange={(e) => setQ(e.target.value)} style={{ flex: 1, minWidth: 160 }} />
      </div>
      {err ? <ErrorState error={err} retry={load} /> : !rows ? <Skeleton lines={5} /> : shown.length === 0 ? <Empty title="No objects match" /> : (
        <div className="tablewrap" style={{ maxHeight: 480, overflow: "auto" }}>
          <table className="data" aria-label={`Objects of ${db}`}>
            <thead><tr><th>Status</th><th>Kind</th><th>Name</th><th className="num">Source rows (est.)</th><th className="num">Target rows (est.)</th><th>Reason</th></tr></thead>
            <tbody>
              {shown.slice(0, 1000).map((r) => {
                const k = objKey(r);
                return (
                  <Fragment key={k}>
                    <tr onClick={() => r.statement && setOpen(open === k ? undefined : k)} style={{ cursor: r.statement ? "pointer" : undefined }}>
                      <td><span className={`pill ${STATUS_KIND[r.status]}`}>{STATUS_LABEL[r.status]}</span></td>
                      <td className="muted">{r.kind === "extension" ? "Extension" : KIND_LABEL[r.kind] || r.kind}</td>
                      <td className="mono">{r.kind === "extension" ? `${r.name} ${r.args || ""}` : objLabel(r)}</td>
                      <td className="num">{r.kind === "table" ? count(r.rows || 0) : ""}</td>
                      <td className="num">{r.kind === "table" && r.status === "deployed" ? count(r.target_rows || 0) : ""}</td>
                      <td className="small">{r.reason || ""}{r.statement ? (open === k ? " ▾" : " ▸") : ""}</td>
                    </tr>
                    {open === k && r.statement && (
                      <tr><td colSpan={6}>
                        <div className="stack small">
                          <div><strong>Error</strong> <span className="mono wrapany">{r.error}</span></div>
                          <div><strong>Statement</strong> <span className="mono wrapany">{r.statement}</span></div>
                        </div>
                      </td></tr>
                    )}
                  </Fragment>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </Card>
  );
}
