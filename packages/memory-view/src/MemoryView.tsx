import { useState, type ReactNode } from "react";
import { LocaleScope } from "@loomcycle/i18n";
import {
  MemoryViewRoot,
  useResolvedDataLayer,
  type MemoryDataSource,
  type MemoryViewLocale,
} from "./components/MemoryViewRoot";
import { useMvT } from "./i18n/text";
import MemoryConsole, { type EntriesTarget } from "./components/MemoryConsole";
import FactViewer from "./components/FactViewer";
import SearchPanel from "./components/SearchPanel";
import ChangeFeedPanel from "./components/ChangeFeedPanel";

// MemoryView is the standalone, self-styling root for the Memory view. It hosts
// three tabs over one injected data layer:
//   - Entries : the k/v Vector Memory console (scope/scope_id/key browser + editor).
//   - Facts   : the entity-tier fact browser (bi-temporal, supersession chain).
//   - Search  : off-run unified semantic search across k/v + document chunks.
//   - Activity: a live tail of the value-free change feed — coordinates only.
// Mount it on its own page; it resolves its own data layer + wraps in the
// themeable `.loomcycle-memory-view` root. Styles ship separately:
// `import "@loomcycle/memory-view/styles.css"`.
export type MemoryTab = "entries" | "facts" | "search" | "activity";

export interface MemoryViewProps extends MemoryDataSource, MemoryViewLocale {
  /** Theming. Set → the root carries data-theme; omit → inherit an ancestor's
   *  data-theme (dark is the default palette). */
  theme?: "light" | "dark";
  /** Initial tab. Default "entries" — the landing view is unchanged from P4a. */
  defaultTab?: MemoryTab;
  /** Offer a "run consolidation" affordance on the facts tab, calling this with the
   *  scope_id in view.
   *
   *  A CALLBACK RATHER THAN A URL, because starting a pass is the host's business: in
   *  the loomcycle console it stages a run at /run, a route an embedder of this package
   *  does not have. Omitting it hides the affordance entirely rather than rendering a
   *  link to nowhere. */
  onRunConsolidation?: (scopeId: string) => void;
  /** Offer "open in Documents" on a search hit that is a document chunk, calling
   *  this with the chunk's document, the chunk, and the scope it was found in.
   *  A callback for the same reason as onRunConsolidation: the route is the host's.
   *  Omitting it hides the action. */
  onOpenDocument?: (documentId: string, chunkId: string, scope: string) => void;
}

export default function MemoryView(props: MemoryViewProps) {
  const { theme, defaultTab, onRunConsolidation, onOpenDocument, locale, catalogs, overrides } = props;
  const resolved = useResolvedDataLayer(props);
  return (
    <LocaleScope locale={locale} catalogs={catalogs} overrides={overrides}>
      <MemoryViewRoot theme={theme} lang={locale} dataLayer={resolved}>
        <MemoryTabs
          defaultTab={defaultTab ?? "entries"}
          onRunConsolidation={onRunConsolidation}
          onOpenDocument={onOpenDocument}
        />
      </MemoryViewRoot>
    </LocaleScope>
  );
}

// MemoryTabs renders the tab bar + the active panel. It lives INSIDE
// <MemoryViewRoot> so every panel reads the same injected data layer via
// useMemoryData(). The Facts/Search panels default to scope "user"; the console
// owns its own scope selection internally. The panels are independent browse
// surfaces, not a shared selection — the one thing passed between them is an
// "open in Entries" key, which selects it once.
function MemoryTabs({
  defaultTab,
  onRunConsolidation,
  onOpenDocument,
}: {
  defaultTab: MemoryTab;
  onRunConsolidation?: (scopeId: string) => void;
  onOpenDocument?: (documentId: string, chunkId: string, scope: string) => void;
}) {
  const t = useMvT();
  const [tab, setTab] = useState<MemoryTab>(defaultTab);
  // "Open in Entries" from Search or Activity: switch tabs and hand the console
  // the key. `n` remounts the console so a second open of the same key applies.
  const [target, setTarget] = useState<{ t: EntriesTarget; n: number } | null>(null);
  const openInEntries = (scope: string, scopeId: string, key: string, gone = false) => {
    setTarget((p) => ({ t: { scope, scopeId, key, gone }, n: (p?.n ?? 0) + 1 }));
    setTab("entries");
  };
  // A tab picked by hand starts clean; a stale target would reselect its key.
  const pickTab = (t: MemoryTab) => {
    setTarget(null);
    setTab(t);
  };
  return (
    <>
      <div className="memory-view-tabs" role="tablist">
        <TabButton tab="entries" active={tab} onSelect={pickTab}>
          {t("tabs.entries")}
        </TabButton>
        <TabButton tab="facts" active={tab} onSelect={pickTab}>
          {t("tabs.facts")}
        </TabButton>
        <TabButton tab="search" active={tab} onSelect={pickTab}>
          {t("tabs.search")}
        </TabButton>
        <TabButton tab="activity" active={tab} onSelect={pickTab}>
          {t("tabs.activity")}
        </TabButton>
      </div>
      <div className="memory-view-tabpanel">
        {tab === "entries" && <MemoryConsole key={target?.n ?? 0} target={target?.t} />}
        {tab === "facts" && <FactViewer onRunConsolidation={onRunConsolidation} />}
        {tab === "search" && <SearchPanel onSelectEntry={openInEntries} onOpenDocument={onOpenDocument} />}
        {tab === "activity" && <ChangeFeedPanel onSelectEntry={openInEntries} />}
      </div>
    </>
  );
}

function TabButton({
  tab,
  active,
  onSelect,
  children,
}: {
  tab: MemoryTab;
  active: MemoryTab;
  onSelect: (t: MemoryTab) => void;
  children: ReactNode;
}) {
  return (
    <button
      type="button"
      role="tab"
      aria-selected={active === tab}
      className={active === tab ? "on" : ""}
      onClick={() => onSelect(tab)}
    >
      {children}
    </button>
  );
}
