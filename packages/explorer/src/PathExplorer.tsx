import {
  useCallback,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type FormEvent,
  type ReactNode,
} from "react";
import type {
  AnnotationTarget,
  AssistantContext,
  BrowseScope,
  NavigatorContext,
  NavigatorSelection,
  PathScope,
  Principal,
} from "./types";
import { availableMode, readNavigatorMode, writeNavigatorMode, type NavigatorMode } from "./lib/navigator";
import type { SchemeTreeDocument } from "./lib/taxonomy";
import TaxonomyNavigator from "./components/TaxonomyNavigator";
import { useExplorerData, type ExplorerDataLayer } from "./lib/dataLayer";
import type { DocSummary } from "./lib/colorScheme";
import {
  LazyPathTree,
  LS_PAGE_LIMIT,
  ancestorsOf,
  documentIdsOf,
  listSubtree,
  parentPathOf,
  type DirMap,
} from "./lib/lazyPathTree";
import {
  ExplorerRoot,
  useResolvedDataLayer,
  type ExplorerDataSource,
  type ExplorerLocale,
} from "./components/ExplorerRoot";
import {
  amendCurrent,
  findDocumentPath,
  followReference,
  jumpTo,
  type DocLocation,
  type Trail,
} from "./lib/docTrail";
import DocTrail from "./components/DocTrail";
import TransferModal from "./components/TransferModal";
import type { TransferRequest } from "./lib/transfer";
import Splitter from "./components/Splitter";
import DocumentViewerBody from "./components/DocumentViewerBody";
import PathTree, {
  buildLazyTree,
  documentSummaryOf,
  isAnnotationEntry,
  nodeCard,
  type PathNode,
} from "./components/PathTree";
import CreateMenu from "./components/CreateMenu";
import Breadcrumb from "./components/Breadcrumb";
import { CollapseButton, PaneIcon, PaneRail } from "./components/Pane";
import { CardBody, documentCard, type CardSpec } from "./components/AnnotationCard";
import { shortcutApplies, usePersistedFlag } from "./lib/persisted";
import { useNarrow } from "./lib/useNarrow";
import { useExT } from "./i18n/text";
import type { EnKey } from "./i18n/en";
import {
  NO_FILTER,
  autoOpen,
  coverageMessage,
  filterActive,
  filterChoices,
  filterTree,
  findCoverage,
  lsFilters,
  searchListed,
  type TreeFilter,
} from "./lib/treeFind";

// PathExplorer is the embeddable Path VFS console (RFC AL): the unified dirent
// tree with directory + document CRUD, and an inline DocumentViewer for document
// dirents. Identity (tenant + subject) is resolved server-side from the
// authenticated principal — the component sends only `scope` (the subtree
// SELECTOR) + the optional RFC AS `browse` override, never an authority grant.
//
// This is the decoupled port of the loomcycle Web UI's PathTreeView: routing is
// replaced by internal selection state (with optional controlled
// `path`/`onPathChange`), the runtime is reached through an injected data layer
// (connection → client → dataLayer), and browse / principal arrive as props
// instead of context hooks. Styles ship separately:
// `import "@loomcycle/explorer/styles.css"`.

const NAME_RE = /^[A-Za-z0-9._-]+$/;

const SCOPES: PathScope[] = ["user", "agent", "tenant"];

// An entry kind's word in the detail pane; an unknown kind shows as it is.
const KIND_KEYS: Record<string, EnKey> = {
  directory: "data.kind.directory",
  document: "data.kind.document",
  volume_mount: "data.kind.volume_mount",
  memory_entry: "data.kind.memory_entry",
};

// Where the tree's collapsed state is remembered, beside its splitter width.
const TREE_KEY = "loomcycle.explorer.collapsed.paths";
// Below this width the console shows one pane at a time: the tree, or what it
// opened, with the other folded to its rail.
const NARROW_PX = 720;
// The Path tree's width until the reader drags it. Narrow enough that the
// document beside it, with its outline open, still reads at close to its
// measure on a laptop-width window.
const TREE_WIDTH_PX = 320;
// How long typing in the filter pauses before the runtime is asked (RFC HA):
// each ask is a fresh filtered listing, so not one per keystroke.
const FILTER_DEBOUNCE_MS = 250;
// The filtered tree's store while there is no filter to list.
const NO_DIRS: DirMap = new Map();
const noDirs = () => NO_DIRS;
const noSubscribe = () => () => {};

// joinPath appends a leaf segment to a canonical parent dir ("" = root).
function joinPath(dir: string, name: string): string {
  return `${dir}/${name}`;
}

function findNode(tree: PathNode[], fullPath: string): PathNode | undefined {
  for (const n of tree) {
    if (n.fullPath === fullPath) return n;
    const hit = findNode(n.children, fullPath);
    if (hit) return hit;
  }
  return undefined;
}

export interface PathExplorerProps extends ExplorerDataSource, ExplorerLocale {
  // ---- Theming. When set, the root carries data-theme; when omitted the
  // component inherits an ancestor's data-theme (dark is the default palette).
  theme?: "light" | "dark";

  // ---- Scope. The initial tree scope; the toolbar select lets the operator
  // switch it at runtime (internal state). Default "user".
  defaultScope?: PathScope;

  // ---- Selection. `path` + `onPathChange` make the selected path controlled
  // (so a host that routes can bridge URL ↔ selection); omit both for internal
  // state. On a scope switch the selection clears (onPathChange fires with
  // undefined). Mirrors the library's tab/onTabChange controlled pattern.
  path?: string;
  onPathChange?: (path: string | undefined) => void;

  // ---- RFC AS browse-by-subject override threaded into every path/document
  // call. Unset → the caller's own subject.
  browse?: BrowseScope;

  // ---- Authenticated principal — only `subject` is read (passed to
  // renderAssistant). Optional.
  principal?: Principal;

  // ---- Optional Document Assistant slot, forwarded to the embedded
  // DocumentViewer. Provide it to show an "assistant" toggle; omit → none.
  renderAssistant?: (ctx: AssistantContext) => ReactNode;

  // ---- Optional: have an annotation written again (tenant-scope documents),
  // forwarded to the embedded DocumentViewer. The host owns how (typically by
  // starting the annotating agent's run). Omit → no Regenerate.
  onRegenerateAnnotation?: (target: AnnotationTarget) => void | Promise<void>;
  // Whether the reader may edit annotations by hand (the operator plane; the
  // runtime refuses anyone else). Default false: no Edit is offered.
  canEditAnnotations?: boolean;

  // ---- Optional second navigator beside the Path tree (the @loomcycle/universe
  // star map). Provide it to show a `tree | stars` switch in the toolbar; the
  // tree stays the default. Omit → tree only, and nothing else is loaded.
  renderNavigator?: (ctx: NavigatorContext) => ReactNode;
  // Ask for a navigator: when set, and whenever it changes, the explorer
  // switches to it and remembers the choice as the toggle does. A host opening
  // a saved star-map view passes "stars". Ignored when the host does not offer
  // that navigator.
  navigator?: NavigatorMode;
  // ---- Optional `taxonomy` navigator (RFC HU): browse the tenant scope's
  // documents by the concept schemes of the tenant ontology. Needs a runtime
  // with GET /v1/_ontology/schemes/tree and a data layer with ontologySchemes
  // and ontologySchemeTree (the connection path has both). Default false.
  taxonomy?: boolean;

