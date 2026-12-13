import { Fragment, type ReactNode } from "react";
import { useFormat } from "@loomcycle/i18n";
import type {
  MemoryEmbedModelStats,
  MemoryEmbeddingMeta,
  MemoryEntry,
  MemoryReembedResponse,
  MemoryScopeIDSummary,
} from "../types";
import type { MemoryDataLayer } from "../lib/dataLayer";
import { countLabel, keyPath } from "../lib/keyTree";
import { setTime } from "../lib/entryTime";
import { useMvT, type MvT } from "../i18n/text";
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

function baseCrumbs(b: CrumbBase, t: MvT): Crumb[] {
  return [
    { label: b.scope, title: t("common.scopeTitle", { scope: b.scope }) },
    { label: b.subjectLabel, onClick: b.onSelectSubject },
  ];
}

// Time renders a wire timestamp in the page's locale, keeping the raw value
// when it does not parse (shown rather than hidden: it is still data).
function Time({ t }: { t: string }) {
  const fmt = useFormat();
  return (
    <time dateTime={t} title={t}>
      {fmt.dateTime(t)}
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
  onUndo,
}: {
  base: CrumbBase;
  entry: MemoryEntry;
  embedding?: MemoryEmbeddingMeta;
  onSelectFolder: (prefix: string) => void;
  onEdit: () => void;
  onDelete: () => void;
  /** Restore the key's previous value (RFC HW); omitted, no Undo is offered. */
  onUndo?: () => void;
}) {
  const t = useMvT();
  const path = keyPath(entry.key);
  const crumbs: Crumb[] = [
    ...baseCrumbs(base, t),
    ...path.folders.map((f) => ({
      label: f.name || t("common.emptySegment"),
      title: f.prefix,
      onClick: () => onSelectFolder(f.prefix),
    })),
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
            <button type="button" className="mv-btn mv-btn-primary" onClick={onEdit} title={t("entry.editTitle")}>
              {t("entry.edit")}
            </button>
            {onUndo && (
              <button type="button" className="mv-btn" onClick={onUndo} title={t("entry.undoTitle")}>
                {t("entry.undo")}
              </button>
            )}
            <button type="button" className="mv-btn mv-btn-danger" onClick={onDelete} title={t("entry.deleteTitle")}>
              {t("entry.delete")}
            </button>
          </>
        }
      />
      <div className="mv-detail-body">
        <MetaGrid
          rows={[
            [t("common.key"), <code>{entry.key}</code>],
            [t("entry.created"), entry.created_at ? <Time t={entry.created_at} /> : null],
            [t("entry.updated"), entry.updated_at ? <Time t={entry.updated_at} /> : null],
            [t("entry.expires"), expires && <Time t={expires} />],
            [t("entry.observed"), observed && <Time t={observed} />],
            [t("entry.validFrom"), validAt && <Time t={validAt} />],
            [t("entry.validUntil"), invalidAt && <Time t={invalidAt} />],
            [
              t("entry.embedding"),
              embedding && (
                <code>
                  {embedding.provider}/{embedding.model} · {embedding.dimension}d
                </code>
              ),
            ],
          ]}
        />
        <div className="mv-section-label">{t("common.value")}</div>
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
  const t = useMvT();
  // keyPath of the prefix yields its own folders (the last one being this).
  const folders = keyPath(prefix).folders;
  const crumbs: Crumb[] = [
    ...baseCrumbs(base, t),
    ...folders.map((f) => ({
      label: f.name || t("common.emptySegment"),
      title: f.prefix,
      onClick: () => onSelectFolder(f.prefix),
    })),
  ];
  return (
    <div className="mv-detail">
      <DetailHeader crumbs={crumbs} />
      <div className="mv-detail-body">
        <MetaGrid
          rows={[
            [t("folder.prefix"), <code>{prefix}</code>],
            [t("folder.keys"), count ? countLabel(count.n, count.exact, "keys", t) : null],
          ]}
        />
        {count && !count.exact && <p className="mv-note">{t("folder.floorNote")}</p>}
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
  const t = useMvT();
  const fmt = useFormat();
  const crumbs: Crumb[] = [
    { label: base.scope, title: t("common.scopeTitle", { scope: base.scope }) },
    { label: base.subjectLabel },
  ];
  const embedded = m.embedStats !== null && m.embedStats.length > 0;
  return (
    <div className="mv-detail">
      <DetailHeader
        crumbs={crumbs}
        actions={
          <button type="button" className="mv-btn" onClick={onNewEntry} title={t("subject.newEntryTitle")}>
            {t("subject.newEntry")}
          </button>
        }
      />
      <div className="mv-detail-body">
        <MetaGrid
          rows={[
            [t("subject.keyspace"), tenantWide ? t("subject.oneKeyspace") : null],
            [t("folder.keys"), summary ? countLabel(summary.key_count, true, "keys", t) : null],
            [t("subject.size"), summary ? fmt.bytes(summary.bytes) : null],
            [t("entry.updated"), summary && setTime(summary.updated_at) ? <Time t={summary.updated_at} /> : null],
          ]}
        />
        <div className="mv-section-label">{t("subject.embeddingsIn", { scope: base.scope })}</div>
        {m.embedStats === null && <p className="mv-note">{t("subject.notConfigured")}</p>}
        {m.embedStats !== null && m.embedStats.length === 0 && <p className="mv-note">{t("subject.noEmbedded")}</p>}
        {embedded && (
          <>
            <div className="embed-badge-row">
              {m.embedStats!.map((s) => (
                <span
                  key={s.provider + "/" + s.model + "/" + s.dimension}
                  className="embed-badge"
                  title={t("subject.embedBadgeTitle", { count: s.row_count, dim: String(s.dimension) })}
                >
                  {s.provider}/{s.model}
                  <span className="embed-badge-count">×{fmt.number(s.row_count)}</span>
                </span>
              ))}
            </div>
            <div className="mv-section-label">
              {tenantWide ? t("subject.maintKeyspace") : t("subject.maintSubject")}
            </div>
            <div className="mv-actions-row">
              <button
                type="button"
                className="mv-btn"
                disabled={m.reembedBusy}
                onClick={m.onReembedPlan}
                title={t("subject.reembedPlanTitle")}
              >
                {m.reembedBusy ? "…" : t("subject.reembedPlan")}
              </button>
              <button
                type="button"
                className="mv-btn"
                disabled={m.maintBusy}
                onClick={() => m.onMaint("backfill", true)}
                title={t("subject.backfillPlanTitle")}
              >
                {m.maintBusy ? "…" : t("subject.backfillPlan")}
              </button>
              <button
                type="button"
                className="mv-btn"
                disabled={m.maintBusy}
                onClick={() => m.onMaint("purge", true)}
                title={t("subject.purgePlanTitle")}
              >
                {m.maintBusy ? "…" : t("subject.purgePlan")}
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
  const t = useMvT();
  const fmt = useFormat();
  const model = (
    <code>
      {banner.current_embedder.provider}/{banner.current_embedder.model}
    </code>
  );
  if (banner.dry_run) {
    return (
      <div className="reembed-banner reembed-dryrun">
        <div className="reembed-summary">
          {t.rich("reembed.would", {
            count: banner.rows_to_reembed,
            n: <strong>{fmt.number(banner.rows_to_reembed)}</strong>,
            model,
          })}
        </div>
        {banner.sample_keys.length > 0 && (
          <div className="reembed-samples">
            {t.rich("reembed.sample", { keys: codeList(banner.sample_keys) })}
            {banner.sample_keys_capped && <span className="meta">…</span>}
          </div>
        )}
        <div className="reembed-actions">
          {banner.rows_to_reembed > 0 && (
            <button onClick={onCommit} disabled={busy} className="reembed-commit-btn">
              {busy ? t("reembed.reembedding") : t("reembed.commit", { count: banner.rows_to_reembed })}
            </button>
          )}
          <button onClick={onDismiss} disabled={busy} className="reembed-dismiss-btn">
            {t("reembed.dismiss")}
          </button>
        </div>
      </div>
    );
  }
  return (
    <div className="reembed-banner reembed-realrun">
      <div className="reembed-summary">
        {banner.rows_failed > 0
          ? t.rich("reembed.doneFailed", {
              n: <strong>{fmt.number(banner.rows_reembedded)}</strong>,
              failed: (
                <span className="meta-failed">{t("reembed.failedCount", { count: banner.rows_failed })}</span>
              ),
              model,
            })
          : t.rich("reembed.done", { n: <strong>{fmt.number(banner.rows_reembedded)}</strong>, model })}
      </div>
      {banner.failed_keys && banner.failed_keys.length > 0 && (
        <div className="reembed-samples">{t.rich("reembed.failedKeys", { keys: codeList(banner.failed_keys) })}</div>
      )}
      <div className="reembed-actions">
        <button onClick={onDismiss} className="reembed-dismiss-btn">
          {t("reembed.dismiss")}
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
  const t = useMvT();
  const fmt = useFormat();
  const dry = state.resp.dry_run;
  const strong = (n: number) => <strong>{fmt.number(n)}</strong>;
  // Independent clauses, joined with " · ": each is one message of its own.
  const parts: ReactNode[] = [];
  if (state.kind === "backfill") {
    const r = state.resp;
    parts.push(
      t.rich(dry ? "maint.backfillCandidatesDry" : "maint.backfillCandidates", {
        count: r.candidates,
        n: strong(r.candidates),
      }),
    );
    if (!dry) parts.push(t("maint.embedded", { count: r.embedded ?? 0 }));
    if ((r.failed ?? 0) > 0) parts.push(t("maint.failed", { count: r.failed ?? 0 }));
    if ((r.skipped_empty ?? 0) > 0) {
      parts.push(t.rich("maint.skipped", { count: r.skipped_empty ?? 0, n: strong(r.skipped_empty ?? 0) }));
    }
    if (r.more) parts.push(t("maint.more"));
  } else {
    const r = state.resp;
    parts.push(t.rich("maint.purgeStale", { count: r.scanned, n: strong(r.stale) }));
    if (!dry) parts.push(t("maint.purged", { count: r.purged }));
    if ((r.failed ?? 0) > 0) parts.push(t("maint.failed", { count: r.failed ?? 0 }));
    if (r.truncated) {
      parts.push(t.rich("maint.truncated", { stopped: <strong>{t("maint.truncatedStopped")}</strong> }));
    }
  }
  return (
    <div className={"reembed-banner " + (dry ? "reembed-dryrun" : "")}>
      <div className="reembed-summary">
        {parts.map((p, i) => (
          <Fragment key={i}>
            {i > 0 && " · "}
            {p}
          </Fragment>
        ))}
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
            {state.kind === "backfill" ? t("maint.embedThem") : t("maint.purgeThem")}
          </button>
        )}
        <button className="reembed-dismiss-btn" disabled={busy} onClick={onDismiss}>
          {t("reembed.dismiss")}
        </button>
      </div>
    </div>
  );
}

// codeList renders the first few keys of a sample, each as code.
function codeList(keys: readonly string[]): ReactNode {
  return (
    <>
      {keys.slice(0, 8).map((k) => (
        <code key={k}>{k}</code>
      ))}
    </>
  );
}

function prettyJSON(v: unknown): string {
  try {
    return JSON.stringify(v, null, 2);
  } catch {
    return String(v);
  }
}
