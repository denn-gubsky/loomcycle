import type {
  MemoryEmbedModelStats,
  MemoryEmbeddingMeta,
  MemoryEntry,
  MemoryReembedResponse,
  MemoryScopeIDSummary,
} from "../types";
import type { MemoryDataLayer } from "../lib/dataLayer";
import { countLabel, keyPath } from "../lib/keyTree";
import { formatTime, setTime } from "../lib/entryTime";
import { DetailHeader, MetaGrid, type Crumb } from "./Pane";

// The Entries tab's right pane, one view per kind of tree selection: a key
// (its value), a folder (what it holds), a subject (its size, embeddings and
// the embedding maintenance that applies to it).

export type MaintState =
  | { kind: "backfill"; resp: Awaited<ReturnType<MemoryDataLayer["backfillEmbeddings"]>> }
  | { kind: "purge"; resp: Awaited<ReturnType<MemoryDataLayer["purgeStaleEmbeddings"]>> };

// The breadcrumb's leading crumbs: the scope, then the subject (selectable).
export interface CrumbBase {
  scope: string;
  subjectLabel: string;
  onSelectSubject: () => void;
}

function baseCrumbs(b: CrumbBase): Crumb[] {
  return [{ label: b.scope, title: `${b.scope} scope` }, { label: b.subjectLabel, onClick: b.onSelectSubject }];
}

function Time({ t }: { t: string }) {
  return (
    <time dateTime={t} title={t}>
      {formatTime(t)}
    </time>
  );
}

export function EntryDetail({
  base,
  entry,
  embedding,
  onSelectFolder,
  onEdit,
  onDelete,
}: {
  base: CrumbBase;
  entry: MemoryEntry;
  embedding?: MemoryEmbeddingMeta;
  onSelectFolder: (prefix: string) => void;
  onEdit: () => void;
  onDelete: () => void;
}) {
  const path = keyPath(entry.key);
  const crumbs: Crumb[] = [
    ...baseCrumbs(base),
    ...path.folders.map((f) => ({ label: f.name || "(empty)", title: f.prefix, onClick: () => onSelectFolder(f.prefix) })),
    { label: path.leaf, title: entry.key },
  ];
  const expires = setTime(entry.expires_at);
  const observed = setTime(entry.observed_at);
  const validAt = setTime(entry.valid_at);
  const invalidAt = setTime(entry.invalid_at);
  return (
    <div className="mv-detail">
      <DetailHeader
        crumbs={crumbs}
        actions={
          <>
            <button type="button" className="mv-btn mv-btn-primary" onClick={onEdit} title="Edit this entry">
              Edit
            </button>
            <button type="button" className="mv-btn mv-btn-danger" onClick={onDelete} title="Delete this entry">
              Delete
            </button>
          </>
        }
      />
      <div className="mv-detail-body">
        <MetaGrid
          rows={[
            ["key", <code>{entry.key}</code>],
            ["created", entry.created_at ? <Time t={entry.created_at} /> : null],
            ["updated", entry.updated_at ? <Time t={entry.updated_at} /> : null],
            ["expires", expires && <Time t={expires} />],
            ["observed", observed && <Time t={observed} />],
            ["valid from", validAt && <Time t={validAt} />],
            ["valid until", invalidAt && <Time t={invalidAt} />],
            [
              "embedding",
              embedding && (
                <code>
                  {embedding.provider}/{embedding.model} · {embedding.dimension}d
                </code>
              ),
            ],
          ]}
        />
        <div className="mv-section-label">value</div>
        <pre className="mv-json">{prettyJSON(entry.value)}</pre>
      </div>
    </div>
  );
}

export function FolderDetail({
  base,
  prefix,
  count,
  onSelectFolder,
}: {
  base: CrumbBase;
  prefix: string;
  count: { n: number; exact: boolean } | null;
  onSelectFolder: (prefix: string) => void;
}) {
  // keyPath of the prefix yields its own folders (the last one being this).
  const folders = keyPath(prefix).folders;
  const crumbs: Crumb[] = [
    ...baseCrumbs(base),
    ...folders.map((f) => ({ label: f.name || "(empty)", title: f.prefix, onClick: () => onSelectFolder(f.prefix) })),
  ];
  return (
    <div className="mv-detail">
      <DetailHeader crumbs={crumbs} />
      <div className="mv-detail-body">
        <MetaGrid
          rows={[
            ["prefix", <code>{prefix}</code>],
            ["keys", count ? countLabel(count.n, count.exact) : null],
          ]}
        />
        {count && !count.exact && (
          <p className="mv-note">
            The listing stopped at its limit, so this is a floor. Type a longer prefix in the filter to
            see the rest.
          </p>
        )}
      </div>
    </div>
  );
}

