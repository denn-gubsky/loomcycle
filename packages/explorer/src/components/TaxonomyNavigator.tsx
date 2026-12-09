import { useCallback, useEffect, useRef, useState } from "react";
import type { BrowseScope } from "../types";
import { useExplorerData } from "../lib/dataLayer";
import { RequestError } from "../lib/createClient";
import {
  UNPLACED,
  appendPage,
  normalizePage,
  type SchemeTreeConcept,
  type SchemeTreeDocument,
  type SchemeTreePage,
  type TaxonomySchemes,
} from "../lib/taxonomy";
import { useExT } from "../i18n/text";
import { TreeIcon, TreeItem, treeKeyDown } from "./TreeRow";

// TaxonomyNavigator is the explorer's `taxonomy` view (RFC HU): the tenant
// ontology's concept schemes as trees, each concept with the number of
// documents in its subtree, and the documents placed directly on the chosen
// concept. Each level is read when it is opened; a document opens in the
// explorer's own viewer through onOpen.

// Where the chosen scheme is remembered, beside the navigator choice.
const SCHEME_KEY = "loomcycle.explorer.taxonomy.scheme";
// The top level of a scheme in the listings below.
const TOP = "";

interface Listing {
  page?: SchemeTreePage;
  loading: boolean;
  error?: unknown;
}

export interface TaxonomyNavigatorProps {
  browse?: BrowseScope;
  /** The document on screen, marked in the list. */
  selectedDocumentId?: string;
  /** Bumps on the explorer's reload: everything is read again. */
  reloadToken: number;
  onOpen: (doc: SchemeTreeDocument) => void;
}

function readScheme(): string {
  try {
    return globalThis.localStorage?.getItem(SCHEME_KEY) ?? "";
  } catch {
    return "";
  }
}

function writeScheme(name: string) {
  try {
    globalThis.localStorage?.setItem(SCHEME_KEY, name);
  } catch {
    // Blocked storage: the choice lasts for this page only.
  }
}