  // ---- Errors. Called on a tree-load failure (in addition to the inline
  // banner). The component NEVER redirects on 401 — the host owns the auth flow.
  onError?: (e: unknown) => void;
}

export default function PathExplorer(props: PathExplorerProps) {
  const {
    theme,
    defaultScope,
    path,
    onPathChange,
    browse,
    principal,
    renderAssistant,
    renderNavigator,
    navigator,
    taxonomy,
    onError,
    onRegenerateAnnotation,
    canEditAnnotations,
  } = props;
  const resolved = useResolvedDataLayer(props);
  return (
    <ExplorerRoot theme={theme} dataLayer={resolved} locale={props.locale} catalogs={props.catalogs} overrides={props.overrides}>
      <PathExplorerBody
        defaultScope={defaultScope}
        path={path}
        onPathChange={onPathChange}
        browse={browse}
        principal={principal}
        renderAssistant={renderAssistant}
        renderNavigator={renderNavigator}
        navigator={navigator}
        taxonomy={taxonomy}
        onError={onError}
        onRegenerateAnnotation={onRegenerateAnnotation}
        canEditAnnotations={canEditAnnotations}
      />
    </ExplorerRoot>
  );
}

type PathExplorerBodyProps = Omit<PathExplorerProps, keyof ExplorerDataSource | "theme">;

interface ModalField {
  key: string;
  label: string;
  placeholder?: string;
  value?: string;
}
interface ModalState {
  title: string;
  message?: string;
  fields: ModalField[];
  submitLabel: string;
  danger?: boolean;
  onSubmit: (vals: Record<string, string>) => Promise<void>;
}

