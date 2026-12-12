import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import { useMvT } from "../i18n/text";
import type {
  MemoryEmbedModelStats,
  MemoryReembedResponse,
  MemoryScopeIDSummary,
  MemoryScopeKind,
} from "../types";
import { useMemoryData } from "../lib/dataLayer";
import { countLabel, keyPath, parentPrefix, requestPrefix } from "../lib/keyTree";
import { readPages, type FetchPage } from "../lib/pagedListing";
import Splitter from "./Splitter";
import MemoryEntryEditModal from "./MemoryEntryEditModal";
import EntriesTree, {
  folderCount,
  folderNode,
  listingId,
  planListings,
  resolveLevel,
  subjectNode,
  type Listing,
  type Selection,
  type Subject,
} from "./EntriesTree";
import { EntryDetail, FolderDetail, SubjectDetail, type CrumbBase, type MaintState } from "./EntryDetails";
import { CollapseButton, MvIcon, PaneRail, usePersistedFlag } from "./Pane";

// MemoryConsole — operator browse + edit view over the Memory tool's stored rows,
// laid out like the Documents page: a tree pane (scope switch, filter, the
// scope's subjects with their keys grouped by prefix) and a detail pane (the
// selected key's value, or a subject's size, embeddings and maintenance). It
// reads the injected MemoryDataLayer via context, so the same console renders
// standalone (bearer) or embedded in the Web UI (cookie fetch).
//
// The server lists keys by prefix with a 1000-row cap and no counts, so the
// tree loads a folder's keys only when it is opened (EntriesTree.planListings)
// and never shows a count it cannot vouch for.
//
// Polling, not SSE — Memory rows are slow-changing. A 5 s refresh of the
// subjects and of the listings on screen feels live without hammering the store.
const REFRESH_MS = 5_000;
const LIST_LIMIT = 1000;

// The tenant scope addresses ONE keyspace per tenant — its store scope_id is
// EMPTY (the tenant_id column partitions it), so there is no scope_id to pick.
// The tree shows that keyspace as its one subject under this placeholder; the
// backend drops it (adminMemoryStoreScopeID → ""). Any non-empty value works,
// Go's router just needs a non-empty {scope_id}.
const TENANT_SCOPE_ID = "-";

// EntriesTarget is a key another tab asks the console to show ("open in
// Entries"). `gone` says the key is known to be deleted, so the console opens
// its folder and says so instead of reading it.
export interface EntriesTarget {
  scope: string;
  scopeId: string;
  key: string;
  gone?: boolean;
}

