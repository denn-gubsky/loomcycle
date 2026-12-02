import { useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { InterruptRow, listUserInterrupts, OTHER_ANSWER_MAX_CHARS, resolveInterrupt } from "../api";
import { useRunsUserId } from "../components/Layout";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";

// Auto-refresh interval. Polls /v1/users/{user_id}/interrupts because
// there's no global SSE feed of pending-interrupt state today; once
// the v0.8.x channel-subscribe-via-SSE lands the page would subscribe
// to _system/interrupts/pending instead.
const REFRESH_MS = 3_000;

// PRIORITIES orders the inbox's sections, most pressing first; a priority not
// listed here gets a section of its own after them.
const PRIORITIES = ["urgent", "high", "normal", "low"];

// groupInterrupts sorts the pending interrupts into sections by priority, each
// oldest first (the one waiting longest on top).
export function groupInterrupts(rows: InterruptRow[]): { priority: string; rows: InterruptRow[] }[] {
  const by = new Map<string, InterruptRow[]>();
  for (const r of rows) {
    const p = r.priority || "normal";
    by.set(p, [...(by.get(p) ?? []), r]);
  }
  const rank = (p: string) => {
    const i = PRIORITIES.indexOf(p);
    return i === -1 ? PRIORITIES.length : i;
  };
  return [...by.entries()]
    .sort(([a], [b]) => rank(a) - rank(b) || a.localeCompare(b))
    .map(([priority, list]) => ({
      priority,
      rows: [...list].sort((x, y) => Date.parse(x.created_at) - Date.parse(y.created_at)),
    }));
}

// InterruptInbox is the user-scoped "what do I need to answer?" view, laid out as
// the two-pane console of the other pages: the selected user's pending interrupts
// on the left by priority, the selected one on the right with its question,
// context and run, and the answer form, which posts to the v0.8.16 resolve
// endpoint.
export default function InterruptInbox() {
  const userId = useRunsUserId();
  const [rows, setRows] = useState<InterruptRow[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [loaded, setLoaded] = useState(false);
  const [selectedId, setSelectedId] = useState<string>("");
  const [closed, setClosed] = useState<ReadonlySet<string>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.interrupts.collapsed.tree");
  const [answered, setAnswered] = useState<string | null>(null);

  useEffect(() => {
    setLoaded(false);
    if (!userId) {
      setRows([]);
      return;
    }
    let cancelled = false;
    const fetchOnce = async () => {
      try {
        setLoading(true);
        const resp = await listUserInterrupts(userId, "pending");
        if (!cancelled) {
          setRows(resp.interrupts ?? []);
          setErr(null);
          setLoaded(true);
        }
      } catch (e) {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      } finally {
        if (!cancelled) setLoading(false);
      }
    };
    void fetchOnce();
    const t = setInterval(fetchOnce, REFRESH_MS);
    return () => {
      cancelled = true;
      clearInterval(t);
    };
  }, [userId]);

  const groups = useMemo(() => groupInterrupts(rows), [rows]);
  const selected = rows.find((r) => r.interrupt_id === selectedId);

  // Open on the most pressing interrupt; when the selected one is answered (it
  // leaves the pending list), move on to the next.
  useEffect(() => {
    if (selected || rows.length === 0) return;
    setSelectedId(groups[0]!.rows[0]!.interrupt_id);
  }, [rows, groups, selected]);

  const toggle = (p: string) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(p)) n.delete(p);
      else n.add(p);
      return n;
    });

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {rows.length} pending{userId ? ` for ${userId}` : ""}
        </span>
        <div className="console-toolbar-actions">
          {loading && <span className="console-tree-count">refreshing…</span>}
          <CollapseButton label="interrupt list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        {!userId ? (
          <p className="console-tree-note">pick a user in the top bar to see their pending interrupts</p>
        ) : loaded && rows.length === 0 ? (
          <p className="console-tree-note">nothing pending for {userId}</p>
        ) : (
          <ul className="etree" role="tree" aria-label="Pending interrupts" onKeyDown={treeKeyDown}>
            {groups.map((g) => (
              <TreeItem
                key={g.priority}
                depth={0}
                className={`onto-section interrupt-section-${g.priority}`}
                expandable
                expanded={!closed.has(g.priority)}
                onToggle={() => toggle(g.priority)}
                selected={false}
                onSelect={() => toggle(g.priority)}
                tabbable={false}
                name={g.priority}
                count={<span className="etree-count">{g.rows.length}</span>}
              >
                {g.rows.map((r) => {
                  const isSel = r.interrupt_id === selectedId;
                  return (
                    <TreeItem
                      key={r.interrupt_id}
                      depth={1}
                      expandable={false}
                      expanded={false}
                      onToggle={() => {}}
                      selected={isSel}
                      onSelect={() => {
                        setAnswered(null);
                        setSelectedId(r.interrupt_id);
                      }}
                      tabbable={isSel}
                      name={r.question || "(no question)"}
                      title={`${r.question ?? ""} — asked by ${r.agent_name || r.agent_id || r.run_id}`}
                      marks={
                        <span className="etree-marks">
                          {r.expires_at && (
                            <span className="console-mark console-mark-warn" title={`expires ${r.expires_at}`}>
                              {relativeUntil(r.expires_at)} left
                            </span>
                          )}
                        </span>
                      }
                      count={<span className="etree-count">{relativeTime(r.created_at)}</span>}
                    />
                  );
                })}
              </TreeItem>
            ))}
          </ul>
        )}
      </div>
    </div>
  );

  const detail = selected ? (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: selected.priority || "normal" }, { label: selected.agent_name || selected.agent_id || selected.run_id.slice(0, 12) }]}
        actions={
          <Link className="console-btn" to={`/agents/${selected.agent_id ?? selected.run_id}`} title="Open the run that asked">
            Open run
          </Link>
        }
      />
      <div className="console-detail-body">
        <p className="interrupt-q">{selected.question}</p>
        {selected.context_data && <div className="interrupt-ctx">{selected.context_data}</div>}
        <MetaGrid
          rows={[
            ["asked by", selected.agent_name || selected.agent_id || null],
            ["run", <code key="r">{selected.run_id}</code>],
            ["asked", `${relativeTime(selected.created_at)} (${new Date(selected.created_at).toLocaleString()})`],
            ["expires", selected.expires_at ? `in ${relativeUntil(selected.expires_at)} (${new Date(selected.expires_at).toLocaleString()})` : null],
            ["kind", selected.kind],
          ]}
        />
        <div className="console-section-label">your answer</div>
        <AnswerForm
          key={selected.interrupt_id}
          row={selected}
          onResolved={(a) => {
            // The polling refresh drops it from the list within REFRESH_MS, and the
            // next pending one is selected then.
            setAnswered(`answered “${selected.question}”: ${a}`);
          }}
        />
      </div>
    </div>
  ) : (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Interrupts" }]} />
      <div className="console-detail-body">
        {answered && <div className="settings-flash">{answered}</div>}
        <p className="settings-help">
          A run that needs a person asks here and waits: answer it and the run carries on with your answer. The list
          refreshes every few seconds.
        </p>
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>Interrupts</h2>
        <span className="settings-muted">questions runs are waiting on you to answer</span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={360}
        minLeftWidth={240}
        minRightWidth={380}
        storageKey="loomcycle.split.interrupts"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label="interrupt list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

// AnswerForm answers one interrupt: pick an option (or type another answer, when
// the question allows one — RFC HG), or type a free-text answer.
export function AnswerForm({ row, onResolved }: { row: InterruptRow; onResolved: (answer: string) => void }) {
  const [answer, setAnswer] = useState<string>("");
  const [submitting, setSubmitting] = useState(false);
  const [submitErr, setSubmitErr] = useState<string | null>(null);
  const hasOptions = row.options && row.options.length > 0;

  const submit = async () => {
    if (!answer && !hasOptions) {
      setSubmitErr("Answer is required for free-text interrupts.");
      return;
    }
    try {
      setSubmitting(true);
      setSubmitErr(null);
      await resolveInterrupt(row.run_id, row.interrupt_id, answer);
      onResolved(answer);
    } catch (e) {
      setSubmitErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="interrupt-answer-form">
      {hasOptions ? (
        <div className="modal-options">
          {row.options!.map((opt) => (
            <button
              key={opt}
              type="button"
              className={answer === opt ? "option selected" : "option"}
              onClick={() => setAnswer(opt)}
              disabled={submitting}
            >
              {opt}
            </button>
          ))}
          {/* RFC HG: the question also takes an answer of the person's
              own. Typing here replaces any option chosen above. */}
          {row.allow_other && (
            <input
              type="text"
              className="modal-other"
              aria-label="Other answer"
              placeholder="Other answer…"
              value={row.options!.includes(answer) ? "" : answer}
              onChange={(e) => setAnswer(e.target.value)}
              maxLength={OTHER_ANSWER_MAX_CHARS}
              disabled={submitting}
            />
          )}
        </div>
      ) : (
        <textarea
          className="modal-textarea"
          value={answer}
          onChange={(e) => setAnswer(e.target.value)}
          placeholder="Type your answer…"
          disabled={submitting}
          autoFocus
          rows={4}
        />
      )}
      {submitErr && <div className="settings-error">{submitErr}</div>}
      <div className="users-form-buttons">
        <button type="button" className="console-btn console-primary" onClick={submit} disabled={submitting || !answer}>
          {submitting ? "Submitting…" : "Submit answer"}
        </button>
      </div>
    </div>
  );
}

// relativeTime / relativeUntil — same shape as in RunList.tsx, kept
// inline rather than extracted so this page stays self-contained for
// review.
function relativeTime(iso: string): string {
  const t = new Date(iso).getTime();
  if (!Number.isFinite(t)) return iso;
  const ms = Date.now() - t;
  if (ms < 60_000) return `${Math.floor(ms / 1000)}s ago`;
  if (ms < 3_600_000) return `${Math.floor(ms / 60_000)}m ago`;
  if (ms < 86_400_000) return `${Math.floor(ms / 3_600_000)}h ago`;
  return new Date(iso).toLocaleDateString();
}

function relativeUntil(iso: string): string {
  const t = new Date(iso).getTime();
  if (!Number.isFinite(t)) return "—";
  const ms = t - Date.now();
  if (ms <= 0) return "now";
  if (ms < 60_000) return `${Math.floor(ms / 1000)}s`;
  if (ms < 3_600_000) return `${Math.floor(ms / 60_000)}m`;
  if (ms < 86_400_000) return `${Math.floor(ms / 3_600_000)}h`;
  return `${Math.floor(ms / 86_400_000)}d`;
}