export interface SubjectMaintenance {
  embedStats: MemoryEmbedModelStats[] | null;
  reembed: MemoryReembedResponse | null;
  reembedBusy: boolean;
  maint: MaintState | null;
  maintBusy: boolean;
  onReembedPlan: () => void;
  onReembedCommit: () => void;
  onReembedDismiss: () => void;
  onMaint: (kind: "backfill" | "purge", dryRun: boolean) => void;
  onMaintDismiss: () => void;
}

export function SubjectDetail({
  base,
  summary,
  tenantWide,
  m,
  onNewEntry,
}: {
  base: CrumbBase;
  summary?: MemoryScopeIDSummary;
  tenantWide: boolean;
  m: SubjectMaintenance;
  onNewEntry: () => void;
}) {
  const crumbs: Crumb[] = [{ label: base.scope, title: `${base.scope} scope` }, { label: base.subjectLabel }];
  const embedded = m.embedStats !== null && m.embedStats.length > 0;
  return (
    <div className="mv-detail">
      <DetailHeader
        crumbs={crumbs}
        actions={
          <button type="button" className="mv-btn" onClick={onNewEntry} title="Set a new memory entry here">
            + New entry
          </button>
        }
      />
      <div className="mv-detail-body">
        <MetaGrid
          rows={[
            ["keyspace", tenantWide ? "one keyspace, shared across the tenant" : null],
            ["keys", summary ? countLabel(summary.key_count, true) : null],
            ["size", summary ? formatBytes(summary.bytes) : null],
            ["updated", summary && setTime(summary.updated_at) ? <Time t={summary.updated_at} /> : null],
          ]}
        />
        <div className="mv-section-label">embeddings in the {base.scope} scope</div>
        {m.embedStats === null && <p className="mv-note">not configured — vector search is not available.</p>}
        {m.embedStats !== null && m.embedStats.length === 0 && <p className="mv-note">no embedded rows.</p>}
        {embedded && (
          <>
            <div className="embed-badge-row">
              {m.embedStats!.map((s) => (
                <span
                  key={s.provider + "/" + s.model + "/" + s.dimension}
                  className="embed-badge"
                  title={`${s.row_count} row(s) under this model, dim=${s.dimension}`}
                >
                  {s.provider}/{s.model}
                  <span className="embed-badge-count">×{s.row_count}</span>
                </span>
              ))}
            </div>
            <div className="mv-section-label">maintenance for this {tenantWide ? "keyspace" : "subject"}</div>
            <div className="mv-actions-row">
              <button
                type="button"
                className="mv-btn"
                disabled={m.reembedBusy}
                onClick={m.onReembedPlan}
                title="See which rows would be re-embedded under the current embedder"
              >
                {m.reembedBusy ? "…" : "reembed plan"}
              </button>
              <button
                type="button"
                className="mv-btn"
                disabled={m.maintBusy}
                onClick={() => m.onMaint("backfill", true)}
                title="See which rows carry NO embedding — what enabling an embedder after the rows were written leaves behind"
              >
                {m.maintBusy ? "…" : "backfill plan"}
              </button>
              <button
                type="button"
                className="mv-btn"
                disabled={m.maintBusy}
                onClick={() => m.onMaint("purge", true)}
                title="See which rows carry an embedding but have no indexable text to justify one"
              >
                {m.maintBusy ? "…" : "purge plan"}
              </button>
            </div>
          </>
        )}
        {m.reembed && (
          <ReembedBanner
            banner={m.reembed}
            busy={m.reembedBusy}
            onCommit={m.onReembedCommit}
            onDismiss={m.onReembedDismiss}
          />
        )}
        {m.maint && (
          <MaintenanceBanner
            state={m.maint}
            busy={m.maintBusy}
            onCommit={() => m.onMaint(m.maint!.kind, false)}
            onDismiss={m.onMaintDismiss}
          />
        )}
      </div>
    </div>
  );
}