export default function TaxonomyNavigator({ browse, selectedDocumentId, reloadToken, onOpen }: TaxonomyNavigatorProps) {
  const data = useExplorerData();
  const t = useExT();

  const [schemes, setSchemes] = useState<{ value?: TaxonomySchemes; error?: unknown }>({});
  const [scheme, setSchemeState] = useState<string>(readScheme);
  const [includeProposed, setIncludeProposed] = useState(false);
  const [listings, setListings] = useState<ReadonlyMap<string, Listing>>(() => new Map());
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(() => new Set());
  const [selected, setSelected] = useState<string | undefined>(undefined);

  // gen numbers each reset of the listings, so an answer to an earlier scheme,
  // filter or reload lands nowhere; asked holds the keys requested since.
  const gen = useRef(0);
  const asked = useRef<Set<string>>(new Set());

  const setScheme = useCallback((name: string) => {
    setSchemeState(name);
    writeScheme(name);
    setExpanded(new Set());
    setSelected(undefined);
  }, []);

  // The schemes the picker offers, read again on a reload.
  useEffect(() => {
    if (!data.ontologySchemes) return;
    let live = true;
    setSchemes({});
    data.ontologySchemes(browse).then(
      (value) => live && setSchemes({ value }),
      (error) => live && setSchemes({ error }),
    );
    return () => {
      live = false;
    };
  }, [data, browse, reloadToken]);

  // The scheme shown: the one chosen when it is still offered, else the first.
  const offered = schemes.value?.schemes ?? [];
  const current = offered.some((s) => s.name === scheme) ? scheme : offered[0]?.name ?? "";

  // Every listing is read again when what it depends on changes. What is open
  // and chosen stays, and is read again below.
  useEffect(() => {
    gen.current++;
    asked.current = new Set();
    setListings(new Map());
  }, [data, browse, current, includeProposed, reloadToken]);

  const load = useCallback(
    (key: string, after?: string) => {
      if (!current || !data.ontologySchemeTree) return;
      const g = gen.current;
      asked.current.add(key);
      setListings((m) => new Map(m).set(key, { ...m.get(key), loading: true, error: undefined }));
      data
        .ontologySchemeTree({ scheme: current, node: key || undefined, after, includeProposed }, browse)
        .then(
          (answer) => {
            if (g !== gen.current) return;
            const page = normalizePage(answer);
            setListings((m) => {
              const prev = m.get(key)?.page;
              return new Map(m).set(key, { loading: false, page: after && prev ? appendPage(prev, page) : page });
            });
          },
          (error) => {
            if (g !== gen.current) return;
            setListings((m) => new Map(m).set(key, { ...m.get(key), loading: false, error }));
          },
        );
    },
    [data, browse, current, includeProposed],
  );

  // The top level, each open concept and the chosen one are read once each.
  useEffect(() => {
    if (!current) return;
    for (const key of [TOP, ...expanded, ...(selected !== undefined ? [selected] : [])]) {
      if (!asked.current.has(key)) load(key);
    }
  }, [current, expanded, selected, listings, load]);

  const toggle = useCallback((key: string) => {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  }, []);

  const errorText = (e: unknown): string => {
    if (e instanceof RequestError) {
      if (e.code === "scheme_not_found") return t("taxonomy.err.schemeNotFound");
      if (e.code === "node_not_found") return t("taxonomy.err.nodeNotFound");
      if (e.status === 403) return t("taxonomy.err.forbidden");
      if (e.status === 503 || e.code === "ontology_unavailable") return t("taxonomy.err.unavailable");
    }
    return t("taxonomy.err.other", { error: e instanceof Error ? e.message : String(e) });
  };

  // A failed first page offers a retry; a failed following page keeps what is
  // shown, and its "load more" stays to ask again from the same cursor.
  const failed = (e: unknown, retryKey?: string) => (
    <div className="paths-taxonomy-err" role="alert">
      {errorText(e)}
      {retryKey !== undefined && (
        <>
          {" "}
          <button type="button" className="paths-taxonomy-retry" onClick={() => load(retryKey)}>
            {t("taxonomy.retry")}
          </button>
        </>
      )}
    </div>
  );

  const moreButton = (key: string, page: SchemeTreePage, shown: number) =>
    page.next_cursor ? (
      <button
        type="button"
        className="paths-taxonomy-more"
        disabled={listings.get(key)?.loading}
        onClick={() => load(key, page.next_cursor)}
      >
        {t("taxonomy.loadMore", { count: shown })}
      </button>
    ) : null;

  const count = (members: number, direct: number) => (
    <span className="etree-count" title={t("taxonomy.membersTitle", { members, direct })}>
      {members}
    </span>
  );

  // A concept and, when open, the level below it.
  const renderConcept = (c: SchemeTreeConcept, depth: number) => {
    const l = listings.get(c.chunk_id);
    const open = expanded.has(c.chunk_id);
    return (
      <TreeItem
        key={c.chunk_id}
        depth={depth}
        expandable={c.has_children}
        expanded={open}
        onToggle={() => toggle(c.chunk_id)}
        selected={selected === c.chunk_id}
        onSelect={() => setSelected(c.chunk_id)}
        tabbable={selected === c.chunk_id}
        icon={<TreeIcon kind="folder" />}
        name={c.name}
        title={c.tag}
        rowClassName={c.retired ? "paths-taxonomy-retired" : undefined}
        marks={
          c.retired ? (
            <span className="etree-marks">
              <span className="etree-mark etree-mark-type" title={t("taxonomy.retiredTitle")}>
                {t("taxonomy.retired")}
              </span>
            </span>
          ) : undefined
        }
        count={count(c.members, c.direct_members)}
      >
        {!l?.page && l?.error === undefined ? (
          <li className="paths-taxonomy-note">{t("taxonomy.loading")}</li>
        ) : l?.error !== undefined && !l.page ? (
          <li>{failed(l.error, c.chunk_id)}</li>
        ) : (
          <>
            {l!.page!.children.map((child) => renderConcept(child, depth + 1))}
            {l!.page!.next_cursor && <li>{moreButton(c.chunk_id, l!.page!, l!.page!.children.length)}</li>}
          </>
        )}
      </TreeItem>
    );
  };

  if (schemes.error !== undefined) {
    return <div className="paths-taxonomy">{failed(schemes.error)}</div>;
  }
  if (!schemes.value) {
    return <div className="paths-taxonomy"><div className="empty">{t("taxonomy.loading")}</div></div>;
  }
  if (!schemes.value.confirmed) {
    return <div className="paths-taxonomy"><div className="empty">{t("taxonomy.notConfirmed")}</div></div>;
  }
  if (offered.length === 0) {
    return <div className="paths-taxonomy"><div className="empty">{t("taxonomy.noSchemes")}</div></div>;
  }

  const top = listings.get(TOP);
  const topPage = top?.page;
  const chosen = selected !== undefined ? listings.get(selected) : undefined;
  const meaning = offered.find((s) => s.name === current)?.meaning;

  return (
    <div className="paths-taxonomy">
      <div className="paths-taxonomy-bar">
        <select
          className="paths-taxonomy-scheme"
          aria-label={t("taxonomy.scheme")}
          title={meaning}
          value={current}
          onChange={(e) => setScheme(e.target.value)}
        >
          {offered.map((s) => (
            <option key={s.name} value={s.name}>
              {s.name}
            </option>
          ))}
        </select>
        <label className="paths-taxonomy-proposed" title={t("taxonomy.showProposedTitle")}>
          <input
            type="checkbox"
            checked={includeProposed}
            onChange={(e) => setIncludeProposed(e.target.checked)}
          />
          {t("taxonomy.showProposed")}
        </label>
      </div>
      <div className="paths-taxonomy-tree">
        {top?.error !== undefined && !topPage ? (
          failed(top.error, TOP)
        ) : !topPage ? (
          <div className="empty">{t("taxonomy.loading")}</div>
        ) : (
          <>
            <ul className="etree" role="tree" aria-label={t("taxonomy.label")} onKeyDown={treeKeyDown}>
              <TreeItem
                depth={0}
                expandable={false}
                expanded={false}
                onToggle={() => {}}
                selected={selected === UNPLACED}
                onSelect={() => setSelected(UNPLACED)}
                tabbable={selected === undefined || selected === UNPLACED}
                icon={<TreeIcon kind="folder" />}
                name={<em>{t("taxonomy.unplaced")}</em>}
                title={t("taxonomy.unplacedTitle")}
                className="paths-taxonomy-unplaced"
                count={<span className="etree-count">{topPage.scheme.unplaced}</span>}
              />
              {topPage.children.map((c) => renderConcept(c, 0))}
            </ul>
            {topPage.children.length === 0 && <div className="empty">{t("taxonomy.emptyScheme")}</div>}
            {top?.error !== undefined && failed(top.error)}
            {moreButton(TOP, topPage, topPage.children.length)}
          </>
        )}
      </div>
      <section className="paths-taxonomy-docs" aria-label={t("taxonomy.documents")}>
        {selected === undefined ? (
          <p className="paths-taxonomy-note">{t("taxonomy.pickNode")}</p>
        ) : chosen?.error !== undefined && !chosen.page ? (
          failed(chosen.error, selected)
        ) : !chosen?.page ? (
          <p className="paths-taxonomy-note">{t("taxonomy.loading")}</p>
        ) : (
          <>
            <h3 className="paths-taxonomy-docs-head">
              <span className="paths-taxonomy-docs-name">
                {selected === UNPLACED ? t("taxonomy.unplaced") : chosen.page.node?.name ?? selected}
              </span>
              {selected === UNPLACED ? (
                <span className="paths-taxonomy-docs-counts">{chosen.page.scheme.unplaced}</span>
              ) : (
                chosen.page.node && (
                  <span className="paths-taxonomy-docs-counts">
                    {t("taxonomy.counts", {
                      direct: chosen.page.node.direct_members,
                      members: chosen.page.node.members,
                    })}
                  </span>
                )
              )}
            </h3>
            {chosen.page.documents.length === 0 ? (
              <p className="paths-taxonomy-note">
                {selected === UNPLACED ? t("taxonomy.noUnplaced") : t("taxonomy.noDocuments")}
              </p>
            ) : (
              <ul className="paths-taxonomy-doclist">
                {chosen.page.documents.map((d) => (
                  <DocumentRow
                    key={d.document_id}
                    doc={d}
                    current={d.document_id === selectedDocumentId}
                    onOpen={onOpen}
                  />
                ))}
              </ul>
            )}
            {chosen.error !== undefined && failed(chosen.error)}
            {moreButton(selected, chosen.page, chosen.page.documents.length)}
          </>
        )}
      </section>
    </div>
  );
}