export default function MemoryConsole({ target }: { target?: EntriesTarget } = {}) {
  const data = useMemoryData();
  const t = useMvT();
  const fmt = useFormat();
  const [scopes, setScopes] = useState<MemoryScopeKind[]>([]);
  const [scope, setScope] = useState<string>(target?.scope ?? "");
  // Applied once the scope it names has been set up (the scope effect below
  // resets the tree, which would otherwise undo it).
  const pending = useRef<EntriesTarget | null>(target ?? null);
  // Kept as what happened, not as text, so it reads in the current language.
  const [notice, setNotice] = useState<{ key: string; error?: string } | null>(null);
  const [scopeIDs, setScopeIDs] = useState<MemoryScopeIDSummary[]>([]);
  const [filterInput, setFilterInput] = useState("");
  const [filter, setFilter] = useState("");
  const [listings, setListings] = useState<Map<string, Listing>>(() => new Map());
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());
  const [selection, setSelection] = useState<Selection | null>(null);
  const [err, setErr] = useState<string | null>(null);
  // RFC HW: a key's previous value. canUndo when the data layer can read and
  // restore it; deletedUndo offers it right after a delete, since the deleted
  // key is no longer in the tree to select.
  const canUndo = !!(data.getPreviousEntry && data.restoreEntry);
  const [deletedUndo, setDeletedUndo] = useState<{ subject: string; key: string } | null>(null);
  const [info, setInfo] = useState<string | null>(null);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.memory.collapsed.entries");

  // null = embed_stats rejected (vectors not configured).
  const [embedStats, setEmbedStats] = useState<MemoryEmbedModelStats[] | null>(null);
  const [reembed, setReembed] = useState<MemoryReembedResponse | null>(null);
  const [reembedBusy, setReembedBusy] = useState(false);
  // One `maint` slot rather than a banner each: backfill and purge are
  // alternatives, and two open at once would invite committing the wrong one.
  const [maint, setMaint] = useState<MaintState | null>(null);
  const [maintBusy, setMaintBusy] = useState(false);

  const [modal, setModal] = useState<{ kind: "create"; subject: string } | { kind: "edit"; sel: Extract<Selection, { kind: "entry" }> } | null>(null);
  const [reloadTick, setReloadTick] = useState(0);
  const triggerReload = () => setReloadTick((n) => n + 1);

  // A listing answers for the scope and filter it was asked under; one that
  // lands after either changed is dropped rather than drawn into the new tree.
  const gen = useRef(0);
  const inflight = useRef(new Set<string>());

  const subjects: Subject[] = useMemo(
    () =>
      scope === "tenant"
        ? [{ id: TENANT_SCOPE_ID, label: t("common.tenantWide") }]
        : scopeIDs.map((s) => ({ id: s.scope_id, label: s.scope_id, summary: s })),
    [scope, scopeIDs, t],
  );
  const subjectLabel = (id: string) => (id === TENANT_SCOPE_ID && scope === "tenant" ? t("common.tenantWide") : id);
  // The target as a person reads it, for confirmations.
  const targetLabel = (id: string) => (scope === "tenant" ? t("common.tenantWide") : `${scope}/${id}`);

  // Bootstrap: the (constant) scope list, once.
  useEffect(() => {
    let cancelled = false;
    data
      .listScopes()
      .then((resp) => {
        if (cancelled) return;
        setScopes(resp.scopes ?? []);
        if (resp.scopes && resp.scopes.length > 0) setScope((s) => s || resp.scopes[0].name);
      })
      .catch((e) => !cancelled && setErr(e instanceof Error ? e.message : String(e)));
    return () => {
      cancelled = true;
    };
  }, [data]);

  // The filter goes to the server as a prefix, so a keystroke is not a request.
  useEffect(() => {
    const t = setTimeout(() => setFilter(filterInput), 300);
    return () => clearTimeout(t);
  }, [filterInput]);

  // A new scope starts a new tree. The tenant keyspace is the scope's only
  // subject, so it opens straight away.
  useEffect(() => {
    gen.current++;
    inflight.current.clear();
    setListings(new Map());
    setScopeIDs([]);
    setFilterInput("");
    setFilter("");
    setReembed(null);
    setMaint(null);
    if (scope === "tenant") {
      setExpanded(new Set([subjectNode(TENANT_SCOPE_ID)]));
      setSelection({ kind: "subject", subject: TENANT_SCOPE_ID });
    } else {
      setExpanded(new Set());
      setSelection(null);
    }
    const t = pending.current;
    if (t && t.scope === scope) {
      pending.current = null;
      void openTarget(t);
    }
    // openTarget only reads `data`, which a scope change does not touch.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scope]);

  // openTarget selects a key named by another tab, opening the folders down to
  // it. The tree may not list it (a later page of a large group), so the entry
  // is read directly for the detail pane.
  const openTarget = async (t: EntriesTarget) => {
    const subject = t.scope === "tenant" ? TENANT_SCOPE_ID : t.scopeId;
    const path = keyPath(t.key);
    setExpanded(new Set([subjectNode(subject), ...path.folders.map((f) => folderNode(subject, f.prefix))]));
    const folder = path.folders[path.folders.length - 1];
    const fallback: Selection = folder
      ? { kind: "folder", subject, prefix: folder.prefix }
      : { kind: "subject", subject };
    if (t.gone) {
      setSelection(fallback);
      setNotice({ key: t.key });
      return;
    }
    setSelection(fallback);
    try {
      const r = await data.getEntry(t.scope, subject, t.key);
      setSelection({ kind: "entry", subject, key: t.key, entry: r.entry });
    } catch (e) {
      setNotice({ key: t.key, error: e instanceof Error ? e.message : String(e) });
    }
  };

  // A new filter re-lists everything open; what is open stays open.
  useEffect(() => {
    gen.current++;
    inflight.current.clear();
    setListings(new Map());
  }, [filter]);

  // Poll the subjects (scope_ids) under the scope. The tenant scope has none.
  useEffect(() => {
    if (!scope || scope === "tenant") return;
    let cancelled = false;
    const fetchOnce = async () => {
      try {
        const resp = await data.listScopeIDs(scope);
        if (cancelled) return;
        setScopeIDs(resp.scope_ids ?? []);
        setErr(null);
      } catch (e) {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      }
    };
    void fetchOnce();
    const t = setInterval(fetchOnce, REFRESH_MS);
    return () => {
      cancelled = true;
      clearInterval(t);
    };
  }, [scope, data, reloadTick]);

  // Poll embed_stats so the subject view knows which models wrote what. It
  // REJECTS when vectors aren't configured (the runtime 503s) → null.
  useEffect(() => {
    if (!scope) {
      setEmbedStats(null);
      return;
    }
    let cancelled = false;
    const fetchOnce = async () => {
      try {
        const resp = await data.embedStats(scope);
        if (!cancelled) setEmbedStats(resp.models ?? []);
      } catch {
        if (!cancelled) setEmbedStats(null);
      }
    };
    void fetchOnce();
    const t = setInterval(fetchOnce, REFRESH_MS);
    return () => {
      cancelled = true;
      clearInterval(t);
    };
  }, [scope, data]);

  const listingsRef = useRef(listings);
  listingsRef.current = listings;

  // fetchListing reads a folder's keys: "open" reads them afresh (the first
  // page and the automatic skips past large groups), "more" reads on from
  // where the listing stopped, and "refresh" reads afresh and then replays the
  // "load more"s the reader asked for, so the keys they paged to stay.
  const fetchListing = useCallback(
    async (id: string, mode: "open" | "more" | "refresh" = "open") => {
      if (!scope || inflight.current.has(id)) return;
      const prev = listingsRef.current.get(id);
      if (mode === "more" && (!prev || !prev.more || prev.stalled)) return;
      inflight.current.add(id);
      const at = gen.current;
      const sep = id.indexOf("\u0000");
      const subject = id.slice(0, sep);
      const folderPrefix = id.slice(sep + 1);
      const req = requestPrefix(folderPrefix, filter) ?? folderPrefix;
      const page: FetchPage = (after) =>
        data.listEntries(
          scope,
          subject,
          after === undefined
            ? { prefix: req || undefined, limit: LIST_LIMIT }
            : { prefix: req || undefined, limit: LIST_LIMIT, after },
        );
      if (mode === "more") setListings((m) => new Map(m).set(id, { ...prev!, loading: true }));
      let next: Listing;
      try {
        if (mode === "more") {
          next = { ...(await readPages(page, folderPrefix, prev!)), loads: prev!.loads + 1 };
        } else {
          const loads = mode === "refresh" ? (prev?.loads ?? 0) : 0;
          let l = await readPages(page, folderPrefix, null);
          for (let i = 0; i < loads && l.more && !l.stalled; i++) l = await readPages(page, folderPrefix, l);
          next = { ...l, loads };
        }
      } catch (e) {
        const error = e instanceof Error ? e.message : String(e);
        next = prev
          ? { ...prev, loading: false, error }
          : { entries: [], meta: {}, partial: [], more: false, stalled: false, pages: 0, loads: 0, error };
      }
      if (at !== gen.current) return;
      inflight.current.delete(id);
      setListings((m) => new Map(m).set(id, next));
    },
    [data, scope, filter],
  );

  const plan = useMemo(
    () => planListings(listings, subjects, expanded, filter),
    [listings, subjects, expanded, filter],
  );
  const missingKey = plan.missing.join("\u0001");
  useEffect(() => {
    for (const id of plan.missing) void fetchListing(id);
    // missingKey stands for plan.missing: refetch only when the set changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [missingKey, fetchListing]);

  // Refresh what is on screen: on a timer only the listings that are one page
  // (a paged one would re-read every page every few seconds), and all of them
  // on a reload or after a write.
  const usedRef = useRef<string[]>([]);
  usedRef.current = plan.used;
  useEffect(() => {
    const t = setInterval(() => {
      for (const id of usedRef.current) {
        if ((listingsRef.current.get(id)?.pages ?? 0) <= 1) void fetchListing(id, "refresh");
      }
    }, REFRESH_MS);
    return () => clearInterval(t);
  }, [fetchListing]);
  useEffect(() => {
    if (reloadTick > 0) usedRef.current.forEach((id) => void fetchListing(id, "refresh"));
  }, [reloadTick, fetchListing]);

  // A subject's maintenance plans are about that subject; moving away drops them.
  const selectedSubject = selection?.subject ?? "";
  useEffect(() => {
    setReembed(null);
    setMaint(null);
  }, [selectedSubject]);

  const toggle = (node: string) =>
    setExpanded((s) => {
      const n = new Set(s);
      if (!n.delete(node)) n.add(node);
      return n;
    });

  // Selecting from the breadcrumb opens the way down to it.
  const selectFolder = (subject: string, prefix: string) => {
    setExpanded((s) => {
      const n = new Set(s).add(subjectNode(subject));
      for (const f of keyPath(prefix).folders) n.add(folderNode(subject, f.prefix));
      return n;
    });
    setSelection({ kind: "folder", subject, prefix });
  };

  // The selected entry as it is NOW: refreshed listings carry new values.
  const liveEntry = useMemo(() => {
    if (selection?.kind !== "entry") return null;
    const head = `${selection.subject}\u0000`;
    for (const [id, l] of listings) {
      if (!id.startsWith(head)) continue;
      const e = l.entries.find((x) => x.key === selection.key);
      if (e) return { entry: e, embedding: l.meta[e.key] };
    }
    return { entry: selection.entry, embedding: undefined };
  }, [selection, listings]);

  const handleDelete = async (sel: Extract<Selection, { kind: "entry" }>) => {
    if (!window.confirm(t("console.confirmDelete", { target: targetLabel(sel.subject), key: sel.key }))) return;
    try {
      await data.deleteEntry(scope, sel.subject, sel.key);
      setSelection({ kind: "subject", subject: sel.subject });
      if (canUndo) setDeletedUndo({ subject: sel.subject, key: sel.key });
      triggerReload();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  };

  const restorePrevious = async (subject: string, key: string) => {
    try {
      await data.restoreEntry!(scope, subject, key);
      setDeletedUndo(null);
      setInfo(t("console.restored", { key }));
      triggerReload();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  };

  // Undo on a selected key: show what it brings back, ask, then restore.
  const handleUndo = async (sel: Extract<Selection, { kind: "entry" }>) => {
    setInfo(null);
    try {
      const prev = await data.getPreviousEntry!(scope, sel.subject, sel.key);
      if (!prev) {
        setInfo(t("console.noPrevious", { key: sel.key }));
        return;
      }
      const shown = JSON.stringify(prev.entry.value, null, 2) ?? "";
      const value = shown.length > 400 ? shown.slice(0, 400) + "…" : shown;
      if (!window.confirm(t("console.confirmRestore", { key: sel.key, value }))) return;
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
      return;
    }
    await restorePrevious(sel.subject, sel.key);
  };

  const runMaint = async (subject: string, kind: "backfill" | "purge", dryRun: boolean) => {
    if (kind === "purge" && !dryRun) {
      if (!window.confirm(t("console.confirmPurge", { target: targetLabel(subject) }))) {
        return;
      }
    }
    setMaintBusy(true);
    setMaint(null);
    try {
      setMaint(
        kind === "backfill"
          ? { kind, resp: await data.backfillEmbeddings(scope, subject, { dryRun }) }
          : { kind, resp: await data.purgeStaleEmbeddings(scope, subject, { dryRun }) },
      );
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setMaintBusy(false);
    }
  };

  const runReembed = async (subject: string, dryRun: boolean) => {
    if (
      !dryRun &&
      !window.confirm(t("console.confirmReembed", { target: targetLabel(subject) }))
    ) {
      return;
    }
    setReembedBusy(true);
    if (dryRun) setReembed(null);
    try {
      setReembed(await data.reembed(scope, subject, { dryRun }));
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setReembedBusy(false);
    }
  };

  const base = (subject: string): CrumbBase => ({
    scope,
    subjectLabel: subjectLabel(subject),
    onSelectSubject: () => setSelection({ kind: "subject", subject }),
  });

  // The folder view's count: the same one the folder's tree row shows.
  const folderDetailCount = (subject: string, prefix: string) => {
    const r = resolveLevel(listings, subject, parentPrefix(prefix), filter);
    const f = r.kind === "ready" ? r.level.folders.find((x) => x.prefix === prefix) : undefined;
    const own = listings.get(listingId(subject, prefix));
    if (!f && (!own || own.error)) return null;
    return folderCount(listings, subject, f ?? { prefix, count: 0 }, r.kind === "ready" ? r.partial : []);
  };

  const tree = (
    <div className="mv-pane">
      <div className="mv-toolbar">
        <div className="mv-segmented" role="group" aria-label={t("console.scopeGroup")}>
          {scopes.map((sc) => (
            <button
              key={sc.name}
              type="button"
              aria-pressed={sc.name === scope}
              className={sc.name === scope ? "active" : undefined}
              onClick={() => setScope(sc.name)}
              title={sc.description || t("console.browseScope", { scope: sc.name })}
            >
              {sc.name}
            </button>
          ))}
        </div>
        <div className="mv-toolbar-actions">
          <button
            type="button"
            className="mv-icon-btn"
            disabled={!selectedSubject}
            onClick={() => setModal({ kind: "create", subject: selectedSubject })}
            title={
              selectedSubject
                ? t("console.newEntryIn", { target: targetLabel(selectedSubject) })
                : t("console.pickSubjectFirst")
            }
            aria-label={t("console.newEntry")}
          >
            +
          </button>
          <button
            type="button"
            className="mv-icon-btn"
            onClick={triggerReload}
            title={t("common.reload")}
            aria-label={t("common.reload")}
          >
            <MvIcon kind="reload" />
          </button>
          <CollapseButton label={t("console.collapse")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="mv-find" role="search">
        <input
          type="search"
          className="mv-find-input"
          placeholder={t("console.filterPlaceholder")}
          aria-label={t("console.filterLabel")}
          value={filterInput}
          onChange={(e) => setFilterInput(e.target.value)}
        />
      </div>
      <div className="mv-tree-box">
        <EntriesTree
          subjects={subjects}
          listings={listings}
          expanded={expanded}
          filter={filter}
          selection={selection}
          onToggle={toggle}
          onSelect={setSelection}
          onLoadMore={(id) => void fetchListing(id, "more")}
          emptyText={scope ? t("console.noRows", { scope }) : t("console.loadingScopes")}
        />
      </div>
    </div>
  );

  const detail = (
    <div className="mv-pane">
      {!selection && <div className="mv-empty">{t("console.pick")}</div>}
      {selection?.kind === "subject" && (
        <SubjectDetail
          base={base(selection.subject)}
          summary={subjects.find((s) => s.id === selection.subject)?.summary}
          tenantWide={scope === "tenant"}
          onNewEntry={() => setModal({ kind: "create", subject: selection.subject })}
          m={{
            embedStats,
            reembed,
            reembedBusy,
            maint,
            maintBusy,
            onReembedPlan: () => void runReembed(selection.subject, true),
            onReembedCommit: () => void runReembed(selection.subject, false),
            onReembedDismiss: () => setReembed(null),
            onMaint: (kind, dryRun) => void runMaint(selection.subject, kind, dryRun),
            onMaintDismiss: () => setMaint(null),
          }}
        />
      )}
      {selection?.kind === "folder" && (
        <FolderDetail
          base={base(selection.subject)}
          prefix={selection.prefix}
          count={folderDetailCount(selection.subject, selection.prefix)}
          onSelectFolder={(p) => selectFolder(selection.subject, p)}
        />
      )}
      {selection?.kind === "entry" && liveEntry && (
        <EntryDetail
          base={base(selection.subject)}
          entry={liveEntry.entry}
          embedding={liveEntry.embedding}
          onSelectFolder={(p) => selectFolder(selection.subject, p)}
          onEdit={() => setModal({ kind: "edit", sel: { ...selection, entry: liveEntry.entry } })}
          onDelete={() => void handleDelete(selection)}
          onUndo={canUndo ? () => void handleUndo(selection) : undefined}
        />
      )}
    </div>
  );

  return (
    <div className="mv-console">
      {err && <div className="err memory-err">{err}</div>}
      {info && (
        <div className="mv-notice" role="status">
          <span>{info}</span>
        </div>
      )}
      {deletedUndo && (
        <div className="mv-notice" role="status">
          <span>{t("console.deletedUndo", { key: deletedUndo.key })}</span>
          <button type="button" className="mv-btn" onClick={() => void restorePrevious(deletedUndo.subject, deletedUndo.key)}>
            {t("console.undo")}
          </button>
        </div>
      )}
      {notice && (
        <div className="mv-notice" role="status">
          <span>
            {notice.error === undefined
              ? t("console.gone", { key: notice.key })
              : t("console.unreadable", { key: notice.key, error: notice.error })}
          </span>
          <button
            type="button"
            className="mv-icon-btn mv-collapse"
            aria-label={t("common.dismiss")}
            onClick={() => setNotice(null)}>
            <MvIcon kind="close" />
          </button>
        </div>
      )}
      <Splitter
        className="mv-split"
        defaultLeftWidth={340}
        minLeftWidth={240}
        minRightWidth={360}
        storageKey="loomcycle.split.memory.entries"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={
          <PaneRail
            label={t("console.show")}
            count={scope === "tenant" ? undefined : fmt.number(subjects.length)}
            countLabel={countLabel(subjects.length, true, "subjects", t)}
            onExpand={() => setTreeHidden(false)}
          />
        }
      >
        {tree}
        {detail}
      </Splitter>
      {modal && (
        <MemoryEntryEditModal
          mode={modal.kind}
          scope={scope}
          scopeID={modal.kind === "create" ? modal.subject : modal.sel.subject}
          existing={modal.kind === "edit" ? modal.sel.entry : undefined}
          onClose={() => setModal(null)}
          onSaved={() => {
            setModal(null);
            triggerReload();
          }}
        />
      )}
    </div>
  );
}
