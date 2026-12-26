import { Fragment, useCallback, useEffect, useMemo, useState } from "react";
import { useNavigate, useLocation } from "react-router-dom";
import {
  getOutboundWebhookDef,
  listA2AAgentDefNames,
  listA2AServerCardDefNames,
  listDocumentSourceDefNames,
  listMemoryBackendDefNames,
  listOutboundWebhookNames,
  listWebhookDefNames,
  retireDef,
  type DefRow,
  type OutboundLevel,
  type OutboundWebhookDefRow,
  type Principal,
} from "../api";
import IntegrationEditModal, { type ModalMode } from "../components/IntegrationEditModal";
import { usePrincipal } from "../components/Layout";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { FamilyOverview, IntegrationDetail } from "./integrations/IntegrationDetail";
import OutboundWebhookEditModal from "./integrations/OutboundWebhookEditModal";
import { OutboundDetail, OutboundOverview, type OutboundEntry } from "./integrations/OutboundWebhooks";
import { useIntegrationsT } from "../i18n/integrations";
import { FAMILIES, familyFromPath, matchesName, toEntries, type FamilyKey, type IntegrationEntry } from "./integrations/model";

// canDeclareTrust mirrors the server's operator plane: an admin, the legacy
// token, open mode, or a tenant operator (substrate:tenant) in its own tenant.
// Only they may author a document source declared trust: asserted.
export function canDeclareTrust(p: Principal | null | undefined): boolean {
  if (!p) return false;
  return p.is_admin || p.legacy || !!p.open_mode || p.scopes.includes("substrate:tenant");
}

// IntegrationsView (/integrations) — the substrate families that connect loomcycle
// to the outside world (inbound webhooks, A2A server cards and peers, memory
// backends, document sources) as one two-pane console, like the Documents, Memory,
// Ontology, Review, Schedules and Channels pages: every family a section of one
// list on the left, the selected integration on the right with its definition and
// versions. /integrations/<family> opens on that family's section.

const REFRESH_MS = 10_000;

// The outbound webhooks (RFC HX) are a section of the list beside the inbound
// ones, not a sixth family: they are owned at a level (the tenant's or one
// user's), have their own tool, and their pane tests and lists deliveries.
const OUTBOUND = "outbound";
type SectionKey = FamilyKey | typeof OUTBOUND;

type Selection = { family: SectionKey; key?: string } | null;