function DocumentRow({
  doc,
  current,
  onOpen,
}: {
  doc: SchemeTreeDocument;
  current: boolean;
  onOpen: (doc: SchemeTreeDocument) => void;
}) {
  const t = useExT();
  const p = doc.placement;
  const proposed = p?.status === "proposed";
  const proposedTitle = !p
    ? ""
    : p.confidence !== undefined
      ? t("taxonomy.proposedConfidenceTitle", { method: p.method, confidence: Math.round(p.confidence * 100) })
      : t("taxonomy.proposedTitle", { method: p.method });
  return (
    <li>
      <button
        type="button"
        className={`paths-taxonomy-doc${current ? " current" : ""}${proposed ? " proposed" : ""}`}
        aria-current={current ? "true" : undefined}
        onClick={() => onOpen(doc)}
      >
        <span className="paths-taxonomy-doc-head">
          <TreeIcon kind="document" />
          <span className="paths-taxonomy-doc-title">{doc.title || doc.document_id}</span>
          {doc.type && <span className="etree-mark etree-mark-type">{doc.type}</span>}
          {proposed && (
            <span className="paths-taxonomy-doc-proposed" title={proposedTitle}>
              {t("taxonomy.proposed")}
            </span>
          )}
        </span>
        {doc.path && <code className="paths-taxonomy-doc-path">{doc.path}</code>}
        {doc.brief && <span className="paths-taxonomy-doc-brief">{doc.brief}</span>}
        {doc.also && doc.also.length > 0 && (
          <span className="paths-taxonomy-doc-also">
            {t("taxonomy.also")}{" "}
            {doc.also.map((tag) => (
              <code key={tag}>{tag}</code>
            ))}
          </span>
        )}
      </button>
    </li>
  );
}
