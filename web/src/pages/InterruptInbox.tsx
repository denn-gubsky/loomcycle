import { useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { useFormat } from "@loomcycle/i18n";
import { InterruptRow, listUserInterrupts, OTHER_ANSWER_MAX_CHARS, resolveInterrupt } from "../api";
import { useRunsUserId } from "../components/Layout";
import { OptionMark, optionMarkProps } from "../components/OptionMark";
import Splitter from "../components/Splitter";
import { WalkPauseAnswer } from "../components/WalkPauseAnswer";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { priorityText, shortAgo, shortSpan, useRunsT, type RunsT } from "../i18n/runs";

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
  const t = useRunsT();
  const fmt = useFormat();
  const ago = (iso: string) => relativeTime(iso, t, (d) => fmt.date(d));
  const until = (iso: string) => relativeUntil(iso, t);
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
          {userId
            ? t("runs.interrupts.pendingFor", { count: rows.length, user: userId })
            : t("runs.interrupts.pending", { count: rows.length })}
        </span>
        <div className="console-toolbar-actions">
          {loading && <span className="console-tree-count">{t("runs.common.refreshing")}</span>}
          <CollapseButton label={t("runs.interrupts.list")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        {!userId ? (
          <p className="console-tree-note">{t("runs.interrupts.pickUser")}</p>
        ) : loaded && rows.length === 0 ? (
          <p className="console-tree-note">{t("runs.interrupts.nothing", { user: userId })}</p>
        ) : (
          <ul className="etree" role="tree" aria-label={t("runs.interrupts.tree")} onKeyDown={treeKeyDown}>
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
                name={priorityText(t, g.priority)}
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
                      name={r.question || t("runs.interrupts.noQuestion")}
                      title={t("runs.interrupts.askedBy.title", {
                        question: r.question ?? "",
                        who: r.agent_name || r.agent_id || r.run_id,
                      })}
                      marks={
                        <span className="etree-marks">
                          {r.expires_at && (
                            <span
                              className="console-mark console-mark-warn"
                              title={t("runs.interrupts.expires.title", { when: r.expires_at })}
                            >
                              {t("runs.interrupts.left", { time: until(r.expires_at) })}
                            </span>
                          )}
                        </span>
                      }
                      count={<span className="etree-count">{ago(r.created_at)}</span>}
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
        crumbs={[{ label: priorityText(t, selected.priority || "normal") }, { label: selected.agent_name || selected.agent_id || selected.run_id.slice(0, 12) }]}
        actions={
          <Link
            className="console-btn"
            to={`/agents/${selected.agent_id ?? selected.run_id}`}
            title={t("runs.interrupts.openRun.title")}
          >
            {t("runs.interrupts.openRun")}
          </Link>
        }
      />
      <div className="console-detail-body">
        <p className="interrupt-q">{selected.question}</p>
        {selected.context_data && <div className="interrupt-ctx">{selected.context_data}</div>}
        <MetaGrid
          rows={[
            [t("runs.interrupts.meta.askedBy"), selected.agent_name || selected.agent_id || null],
            [t("runs.interrupts.meta.run"), <code key="r">{selected.run_id}</code>],
            [
              t("runs.interrupts.meta.asked"),
              t("runs.interrupts.asked", { ago: ago(selected.created_at), date: fmt.dateTime(selected.created_at) }),
            ],
            [
              t("runs.interrupts.meta.expires"),
              selected.expires_at
                ? t("runs.interrupts.expires", { time: until(selected.expires_at), date: fmt.dateTime(selected.expires_at) })
                : null,
            ],
            [t("runs.interrupts.meta.kind"), selected.kind],
          ]}
        />
        <div className="console-section-label">{t("runs.interrupts.yourAnswer")}</div>
        <AnswerForm
          key={selected.interrupt_id}
          row={selected}
          onResolved={(a) => {
            // The polling refresh drops it from the list within REFRESH_MS, and the
            // next pending one is selected then.
            setAnswered(t("runs.interrupts.answered", { question: selected.question ?? "", answer: a }));
          }}
        />
      </div>
    </div>
  ) : (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("runs.interrupts.title") }]} />
      <div className="console-detail-body">
        {answered && <div className="settings-flash">{answered}</div>}
        <p className="settings-help">{t("runs.interrupts.help")}</p>
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("runs.interrupts.title")}</h2>
        <span className="settings-muted">{t("runs.interrupts.subtitle")}</span>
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
        leftRail={<PaneRail label={t("runs.interrupts.list")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

// AnswerForm answers one interrupt: pick an option (or type another answer, when
// the question allows one — RFC HG), or type a free-text answer.
// A team walk's pause takes one of its own answers instead.
export function AnswerForm({ row, onResolved }: { row: InterruptRow; onResolved: (answer: string) => void }) {
  if (row.walk_pause) {
    return (
      <WalkPauseAnswer
        pause={row.walk_pause}
        onAnswer={async (a) => {
          await resolveInterrupt(row.run_id, row.interrupt_id, a);
          onResolved([a.action, a.count ?? a.state].filter(Boolean).join(" "));
        }}
      />
    );
  }
  return <TextAnswerForm row={row} onResolved={onResolved} />;
}

function TextAnswerForm({ row, onResolved }: { row: InterruptRow; onResolved: (answer: string) => void }) {
  const t = useRunsT();
  const [answer, setAnswer] = useState<string>("");
  const [submitting, setSubmitting] = useState(false);
  const [submitErr, setSubmitErr] = useState<string | null>(null);
  const hasOptions = row.options && row.options.length > 0;

  const submit = async () => {
    if (!answer && !hasOptions) {
      setSubmitErr(t("runs.answer.required"));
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
          {/* RFC IQ: a level marks an option; it never chooses one. */}
          {row.options!.map((opt) => {
            const mark = optionMarkProps(t, row.recommended, opt);
            return (
              <button
                key={opt}
                type="button"
                className={(answer === opt ? "option selected" : "option") + mark.className}
                title={mark.title}
                onClick={() => setAnswer(opt)}
                disabled={submitting}
              >
                {opt}
                <OptionMark levels={row.recommended} option={opt} />
              </button>
            );
          })}
          {/* RFC HG: the question also takes an answer of the person's
              own. Typing here replaces any option chosen above. */}
          {row.allow_other && (
            <input
              type="text"
              className="modal-other"
              aria-label={t("runs.answer.other")}
              placeholder={t("runs.answer.otherPlaceholder")}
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
          placeholder={t("runs.answer.placeholder")}
          disabled={submitting}
          autoFocus
          rows={4}
        />
      )}
      {submitErr && <div className="settings-error">{submitErr}</div>}
      <div className="users-form-buttons">
        <button type="button" className="console-btn console-primary" onClick={submit} disabled={submitting || !answer}>
          {submitting ? t("runs.answer.submitting") : t("runs.answer.submit")}
        </button>
      </div>
    </div>
  );
}

// relativeTime / relativeUntil — a short age ("5m ago", past a day the date)
// and a short span ahead ("3h"), in the page's language.
function relativeTime(iso: string, t: RunsT, date: (d: string) => string): string {
  const at = new Date(iso).getTime();
  if (!Number.isFinite(at)) return iso;
  return shortAgo(t, Date.now() - at) ?? date(iso);
}

function relativeUntil(iso: string, t: RunsT): string {
  const at = new Date(iso).getTime();
  if (!Number.isFinite(at)) return "—";
  return shortSpan(t, at - Date.now());
}