function PathExplorerBody({
  defaultScope,
  path: pathProp,
  onPathChange,
  browse: browseProp,
  principal,
  renderAssistant,
  renderNavigator,
  navigator: navigatorProp,
  taxonomy,
  onError,
  onRegenerateAnnotation,
  canEditAnnotations,
}: PathExplorerBodyProps) {
  const data: ExplorerDataLayer = useExplorerData();
  const t = useExT();

  // The navigators this host offers beside the tree, and the one shown. Read
  // before the scope: the taxonomy view browses the tenant scope only, so a
  // console that opens on it starts there.
  const offers = {
    stars: !!renderNavigator,
    taxonomy: !!taxonomy && !!data.ontologySchemes && !!data.ontologySchemeTree,
  };
  const [navMode, setNavModeState] = useState<NavigatorMode>(() =>
    availableMode(readNavigatorMode(globalThis.localStorage), offers),
  );
  const [scope, setScope] = useState<PathScope>(() =>
    navMode === "taxonomy" ? "tenant" : (defaultScope ?? "user"),
  );
  const [internalSelected, setInternalSelected] = useState<string | undefined>(undefined);
  const [err, setErr] = useState<string | null>(null);
  const [modal, setModal] = useState<ModalState | null>(null);
  // The copy / move dialog: one document by id, or a folder's documents.
  const [transfer, setTransfer] = useState<
    { documentId?: string; underPath?: string; fromPath: string } | null
  >(null);
  // Directories the operator has opened. Collapsed by default: opening one is
  // what lists it, so nothing below the root is fetched until it is wanted.
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(() => new Set());

  // Effective selection: controlled `path` prop overrides the internal state.
  const selectedPath = pathProp !== undefined ? pathProp : internalSelected;

  // onPathChange through a ref so the selection setter + scope-reset effect stay
  // stable (a parent passing an inline callback each render doesn't churn them).
  const onPathChangeRef = useRef(onPathChange);
  useEffect(() => {
    onPathChangeRef.current = onPathChange;
  }, [onPathChange]);
  const onErrorRef = useRef(onError);
  useEffect(() => {
    onErrorRef.current = onError;
  }, [onError]);

  // The trail of documents reached by following references (see lib/docTrail).
  // While it has entries, its LAST one is the document on screen — it may have
  // no path at all, so the tree selection cannot be what picks the document.
  const [trail, setTrail] = useState<Trail>([]);
  // navSeq numbers each navigation, so a path lookup that answers after the
  // reader has moved on is dropped instead of yanking the selection back.
  const navSeq = useRef(0);
  // The last path this component reported, to tell a controlled host's echo of
  // it from a path the host chose itself.
  const emittedPath = useRef<string | undefined>(undefined);

  // applySelection moves the tree selection without touching the trail — the
  // trail's own navigation uses it so the tree follows the opened document.
  const applySelection = useCallback((p: string | undefined) => {
    emittedPath.current = p;
    onPathChangeRef.current?.(p);
    setInternalSelected(p); // harmless when controlled; drives display when not
  }, []);

  // setSelected is a FRESH navigation — a tree click, a create/rename/delete, a
  // scope switch — and starts over: the trail records a chain of followed
  // references, and picking a document some other way is not a link in it.
  const setSelected = useCallback(
    (p: string | undefined) => {
      navSeq.current++;
      setTrail((t) => (t.length > 0 ? [] : t));
      applySelection(p);
    },
    [applySelection],
  );

  // A controlled host that moves `path` on its own (not echoing ours) is a fresh
  // navigation too.
  useEffect(() => {
    if (pathProp === undefined || pathProp === emittedPath.current) return;
    navSeq.current++;
    setTrail((t) => (t.length > 0 ? [] : t));
  }, [pathProp]);

  // Memoize browse on its primitives so an inline `browse={{...}}` doesn't churn
  // the fetch effect every render.
  const browse = useMemo<BrowseScope | undefined>(
    () =>
      browseProp && (browseProp.scopeId || browseProp.tenant)
        ? { scopeId: browseProp.scopeId, tenant: browseProp.tenant }
        : undefined,
    [browseProp?.scopeId, browseProp?.tenant],
  );

  // report hands a listing failure to the host. The tree already shows it
  // inline (root: the banner; a directory: its own row), so this never throws.
  const report = useCallback((e: unknown) => {
    onErrorRef.current?.(e);
  }, []);

  // One listing cache per (scope, subject): a new instance on a switch is also
  // what makes a previous subject's in-flight pages land nowhere. Every
  // listing asks for its folders' document counts (RFC HA); a runtime that
  // cannot count leaves them out and the count slots stay empty.
  const lazy = useMemo(
    () => new LazyPathTree(data, scope, browse, LS_PAGE_LIMIT, { withCounts: true }),
    [data, scope, browse],
  );
  const dirs = useSyncExternalStore(lazy.subscribe, lazy.getSnapshot);

  // Search and filter (RFC GZ): a second header line, closed until the search
  // icon or "/" opens it. The search covers the folders already listed; the
  // filter is the runtime's (RFC HA) and covers the whole tree (findCoverage).
  const [findOpen, setFindOpen] = useState(false);
  const [findMode, setFindMode] = useState<"search" | "filter">("search");
  const [query, setQuery] = useState("");
  const [filter, setFilter] = useState<TreeFilter>(NO_FILTER);
  const filtering = findOpen && findMode === "filter" && filterActive(filter);

  // The filter the runtime is asked with: the one typed, once typing pauses;
  // none at once when the filter is cleared or closed.
  const [asked, setAsked] = useState<TreeFilter>(NO_FILTER);
  useEffect(() => {
    const next = filtering ? filter : NO_FILTER;
    const t = setTimeout(() => setAsked(next), filtering ? FILTER_DEBOUNCE_MS : 0);
    return () => clearTimeout(t);
  }, [filtering, filter]);

  // A runtime that answers a filtered listing without filtering it (one from
  // before RFC HA: no echo of the filters), or refuses it (a scope whose
  // documents it cannot read), gets the filter applied here instead, to the
  // folders already listed — until the tree is reloaded or switched.
  const [localFilterIn, setLocalFilterIn] = useState<LazyPathTree | null>(null);
  const localOnly = localFilterIn === lazy;
  const askedKey = `${asked.name.trim()}\u0000${asked.type}\u0000${asked.status}`;
  // The filtered tree is a listing cache of its own, one per filter: each of
  // its folders is a one-level ls with the filters, opened as the reader (or
  // autoOpen) opens it.
  const flazy = useMemo(() => {
    const f = lsFilters(asked);
    return f && !localOnly
      ? new LazyPathTree(data, scope, browse, LS_PAGE_LIMIT, { withCounts: true, filters: f })
      : null;
    // `asked` is read through its key, so an equal filter keeps its listing.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [data, scope, browse, askedKey, localOnly]);
  const fdirs = useSyncExternalStore(flazy?.subscribe ?? noSubscribe, flazy?.getSnapshot ?? noDirs);
  // The folders open in the filtered tree: its own set, so closing the filter
  // gives back the tree as the reader left it. autoTried is every folder the
  // filtered tree opened by itself, never opened by it again.
  const [filterOpen, setFilterOpen] = useState<ReadonlySet<string>>(() => new Set());
  const autoTried = useRef<Set<string>>(new Set());
  useEffect(() => {
    setFilterOpen(new Set());
    autoTried.current = new Set();
    // A refusal is not reported: it falls back to the local filter (below).
    flazy?.loadDir("").catch(() => {});
  }, [flazy]);
  const froot = fdirs.get("");
  const serverFiltered = !!flazy && !!froot?.loaded && findCoverage(froot) === "subtree";
  const fsettled = !!froot && !froot.loading && (froot.loaded || froot.error !== undefined);
  useEffect(() => {
    if (flazy && fsettled && !serverFiltered) setLocalFilterIn(lazy);
  }, [flazy, fsettled, serverFiltered, lazy]);
  useEffect(() => {
    if (!flazy) return;
    for (const d of filterOpen) {
      if (!fdirs.has(d)) flazy.loadDir(d).catch(report);
    }
  }, [flazy, filterOpen, fdirs, report]);
  const ftree = useMemo(() => (serverFiltered ? buildLazyTree(fdirs) : []), [serverFiltered, fdirs]);
  // Open the folders the filter kept, breadth first, up to AUTO_OPEN_FOLDERS:
  // each leads to a match, so the reader sees where the matches are without
  // opening them one by one; past the bound they open on a click.
  useEffect(() => {
    if (!serverFiltered) return;
    const more = autoOpen(ftree, filterOpen, autoTried.current);
    if (more.length === 0) return;
    more.forEach((p) => autoTried.current.add(p));
    setFilterOpen((prev) => new Set([...prev, ...more]));
  }, [serverFiltered, ftree, filterOpen]);

  // The navigator slot (renderNavigator): which navigator shows, whether it has
  // the whole explorer, and what it is told. navReload bumps on every change the
  // explorer makes to the tree, so the star map reloads with it.
  const starsOn = offers.stars && navMode === "stars";
  const taxonomyOn = offers.taxonomy && navMode === "taxonomy";
  const treeOn = !starsOn && !taxonomyOn;
  const setNavMode = useCallback((m: NavigatorMode) => {
    setNavModeState(m);
    writeNavigatorMode(globalThis.localStorage, m);
    if (m !== "stars") setMaximized(false);
    // The taxonomies are the tenant ontology's, over tenant documents.
    if (m === "taxonomy") setScope("tenant");
  }, []);
  const [maximized, setMaximized] = useState(false);
  const [navReload, setNavReload] = useState(0);

  // The tree pane collapses to a rail (RFC GZ), remembered per browser. On a
  // narrow console one pane shows at a time: the tree while the reader picks,
  // then what they picked, with the tree on its rail.
  const consoleRef = useRef<HTMLDivElement>(null);
  const narrow = useNarrow(consoleRef, NARROW_PX);
  const [treeCollapsed, setTreeCollapsed] = usePersistedFlag(TREE_KEY);
  const [narrowTree, setNarrowTree] = useState(() => !pathProp);
  const treeHidden = narrow ? !narrowTree : treeCollapsed && !starsOn;
  const setTreeHidden = useCallback(
    (hide: boolean) => (narrow ? setNarrowTree(!hide) : setTreeCollapsed(hide)),
    [narrow, setTreeCollapsed],
  );
  useEffect(() => {
    if (navigatorProp && availableMode(navigatorProp, offers) === navigatorProp) setNavMode(navigatorProp);
    // Only a change of the request switches; a reader's later toggle stands.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [navigatorProp]);
  // The chunk the viewer is on (reported by it), and a pending request to move
  // it (a star picked inside the open document, or the landing chunk of one
  // being opened).
  const [liveChunk, setLiveChunk] = useState<
    { documentId: string; chunkId?: string } | undefined
  >();
  const [focus, setFocus] = useState<
    { documentId: string; chunkId?: string; seq: number } | undefined
  >();
  const invalidate = useCallback(
    (p: string, opts?: { dropSubtree?: boolean }) => {
      setNavReload((n) => n + 1);
      // The filtered tree, if one is shown, changes with it.
      flazy?.invalidate(p, opts).catch(() => {});
      return lazy.invalidate(p, opts);
    },
    [lazy, flazy],
  );

  // RFC BN: per-document type/status + color settings, so PathTree can color +
  // badge document rows. Fetched per listed page (≤ one page of ids per call —
  // the bound documents_summary is sized for) and merged, rather than once for a
  // whole tree that is no longer loaded at once. Best-effort — a failure just
  // leaves those rows neutral. `requested` keeps a page from being re-asked on
  // every listing change; summaryGen drops answers from before a reset.
  const [summaries, setSummaries] = useState<Map<string, DocSummary>>(() => new Map());
  const requested = useRef<Set<string>>(new Set());
  const summaryGen = useRef(0);
  const resetSummaries = useCallback(() => {
    summaryGen.current++;
    requested.current = new Set();
    setSummaries(new Map());
  }, []);

  // Start over whenever the scope/browse changes (and on mount). Clear the
  // selection on a CHANGE (not on mount) so a stale path from the previous
  // scope/subject doesn't drive the detail pane — but the first run must respect
  // a controlled parent's initial `path` (clearing on mount would fire
  // onPathChange(undefined) and clobber it).
  const firstLoad = useRef(true);
  useEffect(() => {
    if (firstLoad.current) {
      firstLoad.current = false;
    } else {
      setSelected(undefined);
      setErr(null);
      setExpanded(new Set());
      resetSummaries();
    }
    lazy.loadDir("").catch(report);
  }, [lazy, setSelected, resetSummaries, report]);

  // An opened directory that has never been listed gets listed. Keyed on the
  // listings too, so a directory whose cache was dropped (moved away and back)
  // while it stayed open re-lists instead of sitting empty. A FAILED listing is
  // left for its retry row, so an outage doesn't turn into a request loop.
  useEffect(() => {
    for (const d of expanded) {
      if (!dirs.has(d)) lazy.loadDir(d).catch(report);
    }
  }, [lazy, expanded, dirs, report]);

  // Deep link / post-mutation selection: open the selection's ancestors and list
  // them — paging a directory until the selected entry shows, since it may sit
  // past the first page. Skipped on a scope/subject switch: that render still
  // carries the previous selection, which the effect above is clearing.
  const revealedIn = useRef<LazyPathTree | null>(null);
  useEffect(() => {
    const switched = revealedIn.current !== null && revealedIn.current !== lazy;
    revealedIn.current = lazy;
    if (!selectedPath || switched) return;
    const ancestors = ancestorsOf(selectedPath).filter((d) => d !== "");
    setExpanded((prev) => {
      if (ancestors.every((d) => prev.has(d))) return prev;
      const next = new Set(prev);
      ancestors.forEach((d) => next.add(d));
      return next;
    });
    lazy.reveal(selectedPath).catch(report);
  }, [lazy, selectedPath, report]);

  useEffect(() => {
    const fresh: string[] = [];
    for (const listing of [...dirs.values(), ...fdirs.values()]) {
      for (const id of documentIdsOf(listing.entries)) {
        if (!requested.current.has(id)) {
          requested.current.add(id);
          fresh.push(id);
        }
      }
    }
    const gen = summaryGen.current;
    for (let i = 0; i < fresh.length; i += LS_PAGE_LIMIT) {
      data
        .documentsSummary({ documentIds: fresh.slice(i, i + LS_PAGE_LIMIT) }, scope, browse)
        .then((resp) => {
          if (summaryGen.current !== gen) return;
          setSummaries((prev) => {
            const m = new Map(prev);
            for (const d of resp.documents ?? []) m.set(d.document_id, d);
            return m;
          });
        })
        .catch(() => {});
    }
  }, [data, dirs, fdirs, scope, browse]);

  const tree = useMemo(() => buildLazyTree(dirs), [dirs]);

  const [hitAt, setHitAt] = useState(0);
  const findInput = useRef<HTMLInputElement>(null);
  // The runtime's filtered tree is drawn once it has answered with the filters
  // it applied; until then (and on a runtime that does not filter) the filter
  // is applied here to the folders already listed, and the line says so.
  const serverTree = filtering && serverFiltered;
  const coverage = findCoverage(findMode === "filter" && serverTree ? froot : dirs.get(""));
  const listId = useId();
  const typeWidened = serverTree && filter.type !== "" ? Math.max(0, (froot?.typeExpandedTo?.length ?? 0) - 1) : 0;
  const filtered = useMemo(
    () => (filtering && !serverTree ? filterTree(tree, filter, summaries) : undefined),
    [filtering, serverTree, tree, filter, summaries],
  );
  const choices = useMemo(
    () =>
      findOpen && findMode === "filter" ? filterChoices([tree, ftree], summaries) : { types: [], statuses: [] },
    [findOpen, findMode, tree, ftree, summaries],
  );

  // refresh re-lists the root and every open directory, then re-reveals the
  // selection (it may have been on a page the reload folded away).
  const refresh = useCallback(async () => {
    setErr(null);
    resetSummaries();
    setNavReload((n) => n + 1);
    // A reload asks the runtime to filter again, even one that did not before.
    setLocalFilterIn(null);
    await Promise.all([
      lazy.refresh(expanded).catch(report),
      flazy?.refresh(filterOpen).catch(() => {}),
    ]);
    if (selectedPath) await lazy.reveal(selectedPath).catch(report);
  }, [lazy, flazy, expanded, filterOpen, selectedPath, resetSummaries, report]);

  const toggle = useCallback((dir: string) => {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(dir)) next.delete(dir);
      else next.add(dir);
      return next;
    });
  }, []);

  const toggleFiltered = useCallback((dir: string) => {
    setFilterOpen((prev) => {
      const next = new Set(prev);
      if (next.has(dir)) next.delete(dir);
      else next.add(dir);
      return next;
    });
  }, []);

  // Paging and retry act on the tree that is drawn: the filtered one while it is.
  const shownLazy = serverTree && flazy ? flazy : lazy;
  const loadMore = useCallback((dir: string) => shownLazy.loadMore(dir).catch(report), [shownLazy, report]);
  const retry = useCallback(
    (dir: string) => {
      const listing = shownLazy.getSnapshot().get(dir);
      (listing?.loaded ? shownLazy.loadMore(dir) : shownLazy.loadDir(dir)).catch(report);
    },
    [shownLazy, report],
  );

  // A pick in the filtered tree is found there until the full tree has
  // revealed it (the selection effect lists its folders).
  const selected = useMemo(
    () =>
      selectedPath ? (findNode(tree, selectedPath) ?? (serverTree ? findNode(ftree, selectedPath) : undefined)) : undefined,
    [tree, ftree, serverTree, selectedPath],
  );
  const rootErr = dirs.get("")?.error;
  const selectedAnnotation =
    selected?.kind === "directory" ? selected.children.find(isAnnotationEntry) : undefined;

  // Whether the selected directory has its own dirent or exists only through its
  // descendants. A one-level listing reports both as `directory`, so this asks
  // per selection; a data layer without pathIsStored just omits the row.
  const selectedDir = selected?.kind === "directory" ? selected.fullPath : undefined;
  const [stored, setStored] = useState<{ path: string; explicit: boolean } | null>(null);
  useEffect(() => {
    if (!selectedDir || !data.pathIsStored) return;
    let cancelled = false;
    data.pathIsStored(selectedDir, scope, browse).then(
      (explicit) => {
        if (!cancelled) setStored({ path: selectedDir, explicit });
      },
      () => {},
    );
    return () => {
      cancelled = true;
    };
  }, [data, selectedDir, scope, browse]);
  // Only a directory can be implicit; every other kind is a stored entry.
  const storedLabel = !selected
    ? undefined
    : selected.kind !== "directory"
      ? t("data.storedYes")
      : stored?.path === selected.fullPath
        ? stored.explicit
          ? t("data.storedYes")
          : t("data.storedImplicit")
        : undefined;

  // The directory new items are created under: the selected directory, the
  // parent of a selected leaf, or root.
  const currentDir = useMemo(() => {
    if (!selected) return "";
    return selected.kind === "directory" ? selected.fullPath : parentPathOf(selected.fullPath);
  }, [selected]);
  const currentDirLabel = currentDir || "/";

  // Search runs under the selected folder, else the whole tree. The base is
  // taken when the search line opens, so stepping onto a match (which may be
  // selected later) does not move the ground under the search.
  const [searchBase, setSearchBase] = useState("");
  const searching = findOpen && findMode === "search" && query.trim() !== "";
  const hits = useMemo(
    () => (searching ? searchListed(tree, searchBase, query) : []),
    [searching, tree, searchBase, query],
  );
  const hitSet = useMemo(() => new Set(hits.map((h) => h.fullPath)), [hits]);
  const current = hits.length > 0 ? hits[Math.min(hitAt, hits.length - 1)] : undefined;
  // Every folder above the match the search is on opens, so it is drawn.
  useEffect(() => {
    if (!current) return;
    const above = ancestorsOf(current.fullPath).filter((d) => d !== "");
    setExpanded((prev) => {
      if (above.every((d) => prev.has(d))) return prev;
      const next = new Set(prev);
      above.forEach((d) => next.add(d));
      return next;
    });
  }, [current]);
  const treeBox = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!current) return;
    const row = treeBox.current?.querySelector<HTMLElement>(".etree-row.search-current");
    row?.scrollIntoView?.({ block: "nearest" });
  }, [current, expanded]);

  const openFind = useCallback(() => {
    setSearchBase(selected?.kind === "directory" ? selected.fullPath : "");
    setFindOpen(true);
    setHitAt(0);
    // Focus after the line renders.
    setTimeout(() => findInput.current?.focus(), 0);
  }, [selected]);
  const closeFind = useCallback(() => {
    setFindOpen(false);
    setQuery("");
    setFilter(NO_FILTER);
    setHitAt(0);
  }, []);
  const step = (by: number) => {
    if (hits.length === 0) return;
    setHitAt((i) => (((Math.min(i, hits.length - 1) + by) % hits.length) + hits.length) % hits.length);
  };


  const newFolder = useCallback(() => {
    setModal({
      title: t("create.folderTitle", { dir: currentDirLabel }),
      fields: [{ key: "name", label: t("create.folderName"), placeholder: t("create.folderPlaceholder") }],
      submitLabel: t("create.submit"),
      onSubmit: async (v) => {
        const name = v.name.trim();
        if (!NAME_RE.test(name)) throw new Error(t("create.badName"));
        const p = joinPath(currentDir, name);
        await data.pathMkdir(p, scope, browse);
        await invalidate(p).catch(report);
        setSelected(p);
      },
    });
  }, [data, invalidate, currentDir, currentDirLabel, scope, browse, report, setSelected, t]);

  const newDocument = useCallback(() => {
    setModal({
      title: t("create.documentTitle", { dir: currentDirLabel }),
      fields: [
        { key: "name", label: t("create.pathName"), placeholder: t("create.pathPlaceholder") },
        { key: "title", label: t("create.docTitle"), placeholder: t("create.docTitlePlaceholder") },
      ],
      submitLabel: t("create.submit"),
      onSubmit: async (v) => {
        const name = v.name.trim();
        if (!NAME_RE.test(name)) throw new Error(t("create.badName"));
        const title = v.title.trim() || name;
        const p = joinPath(currentDir, name);
        await data.documentCreate(title, p, scope, browse);
        await invalidate(p).catch(report);
        setSelected(p);
      },
    });
  }, [data, invalidate, currentDir, currentDirLabel, scope, browse, report, setSelected, t]);

  const renameSelected = useCallback(() => {
    if (!selected) return;
    setModal({
      title: t("move.title", { path: selected.fullPath }),
      fields: [{ key: "to", label: t("move.newPath"), value: selected.fullPath }],
      submitLabel: t("move.submit"),
      onSubmit: async (v) => {
        const to = v.to.trim();
        if (!to.startsWith("/")) throw new Error(t("move.badPath"));
        await data.pathMv(selected.fullPath, to, scope, browse);
        await Promise.all([
          invalidate(selected.fullPath, { dropSubtree: true }),
          invalidate(to),
        ]).catch(report);
        setSelected(to);
      },
    });
  }, [data, invalidate, selected, scope, browse, report, setSelected, t]);

  const deleteSelected = useCallback(() => {
    if (!selected) return;
    if (selected.kind === "document") {
      const ref = selected.resourceRef as { document_id?: string } | undefined;
      const id = ref?.document_id;
      setModal({
        title: t("data.deleteDocTitle", { path: selected.fullPath }),
        message: t("data.deleteDocMessage"),
        fields: [],
        submitLabel: t("data.deleteSubmit"),
        danger: true,
        onSubmit: async () => {
          if (!id) throw new Error(t("data.noDocumentId"));
          await data.documentDelete(id, scope, browse);
          await invalidate(selected.fullPath).catch(report);
          setSelected(undefined);
        },
      });
      return;
    }
    // Directory: cascade-delete contained Documents (so no orphaned content),
    // then remove the dirent subtree — in every scope: a tenant-scope branch
    // delete used to drop only the names, leaving its documents unreachable.
    // The tree holds only the directories that were opened, so the branch is
    // listed in full here — the confirmation must count, and the delete must
    // reach, every Document under it, not just the ones on screen.
    const target = selected;
    setErr(null);
    void (async () => {
      let subtree;
      try {
        subtree = await listSubtree(data, target.fullPath, scope, browse);
      } catch (e) {
        setErr(t("data.listFailed", { path: target.fullPath, error: e instanceof Error ? e.message : String(e) }));
        return;
      }
      const docIds = documentIdsOf(subtree);
      setModal({
        title: t("data.deleteBranchTitle", { path: target.fullPath }),
        message:
          subtree.length === 0
            ? t("data.deleteEmptyFolder")
            : docIds.length > 0
              ? t("data.deleteBranchDocs", { count: docIds.length })
              : t("data.deleteBranch"),
        fields: [],
        submitLabel: t("data.deleteSubmit"),
        danger: true,
        onSubmit: async () => {
          for (const id of docIds) {
            await data.documentDelete(id, scope, browse);
          }
          await data.pathRm(target.fullPath, scope, true, browse);
          await invalidate(target.fullPath, { dropSubtree: true }).catch(report);
          setSelected(undefined);
        },
      });
    })();
  }, [data, invalidate, selected, scope, browse, report, setSelected, t]);

  const mutable = selected && (selected.kind === "directory" || selected.kind === "document");

  // Copy or move the selected document, or every document under the selected
  // folder, into another scope. Hidden when the data layer cannot do it.
  const canTransfer = !!data.documentsTransfer && !!mutable;
  const transferSelected = useCallback(() => {
    if (!selected) return;
    if (selected.kind === "document") {
      const id = (selected.resourceRef as { document_id?: string } | undefined)?.document_id;
      if (!id) {
        setErr(t("data.noDocumentIdEntry"));
        return;
      }
      setTransfer({ documentId: id, fromPath: selected.fullPath });
      return;
    }
    setTransfer({ underPath: selected.fullPath, fromPath: selected.fullPath });
  }, [selected, t]);
  // After a real copy or move: a move took the selection out of this scope; a
  // copy into this scope added names under the new path.
  const transferDone = useCallback(
    (req: TransferRequest) => {
      if (req.op === "move") {
        void invalidate(req.from, { dropSubtree: true }).catch(report);
        setTrail([]);
        setSelected(undefined);
        return;
      }
      if (req.toScope === scope) void invalidate(req.to).catch(report);
    },
    [invalidate, report, scope, setSelected],
  );

  // The document on screen: the trail's last entry while references are being
  // followed, else the document the tree selection names.
  const view = useMemo<DocLocation | undefined>(() => {
    if (trail.length > 0) return trail[trail.length - 1];
    if (selected?.kind !== "document") return undefined;
    return {
      documentId: (selected.resourceRef as { document_id?: string })?.document_id ?? "",
      path: selected.fullPath,
      title: selected.name,
    };
  }, [trail, selected]);

  // openDocument follows a reference into another document. The tree follows
  // when that document's path is known: first from the directories already
  // listed, then by asking the data layer. Until (or unless) a path turns up the
  // document is open by id, with the tree selection cleared.
  const openDocument = useCallback(
    (target: DocLocation, from: DocLocation) => {
      const seq = ++navSeq.current;
      const known = findDocumentPath(lazy.getSnapshot(), target.documentId);
      setTrail(followReference(trail, { ...from, path: view?.path }, { ...target, path: known }));
      applySelection(known);
      if (known || !data.documentPath) return;
      data.documentPath(target.documentId, scope, browse).then(
        (p) => {
          if (!p || navSeq.current !== seq) return;
          setTrail((t) => amendCurrent(t, target.documentId, { path: p }));
          applySelection(p);
        },
        () => {}, // best-effort: the document is already open by id
      );
    },
    [data, lazy, trail, view?.path, scope, browse, applySelection],
  );

  // jumpToCrumb returns to an earlier document on the trail (Back = the previous
  // one), restoring the chunk that was selected there.
  const jumpToCrumb = useCallback(
    (index: number) => {
      const next = jumpTo(trail, index);
      if (next === trail) return;
      navSeq.current++;
      setTrail(next);
      applySelection(next[next.length - 1].path);
    },
    [trail, applySelection],
  );

  const onDocTitle = useCallback(
    (documentId: string, title: string) => setTrail((t) => amendCurrent(t, documentId, { title })),
    [],
  );

  // A pick in the navigator. Another chunk of the open document moves the
  // viewer in place; another document opens as a fresh navigation — by its Path
  // name when it has one (so the tree follows), else by id.
  const onNavigatorSelect = useCallback(
    (sel: NavigatorSelection & { documentId: string }) => {
      setFocus((f) => ({
        documentId: sel.documentId,
        chunkId: sel.chunkId,
        seq: (f?.seq ?? 0) + 1,
      }));
      if (view?.documentId === sel.documentId) return;
      if (sel.path) {
        setSelected(sel.path);
        return;
      }
      navSeq.current++;
      setTrail([{ documentId: sel.documentId, chunkId: sel.chunkId }]);
      applySelection(undefined);
    },
    [view?.documentId, setSelected, applySelection],
  );

  // A document picked in the taxonomy opens at once by id, as a fresh
  // navigation; its Path name, when it has one, selects it in the tree too, so
  // the breadcrumb and the document's actions follow.
  const openFromTaxonomy = useCallback(
    (d: SchemeTreeDocument) => {
      navSeq.current++;
      setTrail([{ documentId: d.document_id, path: d.path, title: d.title }]);
      applySelection(d.path);
      if (narrow) setNarrowTree(false);
    },
    [applySelection, narrow],
  );

  const navigatorCtx = useMemo<NavigatorContext>(
    () => ({
      scope,
      browse,
      selection: {
        documentId: view?.documentId,
        chunkId:
          liveChunk && liveChunk.documentId === view?.documentId ? liveChunk.chunkId : undefined,
        path: view?.path,
      },
      onSelect: onNavigatorSelect,
      reloadToken: navReload,
      maximized,
      onToggleMaximize: () => setMaximized((m) => !m),
      subject: principal?.subject,
    }),
    [
      scope,
      browse,
      view?.documentId,
      view?.path,
      liveChunk,
      onNavigatorSelect,
      navReload,
      maximized,
      principal?.subject,
    ],
  );
  const focusForView = focus && view && focus.documentId === view.documentId ? focus : undefined;

  // rename / delete act on the tree's selected entry, so they are offered only
  // when that entry IS the document on screen (not while its path is unknown, or
  // its directory is still being listed).
  const viewIsSelected =
    !!view?.path && selected?.kind === "document" && selected.fullPath === view.path;

  // A pick in the tree. On a narrow console a document takes the screen and
  // the tree goes to its rail; a folder keeps the tree, to browse on.
  const pick = useCallback(
    (n: PathNode) => {
      setSelected(n.fullPath);
      if (narrow && n.kind !== "directory") setNarrowTree(false);
    },
    [narrow, setSelected],
  );

  // A breadcrumb segment selects its folder and shows it in the tree.
  const revealFolder = useCallback(
    (folder: string) => {
      setSelected(folder);
      // Open the folder too, so it is listed and shows what it holds.
      setExpanded((prev) => (prev.has(folder) ? prev : new Set(prev).add(folder)));
      setTreeHidden(false);
      if (navMode !== "tree") setNavMode("tree");
    },
    [setSelected, setTreeHidden, navMode, setNavMode],
  );

  // A breadcrumb segment's card: a folder's from the tree (its _annotation's
  // brief), the document's from the summaries the tree loaded, else read by id.
  const crumbCard = useCallback(
    (segment: string, isDocument: boolean): CardSpec | undefined => {
      const node = findNode(tree, segment);
      if (!isDocument) {
        return node
          ? nodeCard(node, summaries, t("tree.folderType"))
          : { title: segment.slice(segment.lastIndexOf("/") + 1), type: t("tree.folderType"), path: segment };
      }
      if (!view?.documentId) return undefined;
      const s = node ? documentSummaryOf(node, summaries) : undefined;
      return documentCard(
        view.documentId,
        s?.title || view.title || segment.slice(segment.lastIndexOf("/") + 1),
        { data, scope, browse },
        s ? { type: s.type, status: s.status, brief: s.brief ?? "" } : undefined,
      );
    },
    [tree, summaries, view?.documentId, view?.title, data, scope, browse, t],
  );

  // Keyboard: "[" folds the tree, "/" opens the search line.
  const keysRef = useRef<(e: KeyboardEvent) => void>(() => {});
  keysRef.current = (e: KeyboardEvent) => {
    if (!shortcutApplies(e, consoleRef.current)) return;
    if (e.key === "[" && !starsOn) setTreeHidden(!treeHidden);
    else if (e.key === "/" && treeOn) {
      setTreeHidden(false);
      openFind();
    } else return;
    e.preventDefault();
  };
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => keysRef.current(e);
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  // The folder's annotation: its `_annotation` document's summary is the
  // folder's card, shown as the detail pane's content.
  const folderCard = selected?.kind === "directory" ? nodeCard(selected, summaries, t("tree.folderType")) : undefined;
  const kindLabel = (kind: string) => (KIND_KEYS[kind] ? t(KIND_KEYS[kind]) : kind);
  const coverageNote = coverageMessage(findMode, coverage, findMode === "search" ? searchBase : "");

  return (
    <>
      <div className={`paths-console${narrow ? " narrow" : ""}`} ref={consoleRef}>
        <Splitter
          className={starsOn ? "paths-view paths-view--stars" : "paths-view"}
          defaultLeftWidth={starsOn ? 720 : TREE_WIDTH_PX}
          minLeftWidth={280}
          minRightWidth={300}
          storageKey={starsOn ? "loomcycle.explorer.split.stars" : "loomcycle.explorer.split.paths"}
          hideRight={(starsOn && maximized) || (narrow && !treeHidden)}
          hideLeft={treeHidden}
          onHandleDoubleClick={starsOn ? undefined : () => setTreeHidden(true)}
          leftRail={
            <PaneRail
              side="left"
              label={taxonomyOn ? t("taxonomy.label") : t("tree.pathTree")}
              icon="tree"
              shortcut="["
              onExpand={() => setTreeHidden(false)}
            />
          }
        >
          <div className="left">
            <div className="paths-toolbar">
              {/* One line (RFC GZ): scope, tree/stars, search, one "+" menu,
                  reload, and the edge's collapse control. The subject is the
                  topbar's, and the folder a new item goes into is named by the
                  create dialog. */}
              <div className="paths-scope" role="group" aria-label={t("scope.label")}>
                {SCOPES.map((s) => (
                  <button
                    key={s}
                    type="button"
                    aria-pressed={scope === s}
                    className={scope === s ? "active" : undefined}
                    onClick={() => setScope(s)}
                    disabled={taxonomyOn && s !== "tenant"}
                    title={taxonomyOn && s !== "tenant" ? t("taxonomy.tenantOnly") : t(`scope.browse.${s}`)}
                  >
                    {t(`scope.${s}`)}
                  </button>
                ))}
              </div>
              {(offers.stars || offers.taxonomy) && (
                <div className="paths-nav-switch" role="group" aria-label={t("nav.label")}>
                  <button
                    type="button"
                    aria-pressed={treeOn}
                    className={treeOn ? "active" : undefined}
                    onClick={() => setNavMode("tree")}
                    title={t("nav.treeTitle")}
                  >
                    {t("nav.tree")}
                  </button>
                  {offers.stars && (
                    <button
                      type="button"
                      aria-pressed={starsOn}
                      className={starsOn ? "active" : undefined}
                      onClick={() => setNavMode("stars")}
                      title={t("nav.starsTitle")}
                    >
                      {t("nav.stars")}
                    </button>
                  )}
                  {offers.taxonomy && (
                    <button
                      type="button"
                      aria-pressed={taxonomyOn}
                      className={taxonomyOn ? "active" : undefined}
                      onClick={() => setNavMode("taxonomy")}
                      title={t("taxonomy.navTitle")}
                    >
                      {t("taxonomy.nav")}
                    </button>
                  )}
                </div>
              )}
              <div className="paths-toolbar-actions">
                {treeOn && (
                  <button
                    type="button"
                    className="paths-find-toggle"
                    aria-pressed={findOpen}
                    aria-controls="paths-find"
                    aria-keyshortcuts="/"
                    onClick={() => (findOpen ? closeFind() : openFind())}
                    title={t("find.toggleTitle")}
                    aria-label={t("find.toggleLabel")}
                  >
                    <PaneIcon kind="search" />
                  </button>
                )}
                {treeOn && <CreateMenu dir={currentDirLabel} onNewFolder={newFolder} onNewDocument={newDocument} />}
                <button type="button" onClick={() => void refresh()} title={t("tree.reload")} aria-label={t("tree.reload")}>
                  ↻
                </button>
                {!starsOn && (
                  <CollapseButton
                    label={taxonomyOn ? t("taxonomy.label") : t("tree.pathTree")}
                    side="left"
                    shortcut="["
                    onClick={() => setTreeHidden(true)}
                  />
                )}
              </div>
            </div>
            {findOpen && treeOn && (
              <div className="paths-find" id="paths-find" role="search">
                <div className="paths-find-mode" role="group" aria-label={t("find.modeLabel")}>
                  {(["search", "filter"] as const).map((m) => (
                    <button
                      key={m}
                      type="button"
                      aria-pressed={findMode === m}
                      className={findMode === m ? "active" : undefined}
                      onClick={() => {
                        setFindMode(m);
                        setHitAt(0);
                      }}
                    >
                      {t(m === "search" ? "find.mode.search" : "find.mode.filter")}
                    </button>
                  ))}
                </div>
                <input
                  ref={findInput}
                  className="paths-find-input"
                  type="search"
                  value={findMode === "search" ? query : filter.name}
                  placeholder={findMode === "search" ? t("find.searchPlaceholder") : t("find.namePlaceholder")}
                  aria-label={findMode === "search" ? t("find.searchLabel") : t("find.nameLabel")}
                  aria-describedby="paths-find-note"
                  onChange={(e) => {
                    const v = e.target.value;
                    if (findMode === "search") {
                      setQuery(v);
                      setHitAt(0);
                    } else setFilter((f) => ({ ...f, name: v }));
                  }}
                  onKeyDown={(e) => {
                    if (e.key === "Escape") {
                      e.preventDefault();
                      closeFind();
                    } else if (e.key === "Enter" && findMode === "search") {
                      e.preventDefault();
                      step(e.shiftKey ? -1 : 1);
                    }
                  }}
                />
                {findMode === "filter" && (
                  <>
                    {/* Free text with suggestions: any type or status can be
                        typed (the runtime filters by it), and what the trees
                        have shown is offered. Debounced with the name. */}
                    <input
                      className="paths-find-field"
                      type="search"
                      value={filter.type}
                      placeholder={t("find.typePlaceholder")}
                      aria-label={t("find.typeLabel")}
                      list={`${listId}-types`}
                      autoComplete="off"
                      spellCheck={false}
                      onChange={(e) => setFilter((f) => ({ ...f, type: e.target.value }))}
                      onKeyDown={(e) => {
                        if (e.key === "Escape") {
                          e.preventDefault();
                          closeFind();
                        }
                      }}
                    />
                    <datalist id={`${listId}-types`}>
                      {choices.types.map((t) => (
                        <option key={t} value={t} />
                      ))}
                    </datalist>
                    <input
                      className="paths-find-field"
                      type="search"
                      value={filter.status}
                      placeholder={t("find.statusPlaceholder")}
                      aria-label={t("find.statusLabel")}
                      list={`${listId}-statuses`}
                      autoComplete="off"
                      spellCheck={false}
                      onChange={(e) => setFilter((f) => ({ ...f, status: e.target.value }))}
                      onKeyDown={(e) => {
                        if (e.key === "Escape") {
                          e.preventDefault();
                          closeFind();
                        }
                      }}
                    />
                    <datalist id={`${listId}-statuses`}>
                      {choices.statuses.map((t) => (
                        <option key={t} value={t} />
                      ))}
                    </datalist>
                  </>
                )}
                <span className="paths-find-note" id="paths-find-note" role="status">
                  {findMode === "search" && query.trim() !== "" && (
                    <span className="paths-find-count">
                      {hits.length === 0
                        ? t("find.noMatch")
                        : t("find.position", { at: Math.min(hitAt, hits.length - 1) + 1, total: hits.length })}
                    </span>
                  )}
                  {/* An empty filter filters nothing, and whether the runtime
                      would filter the whole tree is only known once it has
                      answered one, so the line waits for a filter. */}
                  {(findMode === "search" || filtering) && t(coverageNote.key, coverageNote.vars)}
                  {typeWidened > 0 && ` · ${t("find.typeWidened", { type: filter.type, count: typeWidened })}`}
                </span>
                <button type="button" className="paths-find-close" onClick={closeFind} aria-label={t("find.close")}>
                  <PaneIcon kind="close" />
                </button>
              </div>
            )}
            {(err || rootErr) && <div className="paths-err">{err || rootErr}</div>}
            {starsOn && renderNavigator ? (
              <div className="paths-navigator">{renderNavigator(navigatorCtx)}</div>
            ) : taxonomyOn ? (
              <div className="paths-navigator">
                <TaxonomyNavigator
                  browse={browse}
                  selectedDocumentId={view?.documentId}
                  reloadToken={navReload}
                  onOpen={openFromTaxonomy}
                />
              </div>
            ) : (
              <div className="paths-tree-box" ref={treeBox}>
                <PathTree
                  tree={serverTree ? ftree : filtered ? filtered.tree : tree}
                  root={serverTree ? froot : dirs.get("")}
                  expanded={
                    serverTree ? filterOpen : filtered ? new Set([...expanded, ...filtered.open]) : expanded
                  }
                  onToggle={serverTree ? toggleFiltered : toggle}
                  filtered={serverTree}
                  onLoadMore={loadMore}
                  onRetry={retry}
                  selectedPath={selectedPath}
                  onSelect={pick}
                  summaries={summaries}
                  searchHits={searching ? hitSet : undefined}
                  searchCurrent={current?.fullPath}
                />
              </div>
            )}
          </div>
          <div className="right">
            {view ? (
              <div className="paths-doc">
                <DocTrail trail={trail} onJump={jumpToCrumb} />
                {/* Keyed on the trail depth: every step along the trail changes it,
                    so the viewer remounts and lands on that step's chunk. A plain
                    tree selection (depth 0) keeps the viewer mounted, as before. */}
                <DocumentViewerBody
                  key={trail.length}
                  documentId={view.documentId}
                  scope={scope}
                  titleHint={view.title}
                  browse={browse}
                  principal={principal}
                  renderAssistant={renderAssistant}
                  initialChunkId={view.chunkId ?? focusForView?.chunkId}
                  onOpenDocument={openDocument}
                  onTitle={onDocTitle}
                  onChunkSelect={(chunkId) => setLiveChunk({ documentId: view.documentId, chunkId })}
                  focusChunk={focusForView}
                  onRegenerateAnnotation={onRegenerateAnnotation}
                  canEditAnnotations={canEditAnnotations}
                  onAnnotationChanged={() => void refresh()}
                  pathLabel={
                    view.path ? (
                      <Breadcrumb path={view.path} onFolder={revealFolder} cardFor={crumbCard} />
                    ) : (
                      <span
                        className="paths-doc-path paths-doc-unfiled"
                        title={t("data.notInTreeTitle")}
                      >
                        <em>{t("data.notInTree")}</em>
                      </span>
                    )
                  }
                  documentActions={
                    viewIsSelected
                      ? {
                          rename: renameSelected,
                          transfer: canTransfer ? transferSelected : undefined,
                          delete: deleteSelected,
                        }
                      : undefined
                  }
                />
              </div>
            ) : selected ? (
              <div className="paths-detail">
                <h2>
                  <span className="paths-detail-kind">{kindLabel(selected.kind)}</span>
                  <code>{selected.fullPath}</code>
                </h2>
                {/* A folder's content is its card (RFC GZ): its _annotation's
                    brief, read from the tree, never a row of its own. */}
                {folderCard && (
                  <div className="paths-detail-card">
                    <CardBody info={{ ...folderCard, path: undefined }} />
                  </div>
                )}
                <dl className="paths-detail-meta">
                  <dt>{t("data.scope")}</dt>
                  <dd>{t(`scope.${scope}`)}</dd>
                  {storedLabel && (
                    <>
                      <dt>{t("data.stored")}</dt>
                      <dd>{storedLabel}</dd>
                    </>
                  )}
                </dl>
                {mutable ? (
                  <div className="paths-detail-actions">
                    <button type="button" onClick={renameSelected}>
                      {t("data.rename")}
                    </button>
                    {canTransfer && (
                      <button type="button" onClick={transferSelected} title={t("data.transferTitle")}>
                        {t("data.transfer")}
                      </button>
                    )}
                    {selectedAnnotation && (
                      <button
                        type="button"
                        onClick={() => setSelected(selectedAnnotation.fullPath)}
                        title={t("data.editAnnotationTitle")}
                      >
                        {t("data.editAnnotation")}
                      </button>
                    )}
                    <button type="button" className="danger" onClick={deleteSelected}>
                      {t("data.delete")}
                    </button>
                  </div>
                ) : (
                  <p className="paths-readonly">
                    {t("data.readOnly", { kind: kindLabel(selected.kind) })}
                  </p>
                )}
              </div>
            ) : (
              <div className="empty">
                <p>{t("data.selectHint")}</p>
              </div>
            )}
          </div>
        </Splitter>
      </div>
      {modal && <PromptModal state={modal} onClose={() => setModal(null)} />}
      {transfer && (
        <TransferModal
          data={data}
          scope={scope}
          browse={browse}
          documentId={transfer.documentId}
          underPath={transfer.underPath}
          fromPath={transfer.fromPath}
          onClose={() => setTransfer(null)}
          onDone={transferDone}
        />
      )}
    </>
  );
}

