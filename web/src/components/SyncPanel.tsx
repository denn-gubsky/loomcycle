import { useCallback, useEffect, useRef, useState } from "react";
import {
  syncGetBinding,
  syncListConflicts,
  syncListFolders,
  syncResolveConflict,
  syncRun,
  type BrowseScope,
  type DocScope,
  type SyncBinding,
  type SyncConflict,
  type SyncDirection,
  type SyncTarget,
} from "../api";
import ErrorNotice from "./ErrorNotice";
import { useKnowledgeT } from "../i18n/knowledge";

// SyncPanel is the Sync panel (RFC IC P4, 3.9) on a document and on a folder: the
// binding to its outside copy with its state, a sync with a direction, the
// plan diff_remote reads, and the open conflict records with both versions side
// by side, each settled with resolve_conflict. Every op is the Document tool's
// own over /v1/_document, so the server asks each its access checks; a refusal
// shows as the error it is. A document or folder that is not bound shows
// nothing: binding stays a Document op (set_remote).

const DIRECTIONS: SyncDirection[] = ["pull", "push", "both"];

/** The report a sync or diff_remote answered, as short "key: value" lines for
 *  the numbers and states a person reads first; the full JSON stays below. */
export function syncReportLines(r: Record<string, unknown>): string[] {
  const keys = ["state", "dry_run", "written", "updated", "created", "moved", "outgoing", "unchanged", "commit"];
  const out: string[] = [];
  for (const k of keys) {
    const v = r[k];
    if (v === undefined || v === null || v === "") continue;
    out.push(`${k}: ${String(v)}`);
  }
  for (const k of ["conflicts", "removed_here", "removed_on_remote", "skipped"]) {
    const v = r[k];
    if (Array.isArray(v) && v.length > 0) out.push(`${k}: ${v.length}`);
  }
  return out;
}

