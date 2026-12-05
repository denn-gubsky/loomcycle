import type { ReviewStatement } from "../../api";
import { judgeOf, auditOf, type ReviewGroup } from "../../lib/review";
import { TreeItem, treeKeyDown } from "../../components/console/parts";
import { useFormat } from "@loomcycle/i18n";
import type { Formatters } from "@loomcycle/i18n/catalog";
import { useKnowledgeT, type KnowledgeT } from "../../i18n/knowledge";

// The Review page's left pane: the queue's groups as tree rows, each opening onto
// its proposals as one-line rows, or the proposals flat (the list view). A row
// carries no ruling: it is checked or focused here and ruled in the detail pane.

export interface RowsState {
  rows: ReviewStatement[];
  next?: string;
  loading: boolean;
  error?: string;
}

// matchesQuick is the toolbar's quick text field: a filter over the proposals
// already loaded, by their ends, kind, method and actor — the server filters are
// the form's.
export function matchesQuick(s: ReviewStatement, q: string): boolean {
  const t = q.trim().toLowerCase();
  if (!t) return true;
  return [s.from_title, s.from_id, s.to_title, s.to_id, s.kind, s.method, s.actor].some((v) =>
    (v ?? "").toLowerCase().includes(t),
  );
}

export function proposalText(s: ReviewStatement): string {
  return `${s.from_title || s.from_id} ${s.kind} ${s.to_title || s.to_id}`;
}

export interface ReviewTreeProps {
  view: "groups" | "list";
  groups: ReviewGroup[] | null;
  open: ReadonlySet<string>;
  groupRows: Record<string, RowsState>;
  listRows: RowsState;
  quick: string;
  focusId?: string;
  // The proposal the detail shows, and the group it shows: drawn as selected.
  shownProposal?: string;
  shownGroup?: string;
  checked: ReadonlySet<string>;
  onToggleGroup: (g: ReviewGroup) => void;
  onSelectGroup: (g: ReviewGroup) => void;
  onMoreGroup: (g: ReviewGroup) => void;
  onMoreList: () => void;
  onFocus: (id: string) => void;
  onToggleCheck: (id: string) => void;
}

export default function ReviewTree(props: ReviewTreeProps) {
  const { view, groups, open, groupRows, listRows, quick } = props;
  const t = useKnowledgeT();
  const fmt = useFormat();
  const noKind = t("knowledge.review.group.noKind");
  const noMethod = t("knowledge.review.group.noMethod");
  const notFiled = t("knowledge.review.group.notFiled");

  const rows = (list: ReviewStatement[], depth: number) =>
    list.filter((s) => matchesQuick(s, quick)).map((s) => <ProposalRow key={s.id} s={s} depth={depth} {...props} />);

  if (view === "list") {
    if (listRows.loading && listRows.rows.length === 0) return <p className="console-tree-note">{t("knowledge.review.tree.loading")}</p>;
    return (
      <>
        {listRows.error && <div className="settings-error">{listRows.error}</div>}
        {listRows.rows.length === 0 ? (
          <p className="review-empty">{t("knowledge.review.tree.empty")}</p>
        ) : (
          <ul className="etree" role="tree" aria-label={t("knowledge.review.tree.proposals")} onKeyDown={treeKeyDown}>
            {rows(listRows.rows, 0)}
            {listRows.next && (
              <li role="none" className="console-tree-note">
                <button type="button" className="review-more" onClick={props.onMoreList}>
                  {t("knowledge.review.tree.more")}
                </button>
              </li>
            )}
          </ul>
        )}
      </>
    );
  }

  if (groups === null) return <p className="console-tree-note">{t("knowledge.review.tree.counting")}</p>;
  if (groups.length === 0) return <p className="review-empty">{t("knowledge.review.tree.nothing")}</p>;
  return (
    <ul className="etree" role="tree" aria-label={t("knowledge.review.tree.groups")} onKeyDown={treeKeyDown}>
      {groups.map((g) => {
        const isOpen = open.has(g.key);
        const st = groupRows[g.key];
        return (
          <TreeItem
            key={g.key}
            depth={0}
            className="review-group-row"
            expandable
            expanded={isOpen}
            onToggle={() => props.onToggleGroup(g)}
            selected={props.shownGroup === g.key}
            onSelect={() => props.onSelectGroup(g)}
            tabbable={props.shownGroup === g.key}
            name={
              <>
                <code>{g.kind || noKind}</code> · {g.method || noMethod} · {g.fromPathPrefix || notFiled}
              </>
            }
            title={t("knowledge.review.group.title", {
              kind: g.kind,
              method: g.method || noMethod,
              path: g.fromPathPrefix || notFiled,
            })}
            marks={
              g.judgeVerdict ? (
                <span className="etree-marks">
                  <span
                    className={`review-judge ${g.judgeVerdict}`}
                    aria-label={t("knowledge.review.group.judge", { verdict: verdictWord(t, g.judgeVerdict) })}
                  >
                    {verdictWord(t, g.judgeVerdict)}
                  </span>
                </span>
              ) : undefined
            }
            count={
              <span className="etree-count" aria-label={t("knowledge.review.tree.groupCount", { count: g.count })}>
                {fmt.number(g.count)}
              </span>
            }
          >
            {!g.filter ? (
              <li role="none" className="console-tree-note">
                {t("knowledge.review.tree.noFilter")}
              </li>
            ) : !st || (st.loading && st.rows.length === 0) ? (
              <li role="none" className="console-tree-note">
                {t("knowledge.review.tree.loading")}
              </li>
            ) : (
              <>
                {st.error && (
                  <li role="none" className="console-tree-note settings-error">
                    {st.error}
                  </li>
                )}
                {st.rows.length === 0 && (
                  <li role="none" className="console-tree-note">
                    {t("knowledge.review.tree.empty")}
                  </li>
                )}
                {rows(st.rows, 1)}
                {st.next && (
                  <li role="none" className="console-tree-note">
                    <button type="button" className="review-more" onClick={() => props.onMoreGroup(g)}>
                      {t("knowledge.review.tree.more")}
                    </button>
                  </li>
                )}
              </>
            )}
          </TreeItem>
        );
      })}
    </ul>
  );
}

