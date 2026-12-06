import { useEffect, useState } from "react";
import { useSearchParams } from "react-router-dom";
import {
  ChannelCursorEntry,
  InterruptRow,
  MemoryEntry,
  listAgentChannels,
  listMemoryEntries,
  listRunInterrupts,
} from "../api";
import { useFormat } from "@loomcycle/i18n";
import { useAgentsT } from "../i18n/agents";

// AgentDetailTabs is the per-agent sub-tab strip + the three new
// scoped-view components (Memory / Interrupts / Channels) that
// hang off the existing AgentDetailPane. The default tab is
// "transcript" — when active, AgentDetailPane renders its existing
// event list as before. The other three tabs are read-only views
// over data scoped to the current agent.

export type AgentTab = "transcript" | "memory" | "interrupts" | "channels";

// useAgentTab persists the active sub-tab in the URL search param
// `?tab=` so deep-links + refreshes preserve the operator's choice.
// Default = "transcript" (param absent or any unrecognised value).
export function useAgentTab(): [AgentTab, (t: AgentTab) => void] {
  const [searchParams, setSearchParams] = useSearchParams();
  const raw = searchParams.get("tab");
  const tab: AgentTab =
    raw === "memory" || raw === "interrupts" || raw === "channels" ? raw : "transcript";
  const set = (t: AgentTab) => {
    const next = new URLSearchParams(searchParams);
    if (t === "transcript") {
      next.delete("tab");
    } else {
      next.set("tab", t);
    }
    setSearchParams(next, { replace: true });
  };
  return [tab, set];
}

export interface AgentTabStripProps {
  tab: AgentTab;
  onChange: (t: AgentTab) => void;
  // Tabs that do not apply to this run and are left out of the strip.
  hidden?: readonly AgentTab[];
}

const TABS: readonly AgentTab[] = ["transcript", "memory", "interrupts", "channels"];

export function AgentTabStrip({ tab, onChange, hidden = [] }: AgentTabStripProps) {
  const t = useAgentsT();
  return (
    <div className="agent-tabs" role="tablist" aria-label={t("agents.tabs.aria")}>
      {TABS.filter((x) => !hidden.includes(x)).map((x) => (
        <TabBtn key={x} label={t(`agents.tabs.${x}`)} tab={x} current={tab} onChange={onChange} />
      ))}
    </div>
  );
}

function TabBtn({
  label,
  tab,
  current,
  onChange,
}: {
  label: string;
  tab: AgentTab;
  current: AgentTab;
  onChange: (t: AgentTab) => void;
}) {
  return (
    <button
      type="button"
      role="tab"
      aria-selected={tab === current}
      className={tab === current ? "agent-tab agent-tab-active" : "agent-tab"}
      onClick={() => onChange(tab)}
    >
      {label}
    </button>
  );
}

// ---- Memory tab: scope=agent, scope_id=agent.agent (the agent name) ----

const MEMORY_LIMIT = 100;

