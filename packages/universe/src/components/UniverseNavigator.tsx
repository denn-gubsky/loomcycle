import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { LocaleScope, useFormat, type LocaleProps } from "@loomcycle/i18n";
import type { LoomcycleClient } from "@loomcycle/client";
import { createLoomcycleClient, type Connection } from "../lib/createClient";
import { dataLayerFromClient, type UniverseDataLayer } from "../lib/dataLayer";
import { addPage, emptyModel, refreshEdges, spliceDocuments, type ModelEdge, type UniverseModel } from "../lib/model";
import { computeLayout, type Layout } from "../lib/layout";
import { projectionFrame, toFrame } from "../lib/projection";
import { adjacencyOf, neighbourhood } from "../lib/lod";
import { chunkRgb, kindHex, rgbHex } from "../lib/colors";
import { groupColouring, type GroupColouring } from "../lib/groups";
import { lassoDocuments, starsInLasso, type LassoPoint } from "../lib/lasso";
import { UniverseScene, type UniverseMode } from "../render/scene";
import SearchPanel, { type ResultRow } from "./SearchPanel";
import { LinkDialog, LinksPanel } from "./Links";
import ViewsMenu from "./ViewsMenu";
import type { SavedUniverseView, UniverseViewState } from "../lib/views";
import type { BrowseScope, DocScope, UniverseSelection } from "../types";
import { useUniverseT, type UniverseT } from "../i18n/text";

// UniverseNavigator is the star map as a navigator: it loads a scope's
// snapshot page by page, draws it, and reports the document (and chunk) the
// reader picks. It is what @loomcycle/explorer's `renderNavigator` slot hosts,
// and it also stands alone (<UniverseView>). It reads the snapshot and search
// ops; its only writes are links (propose / assert) and rulings on proposed
// ones, and only when the data layer offers them.

export interface UniverseDataSource {
  connection?: Connection;
  client?: LoomcycleClient;
  dataLayer?: UniverseDataLayer;
}

// UniverseLocale is the localization contract of both public roots (RFC HQ):
// the locale to render in, the bundles a host loaded (`@loomcycle/universe/
// locales/uk`), and single-string overrides. Omit all three to inherit them
// from a LoomcycleI18nProvider around the component; with neither, English.
export interface UniverseLocale {
  /** The locale to render in ("uk", "ru-RU"). The root carries it as `lang`. */
  locale?: LocaleProps["locale"];
  /** The catalog bundles to translate from, e.g. `@loomcycle/universe/locales/uk`. */
  catalogs?: LocaleProps["catalogs"];
  /** Single strings by full key: `{ "universe.toolbar.link": "пов’язати" }`. */
  overrides?: LocaleProps["overrides"];
}

export interface UniverseNavigatorProps extends UniverseDataSource, UniverseLocale {
  scope: DocScope;
  browse?: BrowseScope;
  /** Only this subtree (a Path directory), e.g. "/loomcycle". Default: the scope. */
  underPath?: string;
  /** The host's current document / chunk; the map follows it (two-way sync). */
  selection?: UniverseSelection;
  /** Called when the reader picks a star: a document, optionally at a chunk. */
  onSelect?: (sel: UniverseSelection & { documentId: string }) => void;
  /** Bump to reload (after a create, rename or delete in the host). */
  reloadToken?: number;
  /** When provided, a maximize toggle is shown and drives this. */
  maximized?: boolean;
  onToggleMaximize?: () => void;
  /** The signed-in subject, for memory search at user scope when `browse`
   *  names no other subject. */
  subject?: string;
  /** Open on this saved universe view (its document id): mode, filters,
   *  camera and selection. Applied once per id, after the sky has loaded. */
  initialView?: string;
  /** Map the documents by this lens of the tenant ontology (RFC HU P6): the
   *  meaning view places each document where the lens puts it. Tenant scope
   *  only; changing it reloads the map. */
  lens?: string;
  /** Colour the stars by group instead of the colour scheme: document id →
   *  group key. A document in no group is dimmed. Changing it only recolours. */
  colourBy?: Record<string, string>;
  /** A colour (#rrggbb) per group key; a group without one gets a stable
   *  colour by its key. Used only with `colourBy`. */
  groupColours?: Record<string, string>;
  /** Offer a lasso: the reader draws around stars and this receives their
   *  documents' ids, each once. Without it the map shows no lasso. */
  onLasso?: (documentIds: string[]) => void;
}

const PAGE_DOCUMENTS = 500;
// Live updates: changes arriving within this window are re-read together.
const LIVE_BATCH_MS = 400;
// Without the feed, coming back to the tab after this long reloads the sky.
const STALE_AFTER_MS = 60_000;
// After a clean end of the feed (a server restart, a network drop), resync.
const FEED_RESYNC_MS = 5_000;
const SNAPSHOT_INCLUDE = ["documents", "chunks", "edges", "dirents", "facts", "projection"] as const;
const PUBLISH_EVERY_MS = 1500;
const ANIMATE_KEY = "loomcycle.universe.animate";

function readAnimate(): boolean {
  try {
    return localStorage.getItem(ANIMATE_KEY) !== "0";
  } catch {
    return true;
  }
}