// ReembedBanner renders the dry-run plan or the real-run outcome. Dry-run shape
// carries sample_keys + a "commit" button; real-run carries reembedded + failed
// counts and a dismiss button.
function ReembedBanner(props: {
  banner: MemoryReembedResponse;
  busy: boolean;
  onCommit: () => void;
  onDismiss: () => void;
}) {
  const { banner, busy, onCommit, onDismiss } = props;
  if (banner.dry_run) {
    return (
      <div className="reembed-banner reembed-dryrun">
        <div className="reembed-summary">
          <strong>{banner.rows_to_reembed}</strong> row{banner.rows_to_reembed === 1 ? "" : "s"} would be re-embedded under{" "}
          <code>{banner.current_embedder.provider}/{banner.current_embedder.model}</code>.
        </div>
        {banner.sample_keys.length > 0 && (
          <div className="reembed-samples">
            sample: {banner.sample_keys.slice(0, 8).map((k) => (
              <code key={k}>{k}</code>
            ))}
            {banner.sample_keys_capped && <span className="meta">…</span>}
          </div>
        )}
        <div className="reembed-actions">
          {banner.rows_to_reembed > 0 && (
            <button onClick={onCommit} disabled={busy} className="reembed-commit-btn">
              {busy ? "re-embedding…" : `commit (${banner.rows_to_reembed} row${banner.rows_to_reembed === 1 ? "" : "s"})`}
            </button>
          )}
          <button onClick={onDismiss} disabled={busy} className="reembed-dismiss-btn">
            dismiss
          </button>
        </div>
      </div>
    );
  }
  return (
    <div className="reembed-banner reembed-realrun">
      <div className="reembed-summary">
        re-embedded <strong>{banner.rows_reembedded}</strong>
        {banner.rows_failed > 0 && (
          <>
            {" "}· <span className="meta-failed">{banner.rows_failed} failed</span>
          </>
        )}
        {" "}under{" "}
        <code>{banner.current_embedder.provider}/{banner.current_embedder.model}</code>.
      </div>
      {banner.failed_keys && banner.failed_keys.length > 0 && (
        <div className="reembed-samples">
          failed: {banner.failed_keys.slice(0, 8).map((k) => (
            <code key={k}>{k}</code>
          ))}
        </div>
      )}
      <div className="reembed-actions">
        <button onClick={onDismiss} className="reembed-dismiss-btn">
          dismiss
        </button>
      </div>
    </div>
  );
}

// MaintenanceBanner — the plan (or outcome) of a backfill / stale-purge, with the two
// numbers each response carries that a bare count would misrepresent.
//
// BACKFILL: `skipped_empty` rows have NO text to embed — a document root, a section
// heading — so they remain candidates permanently. Without saying so, an operator watches
// `candidates` stop falling with `embedded` at 0 and no stated reason. `more` means the
// limit was reached with work outstanding, which is the honest replacement for "run it
// until candidates hits 0" — a target unembeddable rows make unreachable.
//
// PURGE: `truncated` means the scan stopped at the limit, so a zero `stale` does NOT mean
// the scope is clean. This op deletes, and "we looked at some of it and found nothing" is
// a different statement from "there is nothing".
function MaintenanceBanner({
  state,
  busy,
  onCommit,
  onDismiss,
}: {
  state: MaintState;
  busy: boolean;
  onCommit: () => void;
  onDismiss: () => void;
}) {
  const dry = state.resp.dry_run;
  return (
    <div className={"reembed-banner " + (dry ? "reembed-dryrun" : "")}>
      <div className="reembed-summary">
        {state.kind === "backfill" ? (
          <>
            <strong>{state.resp.candidates}</strong> row
            {state.resp.candidates === 1 ? "" : "s"} carry no embedding
            {dry ? " and would be embedded" : ` · embedded ${state.resp.embedded ?? 0}`}
            {(state.resp.failed ?? 0) > 0 && <> · failed {state.resp.failed}</>}
            {(state.resp.skipped_empty ?? 0) > 0 && (
              <>
                {" "}
                · <strong>{state.resp.skipped_empty}</strong> have no text to embed and stay
                candidates permanently
              </>
            )}
            {state.resp.more && <> · the limit was reached, so another run has work</>}
          </>
        ) : (
          <>
            <strong>{state.resp.stale}</strong> of {state.resp.scanned} scanned row
            {state.resp.scanned === 1 ? "" : "s"} carry an embedding with no text to justify it
            {!dry && <> · purged {state.resp.purged}</>}
            {(state.resp.failed ?? 0) > 0 && <> · failed {state.resp.failed}</>}
            {state.resp.truncated && (
              <>
                {" "}
                · <strong>the scan stopped at the limit</strong>, so this is not the whole
                scope
              </>
            )}
          </>
        )}
      </div>
      {state.resp.sample_keys && state.resp.sample_keys.length > 0 && (
        <ul className="reembed-samples">
          {state.resp.sample_keys.slice(0, 8).map((k) => (
            <li key={k}>
              <code>{k}</code>
            </li>
          ))}
        </ul>
      )}
      {state.resp.notes?.map((n) => (
        <div key={n} className="meta">
          {n}
        </div>
      ))}
      <div className="reembed-actions">
        {dry && (
          <button className="reembed-commit-btn" disabled={busy} onClick={onCommit}>
            {state.kind === "backfill" ? "embed them" : "purge them"}
          </button>
        )}
        <button className="reembed-dismiss-btn" disabled={busy} onClick={onDismiss}>
          dismiss
        </button>
      </div>
    </div>
  );
}

function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(2)} MB`;
}

function prettyJSON(v: unknown): string {
  try {
    return JSON.stringify(v, null, 2);
  } catch {
    return String(v);
  }
}