function sectionFromPath(pathname: string): SectionKey | undefined {
  if (/\/integrations\/outbound(?:[/?#]|$)/.test(pathname)) return OUTBOUND;
  return familyFromPath(pathname);
}

export default function IntegrationsView() {
  const t = useIntegrationsT();
  const principal = usePrincipal();
  const navigate = useNavigate();
  const loc = useLocation();
  const [byFamily, setByFamily] = useState<Record<FamilyKey, IntegrationEntry[]>>({
    webhooks: [],
    "a2a-server-cards": [],
    "a2a-agents": [],
    "memory-backends": [],
    "document-sources": [],
  });
  const [loaded, setLoaded] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [refreshKey, setRefreshKey] = useState(0);
  const refreshNow = useCallback(() => setRefreshKey((k) => k + 1), []);
  const [filter, setFilter] = useState("");
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.integrations.collapsed.tree");
  const [closed, setClosed] = useState<ReadonlySet<SectionKey>>(new Set());
  const [selection, setSelection] = useState<Selection>(() => {
    const f = sectionFromPath(loc.pathname);
    return f ? { family: f } : null;
  });
  const [modal, setModal] = useState<{ family: FamilyKey; mode: ModalMode; forkSource?: DefRow } | null>(null);
  const [outLevel, setOutLevel] = useState<OutboundLevel>({ level: "tenant" });
  const [outEntries, setOutEntries] = useState<OutboundEntry[]>([]);
  const [outErr, setOutErr] = useState<string | null>(null);
  const [outModal, setOutModal] = useState<{ mode: "create" | "fork"; source?: OutboundWebhookDefRow } | null>(null);

  // The outbound webhooks at the level shown, each with its active version read
  // whole for the table. Apart from the families' fetch: a caller who may not
  // list them (or a server without them) still sees the rest of the page.
  useEffect(() => {
    let cancelled = false;
    const fetchOutbound = async () => {
      try {
        const names = await listOutboundWebhookNames(outLevel);
        const entries = await Promise.all(
          names.map(async (n): Promise<OutboundEntry> => {
            if (!n.active_def_id) return n;
            try {
              return { ...n, active: await getOutboundWebhookDef(n.active_def_id) };
            } catch {
              return n;
            }
          }),
        );
        if (cancelled) return;
        setOutEntries(entries.sort((a, b) => a.name.localeCompare(b.name)));
        setOutErr(null);
      } catch (e) {
        if (cancelled) return;
        setOutEntries([]);
        setOutErr(e instanceof Error ? e.message : String(e));
      }
    };
    void fetchOutbound();
    const t = setInterval(fetchOutbound, REFRESH_MS);
    return () => {
      cancelled = true;
      clearInterval(t);
    };
  }, [refreshKey, outLevel]);

  useEffect(() => {
    let cancelled = false;
    const fetchAll = async () => {
      try {
        const [wh, sc, ag, mb, ds] = await Promise.all([
          listWebhookDefNames(),
          listA2AServerCardDefNames(),
          listA2AAgentDefNames(),
          listMemoryBackendDefNames(),
          listDocumentSourceDefNames(),
        ]);
        if (cancelled) return;
        setByFamily({
          webhooks: toEntries("webhooks", wh.names),
          "a2a-server-cards": toEntries("a2a-server-cards", sc.names),
          "a2a-agents": toEntries("a2a-agents", ag.names),
          "memory-backends": toEntries("memory-backends", mb.names),
          "document-sources": toEntries("document-sources", ds.names),
        });
        setErr(null);
        setLoaded(true);
      } catch (e) {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      }
    };
    void fetchAll();
    const t = setInterval(fetchAll, REFRESH_MS);
    return () => {
      cancelled = true;
      clearInterval(t);
    };
  }, [refreshKey]);

  // The address follows the selected family, so a link or a reload opens it again.
  const select = (s: Selection) => {
    setSelection(s);
    const path = s ? `/integrations/${s.family}` : "/integrations";
    if (loc.pathname !== path) navigate(path, { replace: true });
  };

  const all = useMemo(() => FAMILIES.flatMap((f) => byFamily[f.key]), [byFamily]);
  const selectedEntry = selection?.key && selection.family !== OUTBOUND ? all.find((e) => e.key === selection.key) : undefined;
  const selectedOutbound = selection?.family === OUTBOUND && selection.key ? outEntries.find((e) => e.name === selection.key) : undefined;
  const shownOutbound = outEntries.filter((e) => e.name.toLowerCase().includes(filter.trim().toLowerCase()));
  // A tenant column only matters when the list holds more than one tenant.
  const showTenant = useMemo(() => new Set(all.map((e) => e.tenant_id ?? "")).size > 1, [all]);
  const filtering = filter.trim() !== "";

  const toggle = (k: SectionKey) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(k)) n.delete(k);
      else n.add(k);
      return n;
    });

  const handleRetire = async (family: FamilyKey, row: DefRow) => {
    if (!window.confirm(t("integrations.confirmRetire", { name: row.name, version: String(row.version) }))) return;
    const sub = FAMILIES.find((f) => f.key === family)!.substrate;
    try {
      await retireDef(sub, row.def_id);
      refreshNow();
    } catch (e) {
      setErr(t("integrations.retireFailed", { error: e instanceof Error ? e.message : String(e) }));
    }
  };

  const outboundTotal = outEntries.length;
  const outboundSelected = selection?.family === OUTBOUND && !selection.key;
  const outboundLabel = t("integrations.family.outbound");
  const outboundSection =
    filtering && shownOutbound.length === 0 ? null : (
      <TreeItem
        key={OUTBOUND}
        depth={0}
        className={`onto-section${outboundTotal === 0 ? " console-section-empty" : ""}`}
        expandable={outboundTotal > 0}
        expanded={filtering || !closed.has(OUTBOUND)}
        onToggle={() => toggle(OUTBOUND)}
        selected={outboundSelected}
        onSelect={() => select({ family: OUTBOUND })}
        tabbable={outboundSelected}
        name={outboundLabel}
        title={t("integrations.family.outbound.about")}
        count={
          <span className="etree-count" aria-label={t("integrations.familyCount", { count: outboundTotal, family: outboundLabel })}>
            {outboundTotal}
          </span>
        }
      >
        {shownOutbound.map((e) => (
          <TreeItem
            key={`${OUTBOUND}:${e.name}`}
            depth={1}
            expandable={false}
            expanded={false}
            onToggle={() => {}}
            selected={selection?.family === OUTBOUND && selection.key === e.name}
            onSelect={() => select({ family: OUTBOUND, key: e.name })}
            tabbable={selection?.family === OUTBOUND && selection.key === e.name}
            name={e.name}
            title={
              e.active_def_id
                ? t("integrations.rowTitleActive", { name: e.name, count: e.version_count, latest: String(e.latest_version) })
                : t("integrations.rowTitleNoActive", { name: e.name, count: e.version_count })
            }
            marks={
              <span className="etree-marks">
                {!e.active_def_id && <span className="console-mark console-mark-warn">{t("integrations.noActive")}</span>}
              </span>
            }
            count={
              <span className="etree-count" aria-label={t("integrations.versionCount", { count: e.version_count })}>
                {`v${e.latest_version}`}
              </span>
            }
          />
        ))}
      </TreeItem>
    );

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {t("integrations.count", { count: all.length + outEntries.length })}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={refreshNow}
            title={t("integrations.reload")}
            aria-label={t("integrations.reload")}
          >
            ↻
          </button>
          <CollapseButton label={t("integrations.listLabel")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("integrations.filterPlaceholder")}
          aria-label={t("integrations.filterLabel")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("integrations.title")} onKeyDown={treeKeyDown}>
          {FAMILIES.map((f) => {
            const rows = byFamily[f.key].filter((e) => matchesName(e, filter));
            const outbound = f.key === "webhooks" ? outboundSection : null;
            if (filtering && rows.length === 0) return outbound;
            const total = byFamily[f.key].length;
            const sectionSelected = selection?.family === f.key && !selection.key;
            const label = t(`integrations.family.${f.key}`);
            return (
              <Fragment key={f.key}>
                <TreeItem
                  depth={0}
                  className={`onto-section${total === 0 ? " console-section-empty" : ""}`}
                  expandable={total > 0}
                  expanded={filtering || !closed.has(f.key)}
                  onToggle={() => toggle(f.key)}
                  selected={sectionSelected}
                  onSelect={() => select({ family: f.key })}
                  tabbable={sectionSelected || (!selection && f.key === "webhooks")}
                  name={label}
                  title={t(`integrations.family.${f.key}.about`)}
                  count={
                    <span className="etree-count" aria-label={t("integrations.familyCount", { count: total, family: label })}>
                      {total}
                    </span>
                  }
                >
                  {rows.map((e) => (
                    <TreeItem
                      key={e.key}
                      depth={1}
                      expandable={false}
                      expanded={false}
                      onToggle={() => {}}
                      selected={selection?.key === e.key}
                      onSelect={() => select({ family: f.key, key: e.key })}
                      tabbable={selection?.key === e.key}
                      name={e.name}
                      title={
                        e.active_def_id
                          ? t("integrations.rowTitleActive", { name: e.name, count: e.version_count, latest: String(e.latest_version) })
                          : t("integrations.rowTitleNoActive", { name: e.name, count: e.version_count })
                      }
                      marks={
                        <span className="etree-marks">
                          {showTenant && e.tenant_id && <span className="console-mark">{e.tenant_id}</span>}
                          {!e.active_def_id && <span className="console-mark console-mark-warn">{t("integrations.noActive")}</span>}
                        </span>
                      }
                      count={
                        <span className="etree-count" aria-label={t("integrations.versionCount", { count: e.version_count })}>
                          {/* A version mark, the same in every language. */}
                          {`v${e.latest_version}`}
                        </span>
                      }
                    />
                  ))}
                </TreeItem>
                {outbound}
              </Fragment>
            );
          })}
        </ul>
        {filtering && shownOutbound.length === 0 && FAMILIES.every((f) => !byFamily[f.key].some((e) => matchesName(e, filter))) && (
          <p className="console-tree-note" role="status">
            {t("integrations.noMatch")}
          </p>
        )}
      </div>
    </div>
  );

  const selectedFamily = selection && selection.family !== OUTBOUND ? FAMILIES.find((f) => f.key === selection.family)! : undefined;
  let detail;
  if (selection?.family === OUTBOUND) {
    detail = selectedOutbound ? (
      <OutboundDetail
        key={selectedOutbound.name}
        level={outLevel}
        entry={selectedOutbound}
        onSelectSection={() => select({ family: OUTBOUND })}
        onNewVersion={(from) => setOutModal({ mode: "fork", source: from })}
        onChanged={refreshNow}
      />
    ) : (
      <OutboundOverview
        level={outLevel}
        onLevel={(l) => {
          setOutLevel(l);
          select({ family: OUTBOUND });
        }}
        entries={outEntries}
        err={outErr}
        onCreate={() => setOutModal({ mode: "create" })}
        onOpen={(name) => select({ family: OUTBOUND, key: name })}
      />
    );
  } else if (selectedEntry) {
    detail = (
      <IntegrationDetail
        key={selectedEntry.key}
        entry={selectedEntry}
        showTenant={showTenant}
        onSelectFamily={() => select({ family: selectedEntry.family })}
        onEdit={(row) => setModal({ family: selectedEntry.family, mode: "fork", forkSource: row })}
        onRetire={(row) => void handleRetire(selectedEntry.family, row)}
      />
    );
  } else if (selectedFamily) {
    detail = (
      <FamilyOverview
        family={selectedFamily}
        count={byFamily[selectedFamily.key].length}
        onCreate={() => setModal({ family: selectedFamily.key, mode: "create" })}
      />
    );
  } else {
    detail = (
      <div className="console-detail">
        <DetailHeader crumbs={[{ label: t("integrations.title") }]} />
        <div className="console-detail-body">
          <p className="settings-help">{t("integrations.intro")}</p>
          {loaded && (
            <ul className="integ-overview">
              {FAMILIES.map((f) => (
                <Fragment key={f.key}>
                  <li>
                    <button type="button" className="console-btn" onClick={() => select({ family: f.key })}>
                      {t(`integrations.family.${f.key}`)} {byFamily[f.key].length}
                    </button>
                    <span className="settings-help">{t(`integrations.family.${f.key}.about`)}</span>
                  </li>
                  {f.key === "webhooks" && (
                    <li>
                      <button type="button" className="console-btn" onClick={() => select({ family: OUTBOUND })}>
                        {t("integrations.family.outbound")} {outEntries.length}
                      </button>
                      <span className="settings-help">{t("integrations.family.outbound.about")}</span>
                    </li>
                  )}
                </Fragment>
              ))}
            </ul>
          )}
        </div>
      </div>
    );
  }

  const modalFamily = modal ? FAMILIES.find((f) => f.key === modal.family)! : undefined;
  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("integrations.title")}</h2>
      </div>
      {err && <div className="settings-error">{t("integrations.loadFailed", { error: err })}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={380}
        storageKey="loomcycle.split.integrations"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("integrations.listLabel")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
      {modal && modalFamily && (
        <IntegrationEditModal
          kind={modalFamily.kind}
          mode={modal.mode}
          forkSource={modal.forkSource}
          existingNames={byFamily[modal.family].map((e) => e.name)}
          canDeclareTrust={canDeclareTrust(principal)}
          onClose={() => setModal(null)}
          onSaved={() => {
            setModal(null);
            refreshNow();
          }}
        />
      )}
      {outModal && (
        <OutboundWebhookEditModal
          level={outLevel}
          mode={outModal.mode}
          source={outModal.source}
          onClose={() => setOutModal(null)}
          onSaved={(row) => {
            setOutModal(null);
            refreshNow();
            select({ family: OUTBOUND, key: row.name });
          }}
        />
      )}
    </div>
  );
}