export function useUniverseDataLayer(src: UniverseDataSource): UniverseDataLayer | null {
  const { dataLayer, client, connection } = src;
  return useMemo<UniverseDataLayer | null>(() => {
    if (dataLayer) return dataLayer;
    if (client) return dataLayerFromClient(client);
    if (connection) return dataLayerFromClient(createLoomcycleClient(connection), connection);
    return null;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [dataLayer, client, connection?.baseUrl, connection?.token, connection?.fetch]);
}

interface Hover {
  star: number;
  x: number;
  y: number;
}

export default function UniverseNavigator({ locale, catalogs, overrides, ...props }: UniverseNavigatorProps) {
  return (
    <LocaleScope locale={locale} catalogs={catalogs} overrides={overrides}>
      <NavigatorBody {...props} lang={locale} />
    </LocaleScope>
  );
}

// The navigator itself, inside the root's LocaleScope so its text is in the
// root's language. `lang` is set only when the root was given a locale.
function NavigatorBody(props: Omit<UniverseNavigatorProps, keyof UniverseLocale> & { lang?: string }) {
  const t = useUniverseT();
  const fmt = useFormat();
  const {
    lang,
    scope,
    browse,
    underPath,
    selection,
    onSelect,
    reloadToken,
    maximized,
    onToggleMaximize,
    subject,
    initialView,
    lens,
    colourBy,
    groupColours,
    onLasso,
  } = props;
  const data = useUniverseDataLayer(props);
  const stageRef = useRef<HTMLDivElement | null>(null);
  const sceneRef = useRef<UniverseScene | null>(null);
  const modelRef = useRef<UniverseModel>(emptyModel());
  const [version, setVersion] = useState(0);
  const [loading, setLoading] = useState<{ docs: number; done: boolean; error?: string }>({ docs: 0, done: false });
  const [glError, setGlError] = useState<string | null>(null);
  const [selected, setSelected] = useState<number[]>([]);
  const selectedRef = useRef(selected);
  selectedRef.current = selected;
  const [results, setResults] = useState<ResultRow[]>([]);
  const [checked, setChecked] = useState<ReadonlySet<number>>(() => new Set());
  const checkedRef = useRef(checked);
  checkedRef.current = checked;
  const [depth, setDepth] = useState(1);
  const [dimOthers, setDimOthers] = useState(true);
  const [animate, setAnimate] = useState(readAnimate);
  const [hiddenKinds, setHiddenKinds] = useState<ReadonlySet<string>>(() => new Set());
  const [hover, setHover] = useState<Hover | null>(null);
  // The view: stars at their place in the Path tree, or in the embedding space.
  // A lens map is a meaning view, so a lens opens there.
  const [viewMode, setViewMode] = useState<UniverseMode>(lens ? "meaning" : "structure");
  useEffect(() => {
    if (lens) setViewMode("meaning");
  }, [lens]);
  // Lasso: armed by the toolbar button, the next drag draws the shape.
  const [lassoOn, setLassoOn] = useState(false);
  // The shape being drawn lives in a ref (moves can arrive faster than renders);
  // the state copy only draws it. endLasso drops both.
  const lassoRef = useRef<LassoPoint[] | null>(null);
  const [lassoPath, setLassoPath] = useState<LassoPoint[] | null>(null);
  const endLasso = useCallback(() => {
    lassoRef.current = null;
    setLassoPath(null);
  }, []);
  const [planar, setPlanar] = useState(false);
  const [queryXyz, setQueryXyz] = useState<[number, number, number] | null>(null);
  // Bumped once when a projection refit lands between two pages of a load.
  const [refitReload, setRefitReload] = useState(0);
  // Server-side filters (the snapshot's `types` / `statuses`); the choices are
  // what the unfiltered sky held, so narrowing never empties the menus.
  const [typeFilter, setTypeFilter] = useState("");
  const [statusFilter, setStatusFilter] = useState("");
  const [choices, setChoices] = useState<{ types: string[]; statuses: string[] }>({ types: [], statuses: [] });
  // What we last reported, so the host echoing it back is not a new navigation.
  const emitted = useRef<string>("");
  const pendingHost = useRef<UniverseSelection | undefined>(undefined);
  // Link authoring: armed on a source star, the next star picked is the target.
  const [linkFrom, setLinkFrom] = useState<number | null>(null);
  const [linkTo, setLinkTo] = useState<number | null>(null);
  const linkFromRef = useRef<number | null>(null);
  linkFromRef.current = linkFrom;
  // Saved views: a view whose filters differ from the sky's waits for the
  // reload they cause (its camera would otherwise be framed away by the new
  // sky); loadSeq counts finished loads.
  const [loadSeq, setLoadSeq] = useState(0);
  const loadSeqRef = useRef(0);
  loadSeqRef.current = loadSeq;
  const pendingView = useRef<{ state: UniverseViewState; afterSeq: number } | null>(null);
  // Live updates (the member-safe change feed): "live" while frames flow,
  // "off" when the server captures no changes or the host offers no feed.
  const [live, setLive] = useState<"live" | "off">("off");
  const [resync, setResync] = useState(0);
  const loadedAt = useRef(0);
  const loadDone = useRef(false);

  const browseKey = `${browse?.scopeId ?? ""}|${browse?.tenant ?? ""}`;
  // Only with a lens does the request name one: without, it stays as it was.
  const lensInput = lens ? { lens } : {};
  // The groups by value, so a host passing a fresh object each render does
  // not recolour each render.
  const groupsKey = useMemo(
    () => (colourBy ? JSON.stringify([colourBy, groupColours ?? null]) : ""),
    [colourBy, groupColours],
  );

  // ---- the scene ----
  const onSelectRef = useRef(onSelect);
  onSelectRef.current = onSelect;
  const emit = useCallback((c: number) => {
    const m = modelRef.current;
    if (c < 0 || c >= m.chunkCount) return;
    const di = m.chunk.doc[c];
    const sel = {
      documentId: m.doc.id[di],
      chunkId: m.doc.root[di] === c ? undefined : m.chunk.id[c],
      path: m.doc.paths[di]?.[0],
    };
    emitted.current = `${sel.documentId}|${sel.chunkId ?? ""}`;
    onSelectRef.current?.(sel);
  }, []);

  useEffect(() => {
    const el = stageRef.current;
    if (!el) return;
    let scene: UniverseScene;
    try {
      scene = new UniverseScene(el, {
        onHover: (star, x, y) => setHover(star >= 0 ? { star, x, y } : null),
        onPick: (star, additive) => {
          const m = modelRef.current;
          const from = linkFromRef.current;
          if (from !== null) {
            if (star < m.chunkCount && star !== from) setLinkTo(star);
            return;
          }
          if (star >= m.chunkCount) {
            sceneRef.current?.flyTo(star);
            return;
          }
          setSelected((cur) => {
            if (!additive) return [star];
            return cur.includes(star) ? cur.filter((s) => s !== star) : [...cur, star];
          });
          if (!additive) emit(star);
        },
        onDoublePick: (star) => sceneRef.current?.flyTo(star),
      });
    } catch (e) {
      setGlError(e instanceof Error ? e.message : String(e));
      return;
    }
    sceneRef.current = scene;
    // The host's theme can change under us (a data-theme flip on <html>).
    const mo = new MutationObserver(() => scene.refreshTheme());
    mo.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme", "class"] });
    const mq = window.matchMedia?.("(prefers-color-scheme: light)");
    const onMq = () => scene.refreshTheme();
    mq?.addEventListener("change", onMq);
    return () => {
      mo.disconnect();
      mq?.removeEventListener("change", onMq);
      scene.dispose();
      sceneRef.current = null;
    };
  }, [emit]);

  // The scene draws a few words and counts of its own; give it the root's.
  useEffect(() => {
    sceneRef.current?.setText({ query: t("scene.query"), count: (n) => fmt.number(n) });
  }, [t, fmt]);

  useEffect(() => {
    sceneRef.current?.setAnimate(animate);
    try {
      localStorage.setItem(ANIMATE_KEY, animate ? "1" : "0");
    } catch {
      // storage blocked: the toggle still works for this page
    }
  }, [animate]);

  // ---- loading, page by page ----
  useEffect(() => {
    if (!data) return;
    const ac = new AbortController();
    const m = emptyModel();
    modelRef.current = m;
    setSelected([]);
    setLinkFrom(null);
    setLinkTo(null);
    setResults([]);
    setChecked(new Set());
    setVersion((v) => v + 1);
    setLoading({ docs: 0, done: false });
    loadDone.current = false;
    let lastPublish = 0;
    (async () => {
      let cursor: string | undefined;
      for (;;) {
        const page = await data.graphSnapshot(
          {
            scope,
            include: [...SNAPSHOT_INCLUDE],
            page_documents: PAGE_DOCUMENTS,
            // Proposed links draw dashed and can be ruled on from the map.
            include_proposed: true,
            under_path: underPath,
            types: typeFilter ? [typeFilter] : undefined,
            statuses: statusFilter ? [statusFilter] : undefined,
            after: cursor,
            ...lensInput,
          },
          browse,
          ac.signal,
        );
        if (ac.signal.aborted) return;
        addPage(m, page);
        cursor = page.page?.next_cursor;
        const now = performance.now();
        // Publish the first page at once, then at most every 1.5 s: each publish
        // re-lays the sky, so a large scope settles in a few steps, not one per page.
        if (!cursor || lastPublish === 0 || now - lastPublish > PUBLISH_EVERY_MS) {
          lastPublish = now;
          setVersion((v) => v + 1);
        }
        setLoading({ docs: m.docCount, done: !cursor });
        if (!cursor && m.projection.mixedBasis) {
          // A refit moved the frame mid-load: load once more in one frame.
          setRefitReload((n) => (n < 1 ? n + 1 : n));
        }
        if (!cursor) {
          setLoadSeq((n) => n + 1);
          loadDone.current = true;
          loadedAt.current = Date.now();
        }
        if (!cursor) {
          if (!typeFilter && !statusFilter)
            setChoices({
              types: [...new Set(m.doc.type)].filter(Boolean).sort(),
              statuses: [...new Set(m.doc.status)].filter(Boolean).sort(),
            });
          return;
        }
      }
    })().catch((e) => {
      if (ac.signal.aborted) return;
      setLoading((l) => ({ ...l, done: true, error: e instanceof Error ? e.message : String(e) }));
    });
    return () => ac.abort();
    // browse by its primitives (browseKey) so an inline object does not reload.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [data, scope, browseKey, underPath, reloadToken, typeFilter, statusFilter, refitReload, resync, lens]);

  const layout = useMemo<Layout>(() => computeLayout(modelRef.current), [version]);
  const adjacency = useMemo(() => adjacencyOf(modelRef.current), [version]);
  const projected = modelRef.current.projection.placed > 0;
  const frame = useMemo(
    () => (modelRef.current.projection.placed > 0 ? projectionFrame(modelRef.current, planar) : null),
    // version: the model mutates in place between pages.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [version, planar],
  );

  useEffect(() => {
    sceneRef.current?.setData(modelRef.current, layout, frame);
  }, [layout, frame]);

  // Colour by group: the scene re-colours what it holds, nothing is re-read.
  // A host that never colours by group never reaches the scene's colouring.
  const groupsUsed = useRef(false);
  useEffect(() => {
    if (!colourBy && !groupsUsed.current) return;
    groupsUsed.current = true;
    sceneRef.current?.setGroups(colourBy ? { colourBy, groupColours } : null);
    // colourBy / groupColours by value (groupsKey).
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [groupsKey]);
  const grouping = useMemo(
    () => (colourBy ? groupColouring(modelRef.current, colourBy, groupColours) : null),
    // version: the model mutates in place between pages; the groups by value.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [version, groupsKey],
  );

  // No projection (not built, or a runtime without one): the meaning view has
  // nowhere to put the stars, so the map stays in structure.
  const effectiveMode: UniverseMode = projected ? viewMode : "structure";
  useEffect(() => {
    sceneRef.current?.setMode(effectiveMode);
  }, [effectiveMode, layout]);

  useEffect(() => {
    sceneRef.current?.setMarker(effectiveMode === "meaning" && frame && queryXyz ? toFrame(frame, queryXyz) : null);
  }, [effectiveMode, frame, queryXyz]);

  // ---- the host's selection → the map ----
  const resolveHost = useCallback((sel: UniverseSelection | undefined): number => {
    const m = modelRef.current;
    if (!sel?.documentId) return -1;
    if (sel.chunkId) {
      const c = m.chunkIndex.get(sel.chunkId);
      if (c !== undefined) return c;
    }
    const di = m.docIndex.get(sel.documentId);
    return di === undefined ? -1 : m.doc.root[di];
  }, []);

  useEffect(() => {
    const key = selection?.documentId ? `${selection.documentId}|${selection.chunkId ?? ""}` : "";
    if (key === emitted.current) return;
    emitted.current = key;
    if (!key) return;
    const c = resolveHost(selection);
    if (c < 0) {
      pendingHost.current = selection;
      return;
    }
    pendingHost.current = undefined;
    setSelected([c]);
    if (!sceneRef.current?.isInView(c)) sceneRef.current?.flyTo(c);
  }, [selection?.documentId, selection?.chunkId, resolveHost, selection]);

  // A host selection that named a document not loaded yet lands when it loads.
  useEffect(() => {
    if (!pendingHost.current) return;
    const c = resolveHost(pendingHost.current);
    if (c < 0) return;
    pendingHost.current = undefined;
    setSelected([c]);
    sceneRef.current?.flyTo(c);
  }, [version, resolveHost]);

  // ---- selection, search hits → the scene ----
  const focusStars = useMemo(() => {
    const seeds = [...new Set([...selected, ...checked])];
    if (seeds.length === 0) return { edges: [], chunks: new Set<number>(), seeds };
    const kinds = hiddenKinds.size ? new Set(modelRef.current.kinds.filter((k) => !hiddenKinds.has(k))) : undefined;
    const n = neighbourhood(modelRef.current, adjacency, seeds, depth, kinds);
    return { ...n, seeds };
    // version: the model mutates in place between pages.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selected, checked, depth, adjacency, hiddenKinds, version]);

  useEffect(() => {
    const s = sceneRef.current;
    if (!s) return;
    const m = modelRef.current;
    let focus: Set<number> | null = null;
    if (dimOthers && focusStars.seeds.length > 0) {
      focus = new Set(focusStars.chunks);
      // Keep the whole constellation of every endpoint bright, not just the chunk.
      for (const c of [...focusStars.chunks]) {
        const di = m.chunk.doc[c];
        focus.add(m.doc.root[di]);
      }
    }
    s.setSelection(focusStars.seeds, focusStars.edges, focus);
  }, [focusStars, dimOthers, layout]);

  useEffect(() => {
    sceneRef.current?.setHits(results.map((r) => r.chunk).filter((c) => c >= 0));
  }, [results, layout]);

  // The chunks a selected star stands for: a document's root is the whole
  // document, as it is for the links drawn.
  const selectedChunks = useMemo(() => {
    const m = modelRef.current;
    const out = new Set<number>();
    for (const s of focusStars.seeds) {
      const di = m.chunk.doc[s];
      if (m.doc.root[di] === s) {
        const start = m.doc.chunkStart[di];
        for (let c = start; c < start + m.doc.chunkCount[di]; c++) out.add(c);
      } else out.add(s);
    }
    return out;
    // version: the model mutates in place between pages.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [focusStars.seeds, version]);

  // Unselect: the map's own selection, the checked search hits and a link
  // being drawn all go, so the whole sky is bright again and no links are
  // drawn. The host's document stays open; picking a star selects again.
  const clearSelection = useCallback(() => {
    setSelected([]);
    setChecked(new Set());
    setLinkFrom(null);
    setLinkTo(null);
  }, []);
  const hasSelection = selected.length > 0 || checked.size > 0;

  // Esc first cancels a link being drawn, then clears the selection. Not while
  // typing in a field (the search box, the link dialog).
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      const t = e.target as HTMLElement | null;
      if (t && (t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT" || t.isContentEditable)) return;
      if (lassoOn) {
        setLassoOn(false);
        endLasso();
      } else if (linkFrom !== null) {
        setLinkFrom(null);
        setLinkTo(null);
      } else if (hasSelection) clearSelection();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [lassoOn, endLasso, linkFrom, hasSelection, clearSelection]);

  // ---- lasso ----
  const onLassoRef = useRef(onLasso);
  onLassoRef.current = onLasso;
  const lassoPoint = (e: React.PointerEvent<SVGSVGElement>): LassoPoint => {
    const r = e.currentTarget.getBoundingClientRect();
    return [e.clientX - r.left, e.clientY - r.top];
  };
  const lassoDown = (e: React.PointerEvent<SVGSVGElement>) => {
    try {
      e.currentTarget.setPointerCapture(e.pointerId);
    } catch {
      // no capture (an old engine): the drag still works inside the stage
    }
    lassoRef.current = [lassoPoint(e)];
    setLassoPath(lassoRef.current);
  };
  const lassoMove = (e: React.PointerEvent<SVGSVGElement>) => {
    const path = lassoRef.current;
    if (!path) return;
    const p = lassoPoint(e);
    const last = path[path.length - 1];
    // A vertex every few pixels is plenty for the shape and keeps the test cheap.
    if (Math.hypot(p[0] - last[0], p[1] - last[1]) < 3) return;
    lassoRef.current = [...path, p];
    setLassoPath(lassoRef.current);
  };
  const lassoUp = () => {
    const poly = lassoRef.current;
    endLasso();
    setLassoOn(false);
    const s = sceneRef.current;
    if (!poly || poly.length < 3 || !s) return;
    const stars = starsInLasso(s.screenPoints(), poly);
    setSelected(stars);
    setChecked(new Set());
    onLassoRef.current?.(lassoDocuments(modelRef.current, stars));
  };

  // After a write, re-read the links of the documents it touched (one snapshot
  // page of exactly those documents holds every link into and out of them).
  const refreshDocs = useCallback(
    async (docIds: string[]) => {
      if (!data) return;
      const page = await data.graphSnapshot(
        {
          scope,
          document_ids: docIds,
          include: ["documents", "chunks", "edges"],
          include_proposed: true,
          page_documents: docIds.length,
        },
        browse,
      );
      refreshEdges(modelRef.current, page, new Set(docIds));
      setVersion((v) => v + 1);
    },
    // browse by its primitives (browseKey).
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [data, scope, browseKey],
  );

  const writeLink = async (kind: string, mode: "propose" | "assert") => {
    const m = modelRef.current;
    if (!data?.writeLink || linkFrom === null || linkTo === null) return;
    await data.writeLink({ scope, fromId: m.chunk.id[linkFrom], toId: m.chunk.id[linkTo], kind, mode }, browse);
    const docs = [...new Set([m.doc.id[m.chunk.doc[linkFrom]], m.doc.id[m.chunk.doc[linkTo]]])];
    const from = linkFrom;
    setLinkFrom(null);
    setLinkTo(null);
    await refreshDocs(docs);
    setSelected([from]);
  };

  const reviewLink = async (edge: ModelEdge, verdict: "accept" | "reject", reason?: string) => {
    if (!data?.reviewLink) return;
    await data.reviewLink({ scope, id: edge.id, verdict, reason }, browse);
    await refreshDocs([...new Set([edge.fromDocId, edge.toDocId])].filter(Boolean));
  };

  // ---- live updates ----
  // The feed opens with each load (it starts at the head, so nothing written
  // during the load is missed); changes queue until the load is done, then the
  // documents they name are re-read and spliced in place, coalesced.
  useEffect(() => {
    if (!data?.documentFeed || scope === "agent") {
      setLive("off");
      return;
    }
    const ac = new AbortController();
    const pending = new Set<string>();
    let timer: ReturnType<typeof setTimeout> | undefined;
    let fatal = false;
    const flush = async () => {
      timer = undefined;
      if (!loadDone.current) {
        timer = setTimeout(flush, LIVE_BATCH_MS);
        return;
      }
      const ids = [...pending];
      pending.clear();
      for (let i = 0; i < ids.length && !ac.signal.aborted; i += 500) {
        const batch = ids.slice(i, i + 500);
        const page = await data.graphSnapshot(
          {
            scope,
            document_ids: batch,
            include: [...SNAPSHOT_INCLUDE],
            include_proposed: true,
            under_path: underPath,
            types: typeFilter ? [typeFilter] : undefined,
            statuses: statusFilter ? [statusFilter] : undefined,
            page_documents: batch.length,
            ...lensInput,
          },
          browse,
          ac.signal,
        );
        if (ac.signal.aborted) return;
        const m = modelRef.current;
        // Stars are chunk indexes, which a splice renumbers: carry the
        // selection, the checked hits and the result list across by id.
        const idOf = (c: number) => (c >= 0 && c < m.chunkCount ? m.chunk.id[c] : "");
        const selIds = selectedRef.current.map(idOf);
        const checkedIds = [...checkedRef.current].map(idOf);
        spliceDocuments(m, page, new Set(batch));
        const back = (id: string) => (id ? (m.chunkIndex.get(id) ?? -1) : -1);
        setSelected(selIds.map(back).filter((c) => c >= 0));
        setChecked(new Set(checkedIds.map(back).filter((c) => c >= 0)));
        setResults((rs) => rs.map((r) => ({ ...r, chunk: back(r.chunkId) })));
        setLinkFrom(null);
        setLinkTo(null);
        setHover(null);
        if (m.projection.mixedBasis) setRefitReload((n) => n + 1);
        setVersion((v) => v + 1);
      }
    };
    (async () => {
      for await (const f of data.documentFeed!(scope, browse, ac.signal)) {
        if (f.kind === "feed") setLive(f.enabled ? "live" : "off");
        else if (f.kind === "change") {
          pending.add(f.documentId);
          if (!timer) timer = setTimeout(() => void flush().catch(() => setResync((n) => n + 1)), LIVE_BATCH_MS);
        } else if (f.code !== "store_unavailable") {
          // Refused (an old runtime without the route, a revoked credential):
          // stop, and fall back to reloading on return to the tab.
          fatal = true;
          setLive("off");
          return;
        }
      }
      // A clean end (the server restarted, the network dropped): no cursor to
      // resume from, so reload the sky and open a new stream.
      if (!ac.signal.aborted && !fatal) setTimeout(() => setResync((n) => n + 1), FEED_RESYNC_MS);
    })().catch(() => {
      if (!ac.signal.aborted) setLive("off");
    });
    return () => {
      ac.abort();
      if (timer) clearTimeout(timer);
    };
    // The feed restarts with every load (the same keys as the load effect).
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [data, scope, browseKey, underPath, reloadToken, typeFilter, statusFilter, refitReload, resync, lens]);

  // Without live updates, a reader coming back to the tab after a while gets a
  // fresh sky rather than a stale one.
  useEffect(() => {
    if (live === "live") return;
    const onBack = () => {
      if (document.visibilityState === "visible" && loadDone.current && Date.now() - loadedAt.current > STALE_AFTER_MS)
        setResync((n) => n + 1);
    };
    document.addEventListener("visibilitychange", onBack);
    window.addEventListener("focus", onBack);
    return () => {
      document.removeEventListener("visibilitychange", onBack);
      window.removeEventListener("focus", onBack);
    };
  }, [live]);

  // ---- saved views ----
  const currentView = (): UniverseViewState => {
    const m = modelRef.current;
    const state: UniverseViewState = {
      mode: viewMode,
      planar,
      depth,
      focus: dimOthers,
      hiddenKinds: [...hiddenKinds].sort(),
    };
    if (typeFilter) state.type = typeFilter;
    if (statusFilter) state.status = statusFilter;
    const cam = sceneRef.current?.getCamera();
    if (cam) state.camera = cam;
    const c = selected[0];
    if (c !== undefined && c < m.chunkCount) {
      const di = m.chunk.doc[c];
      state.selection = { documentId: m.doc.id[di] };
      if (m.doc.root[di] !== c) state.selection.chunkId = m.chunk.id[c];
    }
    return state;
  };

  // The camera and selection of a view, once the sky they refer to is loaded.
  const landView = useCallback(
    (state: UniverseViewState) => {
      if (state.camera) sceneRef.current?.setCamera(state.camera);
      if (state.selection) {
        const c = resolveHost(state.selection);
        if (c >= 0) {
          setSelected([c]);
          emit(c);
          if (!state.camera) sceneRef.current?.flyTo(c);
        }
      }
    },
    [resolveHost, emit],
  );

  const applyView = (state: UniverseViewState) => {
    setViewMode(state.mode);
    setPlanar(state.planar);
    setDepth(state.depth);
    setDimOthers(state.focus);
    setHiddenKinds(new Set(state.hiddenKinds));
    const reloads = (state.type ?? "") !== typeFilter || (state.status ?? "") !== statusFilter;
    setTypeFilter(state.type ?? "");
    setStatusFilter(state.status ?? "");
    if (reloads || !loading.done) pendingView.current = { state, afterSeq: loadSeqRef.current };
    else landView(state);
  };

  useEffect(() => {
    const p = pendingView.current;
    if (!p || loadSeq <= p.afterSeq) return;
    pendingView.current = null;
    landView(p.state);
  }, [loadSeq, landView]);

  // A host asking to open on a saved view (a board's "open in the star map").
  const appliedInitial = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (!data?.getView || !initialView || appliedInitial.current === initialView) return;
    appliedInitial.current = initialView;
    data
      .getView(scope, initialView, browse)
      .then((v) => {
        if (v) applyView(v.state);
      })
      .catch((e) =>
        setLoading((l) => ({
          ...l,
          error: t("notice.savedViewFailed", { error: e instanceof Error ? e.message : String(e) }),
        })),
      );
    // applyView reads the current filters; it must not re-run when they change.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [data, initialView, scope, browseKey]);

  const viewsApi = useMemo(() => {
    const d = data;
    if (!d?.listViews || !d.saveView || !d.deleteView) return null;
    return {
      load: () => d.listViews!(scope, browse),
      remove: (v: SavedUniverseView) => d.deleteView!(scope, v.documentId, browse),
      save: (title: string, state: UniverseViewState) => d.saveView!(scope, title, state, browse),
    };
    // browse by its primitives (browseKey).
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [data, scope, browseKey]);

  // ---- toolbar actions ----
  const frameSelection = () => {
    const stars = focusStars.seeds.length ? focusStars.seeds : results.map((r) => r.chunk).filter((c) => c >= 0);
    sceneRef.current?.frame(stars);
  };

  const pickResult = (r: ResultRow) => {
    if (r.chunk < 0) return;
    // Choosing a link's target: a search hit is as good as a click on its star.
    if (linkFrom !== null) {
      if (r.chunk !== linkFrom) setLinkTo(r.chunk);
      return;
    }
    setSelected([r.chunk]);
    sceneRef.current?.flyTo(r.chunk);
    emit(r.chunk);
  };

  const m = modelRef.current;
  const linkKinds = useMemo(() => {
    const counts = new Map<string, number>();
    for (const e of focusStars.edges) counts.set(e.kind, (counts.get(e.kind) ?? 0) + 1);
    return [...counts.entries()].sort((a, b) => b[1] - a[1]);
  }, [focusStars.edges]);

  // An unusable lens is refused "lens_unavailable: <name> (<why>)" inside the
  // load error: show the reason on its own, not as a failed load.
  const lensRefusal = loading.error ? /lens_unavailable:\s*([^"\n]*)/.exec(loading.error)?.[1]?.trim() : undefined;

  return (
    <div className="loomcycle-universe" {...(lang ? { lang } : {})}>
      <div className="lu-toolbar">
        <div className="lu-switch" role="group" aria-label={t("toolbar.view")}>
          <button
            type="button"
            aria-pressed={effectiveMode === "structure"}
            className={effectiveMode === "structure" ? "active" : undefined}
            onClick={() => setViewMode("structure")}
            title={t("toolbar.structureTitle")}
          >
            {t("toolbar.structure")}
          </button>
          <button
            type="button"
            aria-pressed={effectiveMode === "meaning"}
            className={effectiveMode === "meaning" ? "active" : undefined}
            disabled={!projected}
            onClick={() => setViewMode("meaning")}
            title={
              projected
                ? t("toolbar.meaningTitle")
                : t("toolbar.meaningOffTitle", { route: "POST /v1/_document/project" })
            }
          >
            {t("toolbar.meaning")}
          </button>
        </div>
        {effectiveMode === "meaning" && (
          <label className="lu-field" title={t("toolbar.planarTitle")}>
            <input type="checkbox" checked={planar} onChange={(e) => setPlanar(e.target.checked)} />
            {t("toolbar.planar")}
          </label>
        )}
        {lens && (
          <span className="lu-lens" title={t("toolbar.lensTitle")}>
            {t("toolbar.lens", { lens })}
          </span>
        )}
        <button type="button" onClick={() => sceneRef.current?.home()} title={t("toolbar.homeTitle")}>
          ⌂
        </button>
        <button type="button" onClick={frameSelection} title={t("toolbar.frameTitle")}>
          ⤢
        </button>
        {data?.writeLink && (
          <button
            type="button"
            aria-pressed={linkFrom !== null}
            className={linkFrom !== null ? "active" : undefined}
            disabled={linkFrom === null && selected.length !== 1}
            onClick={() => {
              setLassoOn(false);
              endLasso();
              if (linkFrom !== null) {
                setLinkFrom(null);
                setLinkTo(null);
              } else if (selected.length === 1) setLinkFrom(selected[0]);
            }}
            title={
              linkFrom !== null
                ? t("toolbar.linkCancelTitle")
                : selected.length === 1
                  ? t("toolbar.linkTitle")
                  : t("toolbar.linkDisabledTitle")
            }
          >
            {t("toolbar.link")}
          </button>
        )}
        {onLasso && (
          <button
            type="button"
            className={lassoOn ? "lu-lasso-toggle active" : "lu-lasso-toggle"}
            aria-pressed={lassoOn}
            onClick={() => {
              endLasso();
              setLassoOn(!lassoOn);
              setLinkFrom(null);
              setLinkTo(null);
            }}
            title={lassoOn ? t("toolbar.lassoCancelTitle") : t("toolbar.lassoTitle")}
          >
            {t("toolbar.lasso")}
          </button>
        )}
        <button
          type="button"
          onClick={clearSelection}
          disabled={!hasSelection}
          title={t("toolbar.unselectTitle")}
        >
          {t("toolbar.unselect")}
        </button>
        {viewsApi && (
          <ViewsMenu
            load={viewsApi.load}
            onOpen={(v) => applyView(v.state)}
            onSave={async (title) => {
              await viewsApi.save(title, currentView());
            }}
            onDelete={viewsApi.remove}
          />
        )}
        <label className="lu-field" title={t("toolbar.depthTitle")}>
          {t("toolbar.depth")}
          <select value={depth} onChange={(e) => setDepth(Number(e.target.value))}>
            <option value={1}>1</option>
            <option value={2}>2</option>
            <option value={3}>3</option>
          </select>
        </label>
        {(choices.types.length > 1 || typeFilter) && (
          <select value={typeFilter} onChange={(e) => setTypeFilter(e.target.value)} title={t("toolbar.typeTitle")}>
            <option value="">{t("toolbar.allTypes")}</option>
            {choices.types.map((t) => (
              <option key={t} value={t}>
                {t}
              </option>
            ))}
          </select>
        )}
        {(choices.statuses.length > 1 || statusFilter) && (
          <select value={statusFilter} onChange={(e) => setStatusFilter(e.target.value)} title={t("toolbar.statusTitle")}>
            <option value="">{t("toolbar.allStatuses")}</option>
            {choices.statuses.map((t) => (
              <option key={t} value={t}>
                {t}
              </option>
            ))}
          </select>
        )}
        <label className="lu-field" title={t("toolbar.focusTitle")}>
          <input type="checkbox" checked={dimOthers} onChange={(e) => setDimOthers(e.target.checked)} />
          {t("toolbar.focus")}
        </label>
        <label className="lu-field" title={t("toolbar.animateTitle")}>
          <input type="checkbox" checked={animate} onChange={(e) => setAnimate(e.target.checked)} />
          {t("toolbar.animate")}
        </label>
        <span className="lu-status">
          {loading.error
            ? t("status.failed")
            : loading.done
              ? statusLine(t, m, live === "live", effectiveMode === "meaning")
              : t("status.loading", { count: loading.docs })}
        </span>
        {onToggleMaximize && (
          <button type="button" onClick={onToggleMaximize} title={maximized ? t("toolbar.showDocument") : t("toolbar.maximize")}>
            {maximized ? "⇥" : "⛶"}
          </button>
        )}
      </div>
      <div className="lu-stage" ref={stageRef}>
        {glError && (
          <div className="lu-notice">
            {t("notice.noWebgl", { error: glError })}
          </div>
        )}
        {loading.error && lensRefusal === undefined && (
          <div className="lu-notice lu-notice--error">{t("notice.loadFailed", { error: loading.error })}</div>
        )}
        {lensRefusal !== undefined && (
          <div className="lu-notice lu-notice--error">{t("notice.lensUnavailable", { detail: lensRefusal })}</div>
        )}
        {!loading.error && loading.done && m.docCount === 0 && (
          <div className="lu-notice">{t("notice.empty")}</div>
        )}
        {lens && !loading.error && loading.done && m.docCount > 0 && !projected && (
          <div className="lu-notice lu-notice--lens">
            {m.projection.note
              ? t("notice.lensEmpty", { lens, note: m.projection.note })
              : t("notice.lensNoMap", { lens })}
          </div>
        )}
        {lassoOn && (
          <>
            <svg
              className="lu-lasso"
              onPointerDown={lassoDown}
              onPointerMove={lassoMove}
              onPointerUp={lassoUp}
              onPointerCancel={endLasso}
            >
              {lassoPath && <polygon points={lassoPath.map((p) => p.join(",")).join(" ")} />}
            </svg>
            {!lassoPath && <div className="lu-hint">{t("notice.lassoDraw")}</div>}
          </>
        )}
        {linkKinds.length > 0 && (
          <div className="lu-legend">
            {linkKinds.map(([k, n]) => (
              <button
                type="button"
                key={k}
                className={hiddenKinds.has(k) ? "lu-kind lu-kind--off" : "lu-kind"}
                onClick={() =>
                  setHiddenKinds((cur) => {
                    const next = new Set(cur);
                    if (next.has(k)) next.delete(k);
                    else next.add(k);
                    return next;
                  })
                }
                title={hiddenKinds.has(k) ? t("legend.show", { kind: k }) : t("legend.hide", { kind: k })}
              >
                <i style={{ background: kindHex(k) }} />
                {k} <span>{fmt.number(n)}</span>
              </button>
            ))}
          </div>
        )}
        {linkFrom !== null && linkTo === null && (
          <div className="lu-hint">{t("notice.pickTarget")}</div>
        )}
        {linkFrom !== null && linkTo !== null && (
          <LinkDialog
            model={m}
            from={linkFrom}
            to={linkTo}
            onCancel={() => {
              setLinkFrom(null);
              setLinkTo(null);
            }}
            onSubmit={writeLink}
          />
        )}
        {focusStars.seeds.length > 0 && (
          <LinksPanel
            model={m}
            edges={focusStars.edges}
            selectedChunks={selectedChunks}
            canReview={!!data?.reviewLink}
            onJump={(c) => {
              setSelected([c]);
              sceneRef.current?.flyTo(c);
              emit(c);
            }}
            onReview={reviewLink}
          />
        )}
        {hover && <Tooltip model={m} layout={layout} hover={hover} t={t} grouping={grouping} />}
      </div>
      <SearchPanel
        model={m}
        version={version}
        data={data}
        scope={scope}
        browse={browse}
        underPath={underPath}
        results={results}
        onResults={setResults}
        checked={checked}
        onChecked={setChecked}
        onPick={pickResult}
        onFrame={(stars) => sceneRef.current?.frame(stars)}
        // A query's point is in the chunk map's frame, not a lens map's.
        withProjection={projected && !lens}
        onQueryPoint={setQueryXyz}
        memoryScopeId={scope === "agent" ? undefined : scope === "tenant" ? "" : (browse?.scopeId ?? subject)}
      />
    </div>
  );
}

// statusLine is the toolbar's summary once the sky has loaded: independent
// segments, each a whole message, joined by " · ".
function statusLine(t: UniverseT, m: UniverseModel, live: boolean, meaning: boolean): string {
  const parts = [t("status.documents", { count: m.docCount }), t("status.chunks", { count: m.chunkCount })];
  if (m.edgesTruncated) parts.push(t("status.linksCapped"));
  if (live) parts.push(t("status.live"));
  if (meaning) parts.push(t("status.placed", { count: m.projection.placed }));
  return parts.join(" · ");
}

function Tooltip({
  model: m,
  layout: l,
  hover,
  t,
  grouping,
}: {
  model: UniverseModel;
  layout: Layout;
  hover: Hover;
  t: UniverseT;
  grouping: GroupColouring | null;
}) {
  const s = hover.star;
  let body: React.ReactNode;
  if (s >= m.chunkCount) {
    const d = l.dirs[s - m.chunkCount];
    if (!d) return null;
    body = (
      <>
        <strong>{d.path}</strong>
        <span>{t("tooltip.formation", { count: d.docTotal })}</span>
      </>
    );
  } else {
    const di = m.chunk.doc[s];
    const isRoot = m.doc.root[di] === s;
    const color = rgbHex(grouping ? grouping.rgb(s) : chunkRgb(m, s));
    const type = isRoot ? m.doc.type[di] : m.chunk.type[s];
    const status = isRoot ? m.doc.status[di] : m.chunk.status[s];
    body = (
      <>
        <strong>
          <i className="lu-chip" style={{ background: color }} />
          {(isRoot ? m.doc.title[di] : m.chunk.title[s]) || m.chunk.id[s]}
        </strong>
        {!isRoot && <span>{m.doc.title[di]}</span>}
        {m.doc.paths[di]?.[0] && <code>{m.doc.paths[di][0]}</code>}
        <span>
          {[type, status].filter(Boolean).join(" · ")}
          {isRoot ? ` · ${t("tooltip.chunks", { count: m.doc.chunkCount[di] })}` : ""}
        </span>
      </>
    );
  }
  return (
    <div className="lu-tooltip" style={{ transform: `translate(${hover.x + 14}px, ${hover.y + 14}px)` }}>
      {body}
    </div>
  );
}