export default function SyncPanel({
  target,
  scope,
  browse,
  onSynced,
}: {
  target: SyncTarget;
  scope: DocScope;
  browse?: BrowseScope;
  onSynced?: () => void;
}) {
  const t = useKnowledgeT();
  const [binding, setBinding] = useState<SyncBinding | null>(null);
  const [direction, setDirection] = useState<SyncDirection>("pull");
  const [conflicts, setConflicts] = useState<SyncConflict[]>([]);
  const [report, setReport] = useState<Record<string, unknown> | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const documentId = "document_id" in target ? target.document_id : "";
  const targetKey = "document_id" in target ? `d:${target.document_id}` : `f:${target.under_path}`;
  // The direction starts at the binding's, once per target: a reload after a
  // sync must not undo the person's choice.
  const directionFor = useRef("");

  const load = useCallback(async () => {
    try {
      const b = await syncGetBinding(target, scope, browse);
      setBinding(b);
      if (b.bound && b.direction && directionFor.current !== targetKey) {
        directionFor.current = targetKey;
        setDirection(b.direction);
      }
      if (b.bound && documentId) {
        const c = await syncListConflicts(documentId, scope, browse);
        setConflicts(c.conflicts ?? []);
      } else {
        setConflicts([]);
      }
    } catch {
      // A binding the caller may not read, or a scope with no sync tables, is
      // no panel: the page is about the document, not its sync.
      setBinding(null);
    }
    // targetKey stands for target, whose object identity changes each render.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [targetKey, scope, browse?.scopeId, browse?.tenant]);

  useEffect(() => {
    void load();
  }, [load]);

  async function run(dryRun: boolean) {
    setBusy(true);
    setError(null);
    try {
      setReport(await syncRun(target, scope, direction, dryRun, browse));
      if (!dryRun) onSynced?.();
      await load();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  async function resolve(c: SyncConflict, take: "local" | "remote") {
    setBusy(true);
    setError(null);
    try {
      await syncResolveConflict(c.document_id, c.id, take, scope, browse);
      onSynced?.();
      await load();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  if (!binding || !binding.bound) {
    return null;
  }
  const last = binding.last_sync_at ? new Date(binding.last_sync_at / 1e6).toLocaleString() : t("knowledge.sync.never");
  return (
    <details className="sync-panel" open={conflicts.length > 0}>
      <summary>
        {t("knowledge.sync.summary", { state: binding.state ?? "", source: binding.source ?? "" })}
      </summary>
      <dl className="sync-panel-binding">
        <dt>{t("knowledge.sync.remote")}</dt>
        <dd>
          <code>{binding.remote_ref}</code> ({binding.kind})
        </dd>
        <dt>{t("knowledge.sync.direction")}</dt>
        <dd>
          {binding.direction}
          {binding.auto ? ` · ${t("knowledge.sync.auto")}` : ""}
        </dd>
        <dt>{t("knowledge.sync.conflictRule")}</dt>
        <dd>{binding.conflict_rule}</dd>
        <dt>{t("knowledge.sync.lastSync")}</dt>
        <dd>
          {last}
          {binding.last_outcome ? ` (${binding.last_outcome})` : ""}
        </dd>
      </dl>
      <div className="sync-panel-actions">
        <label>
          {t("knowledge.sync.runDirection")}{" "}
          <select value={direction} onChange={(e) => setDirection(e.target.value as SyncDirection)} disabled={busy}>
            {DIRECTIONS.map((d) => (
              <option key={d} value={d}>
                {d}
              </option>
            ))}
          </select>
        </label>
        <button type="button" onClick={() => void run(true)} disabled={busy}>
          {t("knowledge.sync.preview")}
        </button>
        <button type="button" onClick={() => void run(false)} disabled={busy}>
          {t("knowledge.sync.run")}
        </button>
      </div>
      {error ? <ErrorNotice error={error} /> : null}
      {report && (
        <div className="sync-panel-report">
          <ul>
            {syncReportLines(report).map((l) => (
              <li key={l}>
                <code>{l}</code>
              </li>
            ))}
          </ul>
          <details>
            <summary>{t("knowledge.sync.fullReport")}</summary>
            <pre>{JSON.stringify(report, null, 2)}</pre>
          </details>
        </div>
      )}
      {conflicts.length > 0 && (
        <div className="sync-panel-conflicts">
          <h4>{t("knowledge.sync.conflicts", { count: conflicts.length })}</h4>
          {conflicts.map((c) => (
            <div key={c.id} className="sync-conflict">
              <div className="sync-conflict-head">
                <code>{c.anchor || c.part || "head"}</code> · {t("knowledge.sync.kept", { kept: c.kept })}
              </div>
              <div className="sync-conflict-sides">
                <div>
                  <h5>{t("knowledge.sync.local")}</h5>
                  <pre>{c.local.body}</pre>
                  <button type="button" onClick={() => void resolve(c, "local")} disabled={busy}>
                    {t("knowledge.sync.takeLocal")}
                  </button>
                </div>
                <div>
                  <h5>{t("knowledge.sync.remoteSide")}</h5>
                  <pre>{c.remote.body}</pre>
                  <button type="button" onClick={() => void resolve(c, "remote")} disabled={busy}>
                    {t("knowledge.sync.takeRemote")}
                  </button>
                </div>
              </div>
            </div>
          ))}
        </div>
      )}
    </details>
  );
}

/** FolderSyncList lists a scope's folder bindings, each with its Sync panel:
 *  the folder half of the panel, on the Paths page. Nothing when no folder of
 *  the scope is bound. */
export function FolderSyncList({ scope, browse }: { scope: DocScope; browse?: BrowseScope }) {
  const t = useKnowledgeT();
  const [folders, setFolders] = useState<SyncBinding[]>([]);
  useEffect(() => {
    let live = true;
    // A scope the caller may not list shows nothing, as one with no folders.
    syncListFolders(scope, browse)
      .then((r) => live && setFolders(r.folders ?? []))
      .catch(() => live && setFolders([]));
    return () => {
      live = false;
    };
  }, [scope, browse?.scopeId, browse?.tenant]); // eslint-disable-line react-hooks/exhaustive-deps
  if (folders.length === 0) return null;
  return (
    <section className="folder-sync-list">
      <h3>{t("knowledge.sync.folders")}</h3>
      {folders.map((f) =>
        f.under_path ? (
          <div key={f.under_path} className="folder-sync-item">
            <code>{f.under_path}</code>
            <SyncPanel target={{ under_path: f.under_path }} scope={scope} browse={browse} />
          </div>
        ) : null,
      )}
    </section>
  );
}