function ProposalRow({
  s,
  depth,
  focusId,
  shownProposal,
  checked,
  onFocus,
  onToggleCheck,
}: { s: ReviewStatement; depth: number } & ReviewTreeProps) {
  const t = useKnowledgeT();
  const fmt = useFormat();
  const judge = judgeOf(s);
  const audit = auditOf(s);
  const from = s.from_title || s.from_id;
  const to = s.to_title || s.to_id;
  const conf = typeof s.confidence === "number" ? fixed2(fmt, s.confidence) : undefined;
  return (
    <TreeItem
      depth={depth}
      className={`review-row${s.id === focusId ? " focused" : ""}${checked.has(s.id) ? " checked" : ""}`}
      expandable={false}
      expanded={false}
      onToggle={() => {}}
      selected={shownProposal === s.id}
      onSelect={() => onFocus(s.id)}
      tabbable={s.id === focusId}
      icon={
        <input
          type="checkbox"
          data-statement={s.id}
          aria-label={t("knowledge.review.tree.select", { proposal: `${from} ${s.kind} ${to}` })}
          checked={checked.has(s.id)}
          onChange={() => onToggleCheck(s.id)}
          // Checking is independent of the focused row: it never moves the focus.
          onClick={(e) => e.stopPropagation()}
        />
      }
      name={
        <>
          {from} <span className="review-arrow">→</span> <code>{s.kind}</code> <span className="review-arrow">→</span> {to}
        </>
      }
      title={`${from} → ${s.kind} → ${to}`}
      marks={
        judge || audit ? (
          <span className="etree-marks">
            {judge && (
              <span
                className={`review-judge ${judge.verdict}`}
                aria-label={t("knowledge.review.group.judge", {
                  verdict:
                    verdictWord(t, judge.verdict) +
                    (typeof judge.confidence === "number" ? ` ${fixed2(fmt, judge.confidence)}` : ""),
                })}
              >
                {verdictWord(t, judge.verdict)}
              </span>
            )}
            {audit === "pending" && (
              <span className="review-audit pending" aria-label={t("knowledge.review.tree.awaitingAudit")}>
                {t("knowledge.review.tree.auditMark")}
              </span>
            )}
          </span>
        ) : undefined
      }
      count={
        conf ? (
          <span className="etree-count" aria-label={t("knowledge.review.tree.confidence", { value: conf })}>
            {conf}
          </span>
        ) : undefined
      }
    />
  );
}

// verdictWord is a judge's verdict in words; a verdict the catalog does not know
// shows as the server wrote it.
export function verdictWord(t: KnowledgeT, verdict: string): string {
  return t.dynamic(`knowledge.review.verdict.${verdict}`, verdict);
}

// fixed2 writes a 0..1 confidence with two decimals, the locale's way.
export function fixed2(fmt: Formatters, n: number): string {
  return fmt.number(n, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
}
