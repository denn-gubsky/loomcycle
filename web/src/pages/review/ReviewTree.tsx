import type { ReviewStatement } from "../../api";
import { judgeOf, auditOf, type ReviewGroup } from "../../lib/review";
import { TreeItem, treeKeyDown } from "../../components/console/parts";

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

  const rows = (list: ReviewStatement[], depth: number) =>
    list.filter((s) => matchesQuick(s, quick)).map((s) => <ProposalRow key={s.id} s={s} depth={depth} {...props} />);

  if (view === "list") {
    if (listRows.loading && listRows.rows.length === 0) return <p className="console-tree-note">loading…</p>;
    return (
      <>
        {listRows.error && <div className="settings-error">{listRows.error}</div>}
        {listRows.rows.length === 0 ? (
          <p className="review-empty">No proposals here.</p>
        ) : (
          <ul className="etree" role="tree" aria-label="Proposals" onKeyDown={treeKeyDown}>
            {rows(listRows.rows, 0)}
            {listRows.next && (
              <li role="none" className="console-tree-note">
                <button type="button" className="review-more" onClick={props.onMoreList}>
                  more
                </button>
              </li>
            )}
          </ul>
        )}
      </>
    );
  }

  if (groups === null) return <p className="console-tree-note">counting…</p>;
  if (groups.length === 0) return <p className="review-empty">Nothing waiting for review.</p>;
  return (
    <ul className="etree" role="tree" aria-label="Proposal groups" onKeyDown={treeKeyDown}>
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
                <code>{g.kind || "(no kind)"}</code> · {g.method || "(no method)"} · {g.fromPathPrefix || "(not filed)"}
              </>
            }
            title={`${g.kind} by ${g.method || "(no method)"} under ${g.fromPathPrefix || "(not filed)"}`}
            marks={
              g.judgeVerdict ? (
                <span className="etree-marks">
                  <span className={`review-judge ${g.judgeVerdict}`} aria-label={`judge: ${g.judgeVerdict}`}>
                    {g.judgeVerdict}
                  </span>
                </span>
              ) : undefined
            }
            count={
              <span className="etree-count" aria-label={`${g.count.toLocaleString("en-US")} proposals`}>
                {g.count.toLocaleString("en-US")}
              </span>
            }
          >
            {!g.filter ? (
              <li role="none" className="console-tree-note">
                The server sent no filter for this group: rule its rows from the list view.
              </li>
            ) : !st || (st.loading && st.rows.length === 0) ? (
              <li role="none" className="console-tree-note">
                loading…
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
                    No proposals here.
                  </li>
                )}
                {rows(st.rows, 1)}
                {st.next && (
                  <li role="none" className="console-tree-note">
                    <button type="button" className="review-more" onClick={() => props.onMoreGroup(g)}>
                      more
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
  const judge = judgeOf(s);
  const audit = auditOf(s);
  const from = s.from_title || s.from_id;
  const to = s.to_title || s.to_id;
  const conf = typeof s.confidence === "number" ? s.confidence.toFixed(2) : undefined;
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
          aria-label={`select ${from} ${s.kind} ${to}`}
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
                aria-label={`judge: ${judge.verdict}${typeof judge.confidence === "number" ? ` ${judge.confidence.toFixed(2)}` : ""}`}
              >
                {judge.verdict}
              </span>
            )}
            {audit === "pending" && (
              <span className="review-audit pending" aria-label="awaiting audit">
                audit
              </span>
            )}
          </span>
        ) : undefined
      }
      count={
        conf ? (
          <span className="etree-count" aria-label={`confidence ${conf}`}>
            {conf}
          </span>
        ) : undefined
      }
    />
  );
}