// PromptModal is a minimal create/rename/confirm dialog reusing the shared
// .modal-* anchors. Zero fields + a message renders a confirm; submit errors
// (incl. tool refusals surfaced by the data layer) show inline.
function PromptModal({ state, onClose }: { state: ModalState; onClose: () => void }) {
  const [vals, setVals] = useState<Record<string, string>>(() =>
    Object.fromEntries(state.fields.map((f) => [f.key, f.value ?? ""])),
  );
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const t = useExT();

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setErr(null);
    try {
      await state.onSubmit(vals);
      onClose();
    } catch (ex) {
      setErr(ex instanceof Error ? ex.message : String(ex));
      setBusy(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={onClose}>
      <form className="modal" onClick={(e) => e.stopPropagation()} onSubmit={submit}>
        {/* RFC BN P1: Save/Cancel pinned to the top for consistency with the chunk editor. */}
        <div className="modal-header sticky-top">
          <h3>{state.title}</h3>
          <div className="modal-buttons modal-buttons-top">
            <button type="button" onClick={onClose} disabled={busy}>
              {t("data.cancel")}
            </button>
            <button type="submit" className={state.danger ? "danger" : "primary"} disabled={busy}>
              {busy ? t("data.working") : state.submitLabel}
            </button>
          </div>
        </div>
        {state.message && <p className="modal-context">{state.message}</p>}
        {state.fields.map((f, i) => (
          <label key={f.key} className="path-field">
            <span>{f.label}</span>
            <input
              className="path-modal-input"
              value={vals[f.key]}
              placeholder={f.placeholder}
              autoFocus={i === 0}
              onChange={(e) => setVals((v) => ({ ...v, [f.key]: e.target.value }))}
            />
          </label>
        ))}
        {err && <div className="modal-err">{err}</div>}
      </form>
    </div>
  );
}