export function MemoryTab({ agentName }: { agentName: string }) {
  const t = useAgentsT();
  const f = useFormat();
  const [entries, setEntries] = useState<MemoryEntry[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);

  useEffect(() => {
    if (!agentName) return;
    let cancelled = false;
    setLoading(true);
    setErr(null);
    listMemoryEntries("agent", agentName, undefined, MEMORY_LIMIT)
      .then((r) => {
        if (cancelled) return;
        setEntries(r.entries ?? []);
        setLoading(false);
      })
      .catch((e: Error) => {
        if (cancelled) return;
        setErr(e.message);
        setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [agentName]);

  if (!agentName) {
    return <div className="empty-state">{t("agents.tabs.memory.noName")}</div>;
  }
  if (err) {
    return <div className="error-banner">{t("agents.tabs.memory.failed", { error: err })}</div>;
  }
  if (loading) {
    return <div className="loading-indicator">{t("agents.tabs.memory.loading")}</div>;
  }
  if (entries.length === 0) {
    return (
      <div className="empty-state">
        {t.rich("agents.tabs.memory.empty", { scope: <code className="mono">{/* i18n-allow: memory scope as the API spells it */}scope=agent / scope_id={agentName}</code> })}
      </div>
    );
  }
  return (
    <div className="agent-tab-body">
      <div className="agent-tab-meta">
        <span>{/* i18n-allow: memory scope as the API spells it */}scope=agent</span>
        <span>{/* i18n-allow: field key */}scope_id={agentName}</span>
        <span>{t("agents.tabs.memory.count", { count: entries.length })}</span>
      </div>
      <ul className="memory-entry-list">
        {entries.map((e) => (
          <li key={e.key} className="memory-entry">
            <div className="memory-entry-key mono">{e.key}</div>
            <pre className="memory-entry-value mono">
              {tryPretty(e.value)}
            </pre>
            <div className="memory-entry-meta">
              {t("agents.tabs.updated", { time: f.dateTime(e.updated_at) })}
            </div>
          </li>
        ))}
      </ul>
      {entries.length >= MEMORY_LIMIT && (
        <div className="agent-tab-note">
          {t.rich("agents.tabs.memory.first", {
            limit: MEMORY_LIMIT,
            link: <a href="/ui/memory">{t("agents.tabs.memory.link")}</a>,
          })}
        </div>
      )}
    </div>
  );
}

// ---- Interrupts tab: scoped to the run_id of the agent ----

export function InterruptsTab({ runID }: { runID: string }) {
  const t = useAgentsT();
  const f = useFormat();
  const [interrupts, setInterrupts] = useState<InterruptRow[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);

  useEffect(() => {
    if (!runID) return;
    let cancelled = false;
    setLoading(true);
    setErr(null);
    // Status=all returns pending + resolved + cancelled so the
    // operator sees the whole interrupt history for this run.
    listRunInterrupts(runID, "all")
      .then((r) => {
        if (cancelled) return;
        setInterrupts(r.interrupts ?? []);
        setLoading(false);
      })
      .catch((e: Error) => {
        if (cancelled) return;
        setErr(e.message);
        setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [runID]);

  if (!runID) {
    return <div className="empty-state">{t("agents.tabs.interrupts.noRun")}</div>;
  }
  if (err) {
    return <div className="error-banner">{t("agents.tabs.interrupts.failed", { error: err })}</div>;
  }
  if (loading) {
    return <div className="loading-indicator">{t("agents.tabs.interrupts.loading")}</div>;
  }
  if (interrupts.length === 0) {
    return (
      <div className="empty-state">
        {t.rich("agents.tabs.interrupts.empty", { run: <code className="mono">{runID}</code> })}
      </div>
    );
  }
  return (
    <div className="agent-tab-body">
      <div className="agent-tab-meta">
        <span>{/* i18n-allow: field key */}run_id={runID}</span>
        <span>{t("agents.tabs.interrupts.count", { count: interrupts.length })}</span>
      </div>
      <ul className="interrupt-list">
        {interrupts.map((it) => (
          <li key={it.interrupt_id} className={`interrupt-row interrupt-${it.status}`}>
            <div className="interrupt-header">
              <span className={`pill ${it.status}`}>{it.status}</span>
              <span className="interrupt-kind mono">{it.kind}</span>
              <span className="interrupt-id mono">{it.interrupt_id}</span>
            </div>
            {it.question && <div className="interrupt-question">{it.question}</div>}
            {it.answer && (
              <div className="interrupt-answer">
                <span className="agent-tab-meta-key">{t("agents.tabs.interrupts.answer")}</span> {it.answer}
              </div>
            )}
            <div className="agent-tab-meta">
              <span>{t("agents.tabs.interrupts.created", { time: f.dateTime(it.created_at) })}</span>
              {it.resolved_at && (
                <span>{t("agents.tabs.interrupts.resolved", { time: f.dateTime(it.resolved_at) })}</span>
              )}
            </div>
          </li>
        ))}
      </ul>
      <div className="agent-tab-note">
        {t.rich("agents.tabs.interrupts.note", {
          link: <a href="/ui/interrupts">{t("agents.tabs.interrupts.link")}</a>,
        })}
      </div>
    </div>
  );
}

// ---- Channels tab: scope=agent cursors for this agent name ----

export function ChannelsTab({ agentName }: { agentName: string }) {
  const t = useAgentsT();
  const f = useFormat();
  const [channels, setChannels] = useState<ChannelCursorEntry[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);

  useEffect(() => {
    if (!agentName) return;
    let cancelled = false;
    setLoading(true);
    setErr(null);
    listAgentChannels(agentName)
      .then((r) => {
        if (cancelled) return;
        setChannels(r.channels ?? []);
        setLoading(false);
      })
      .catch((e: Error) => {
        if (cancelled) return;
        setErr(e.message);
        setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [agentName]);

  if (!agentName) {
    return <div className="empty-state">{t("agents.tabs.channels.noName")}</div>;
  }
  if (err) {
    return <div className="error-banner">{t("agents.tabs.channels.failed", { error: err })}</div>;
  }
  if (loading) {
    return <div className="loading-indicator">{t("agents.tabs.channels.loading")}</div>;
  }
  if (channels.length === 0) {
    return (
      <div className="empty-state">
        {t.rich("agents.tabs.channels.empty", { agent: <code className="mono">{agentName}</code> })}
      </div>
    );
  }
  return (
    <div className="agent-tab-body">
      <div className="agent-tab-meta">
        <span>{/* i18n-allow: memory scope as the API spells it */}scope=agent</span>
        <span>{/* i18n-allow: field key */}scope_id={agentName}</span>
        <span>{t("agents.tabs.channels.count", { count: channels.length })}</span>
      </div>
      <ul className="channel-cursor-list">
        {channels.map((c) => (
          <li key={c.channel} className="channel-cursor-row">
            <div className="channel-cursor-name mono">{c.channel}</div>
            <div className="channel-cursor-meta">
              <span className="mono" title={c.cursor}>
                {t("agents.tabs.channels.cursor", { cursor: shortCursor(c.cursor) })}
              </span>
              <span>{t("agents.tabs.updated", { time: f.dateTime(c.updated_at) })}</span>
            </div>
          </li>
        ))}
      </ul>
      <div className="agent-tab-note">
        {t.rich("agents.tabs.channels.note", {
          link: <a href="/ui/channels">{t("agents.tabs.channels.link")}</a>,
        })}
      </div>
    </div>
  );
}

function shortCursor(cur: string): string {
  // cur_<16hex>_<msg_id>. Show the first 18 chars (cur_ + visible_at
  // hex) for a compact display; full cursor available via tooltip.
  if (cur.length <= 18) return cur;
  return cur.slice(0, 18) + "…";
}

function tryPretty(value: unknown): string {
  if (typeof value === "string") {
    // Many memory values are JSON-encoded strings; try to parse so
    // the operator sees structure rather than a quoted blob.
    try {
      return JSON.stringify(JSON.parse(value), null, 2);
    } catch {
      return value;
    }
  }
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}
