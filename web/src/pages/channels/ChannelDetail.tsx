import { useEffect, useRef, useState, type ReactNode } from "react";
import { peekChannel, peekWorkspaceChannel, type ChannelDescriptor, type ChannelMessageItem } from "../../api";
import { DetailHeader, MetaGrid } from "../../components/console/parts";
import { AwaitForm, BroadcastForm, PublishForm, ReleaseForm } from "./forms";
import { MessageList } from "./MessageList";
import { SECTIONS, displayName, editable, readOnly, sectionOf } from "./sections";

// ChannelDetail is the Channels console's right pane: one header line (the section,
// the channel, then its actions), what the channel is, and tabs — the recent
// messages first, then a form each to publish, broadcast and await, and on a hold
// channel, to release. A workspace's own channel shows its declaration and its
// messages, read-only: it is written only by the run that opened the workspace and
// the workspace's application, and read here by the workspace's id and the
// channel's name, never by its stored _ws/ name.

type Tab = "messages" | "publish" | "broadcast" | "await" | "release";

const PEEK = 20;

export default function ChannelDetail({
  channel,
  onSelectSection,
  onEdit,
  onDelete,
  onChanged,
}: {
  channel: ChannelDescriptor;
  onSelectSection?: () => void;
  onEdit: () => void;
  onDelete: () => void;
  // After a publish, broadcast or release: the list's counts are read again.
  onChanged?: () => void;
}) {
  const [tab, setTab] = useState<Tab>("messages");
  const [messages, setMessages] = useState<ChannelMessageItem[]>([]);
  const [peekErr, setPeekErr] = useState<string | null>(null);
  const [peekLoading, setPeekLoading] = useState(false);
  // Bumped after a publish, broadcast or release, and by reload, to peek again.
  const [reloadKey, setReloadKey] = useState(0);
  const reload = () => {
    setReloadKey((k) => k + 1);
    onChanged?.();
  };

  const shownOnly = readOnly(channel);

  useEffect(() => {
    if (shownOnly) return;
    let cancelled = false;
    setPeekLoading(true);
    setPeekErr(null);
    peekChannel(channel.name, { maxMessages: PEEK })
      .then((r) => {
        if (cancelled) return;
        setMessages(r.messages ?? []);
        setPeekLoading(false);
      })
      .catch((e: Error) => {
        if (cancelled) return;
        setPeekErr(e.message);
        setPeekLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [channel.name, reloadKey, shownOnly]);

  const section = SECTIONS.find((s) => s.id === sectionOf(channel));
  const tabs: { id: Tab; label: string }[] = shownOnly
    ? []
    : [
        { id: "messages", label: `messages ${channel.message_count.toLocaleString("en-US")}` },
        { id: "publish", label: "publish" },
        { id: "broadcast", label: "broadcast" },
        { id: "await", label: "await" },
        ...(channel.hold ? [{ id: "release" as const, label: `release ${channel.held_count ?? 0}` }] : []),
      ];
  const ws = channel.workspace;
  const shownTab = tabs.some((t) => t.id === tab) ? tab : "messages";
  const hooks = channel.hooks ? Object.keys(channel.hooks) : [];

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[
          { label: section?.label ?? "channels", onClick: onSelectSection },
          ...(ws ? [{ label: ws.name }] : []),
          { label: displayName(channel) },
        ]}
        actions={
          <>
            {channel.hold && !shownOnly && (
              <button type="button" className="console-primary" onClick={() => setTab("release")} title="Hand held messages to the subscribers">
                Release…
              </button>
            )}
            {editable(channel) && (
              <>
                <button type="button" onClick={onEdit}>
                  Edit
                </button>
                <button type="button" className="danger" onClick={onDelete} title="Delete the channel, its messages and its cursors">
                  Delete
                </button>
              </>
            )}
          </>
        }
      />
      <div className="console-detail-body">
        {channel.description && <p className="channel-description">{channel.description}</p>}
        {ws && (
          <p className="settings-help">
            Declared by workspace {ws.name} for the run that opened it and the workspace's application. Only they
            write it; this page reads its messages and moves no cursor.
          </p>
        )}
        <MetaGrid
          rows={[
            ["source", channel.source ?? null],
            ...(ws ? workspaceRows(channel) : []),
            ["scope", channel.scope ?? null],
            ["semantic", channel.semantic ?? null],
            ["publisher", channel.publisher ?? null],
            ["period", channel.period ?? null],
            ["default ttl", channel.default_ttl ? `${channel.default_ttl}s` : null],
            ["max messages", channel.max_messages ? String(channel.max_messages) : null],
            ["hold", channel.hold ? `yes — ${channel.held_count ?? 0} held until released` : null],
            [
              "hooks",
              hooks.length > 0 ? (
                <span title="Each message is decided by the channel's hooks before anyone sees it.">
                  {hooks.join(", ")}
                  {(channel.awaiting_hooks_count ?? 0) > 0 ? ` — ${channel.awaiting_hooks_count} awaiting` : ""}
                </span>
              ) : null,
            ],
            ["messages", channel.message_count.toLocaleString("en-US")],
            ["oldest", channel.oldest_visible_at ? <time dateTime={channel.oldest_visible_at}>{channel.oldest_visible_at}</time> : null],
            ["newest", channel.newest_visible_at ? <time dateTime={channel.newest_visible_at}>{channel.newest_visible_at}</time> : null],
          ]}
        />

        {ws && <WorkspaceMessages workspaceID={ws.id} channel={ws.channel} />}

        {tabs.length > 0 && (
          <>
            <div className="console-tabs" role="tablist" aria-label="Channel">
              {tabs.map((t) => (
                <button
                  key={t.id}
                  type="button"
                  role="tab"
                  aria-selected={shownTab === t.id}
                  className={shownTab === t.id ? "active" : undefined}
                  onClick={() => setTab(t.id)}
                >
                  {t.label}
                </button>
              ))}
            </div>

            <div role="tabpanel" aria-label={shownTab}>
              {shownTab === "messages" && (
                <>
                  <div className="channel-peek-head">
                    <span className="channel-peek-note">
                      the {PEEK} most recent, scope=global — a peek, which moves no cursor
                    </span>
                    <button type="button" className="console-btn" onClick={reload} disabled={peekLoading}>
                      {peekLoading ? "loading…" : "Reload"}
                    </button>
                  </div>
                  {peekErr && (
                    <div className="error-banner">
                      Peek failed: {peekErr}
                      <div className="error-banner-hint">
                        Peek through this endpoint addresses scope=global. For scope=user / scope=agent
                        channels, peek via the per-user / per-agent route.
                      </div>
                    </div>
                  )}
                  {!peekErr && !peekLoading && messages.length === 0 && (
                    <p className="settings-help">No messages in scope=global.</p>
                  )}
                  {messages.length > 0 && <MessageList messages={messages} />}
                </>
              )}
              {shownTab === "publish" && <PublishForm channelName={channel.name} onPublished={reload} />}
              {shownTab === "broadcast" && <BroadcastForm seedChannel={channel.name} onBroadcast={reload} />}
              {shownTab === "await" && <AwaitForm seedChannel={channel.name} />}
              {shownTab === "release" && <ReleaseForm channelName={channel.name} onReleased={reload} />}
            </div>
          </>
        )}
      </div>
    </div>
  );
}

// workspaceRows is what a workspace's own channel adds to the details: the
// workspace, the name its agent uses, who publishes, and the declared bounds.
function workspaceRows(c: ChannelDescriptor): [string, ReactNode][] {
  const w = c.workspace;
  if (!w) return [];
  const appSide = w.from !== "agent";
  return [
    ["workspace", `${w.name} (${w.id})`],
    ["tenant", w.tenant_id ?? null],
    ["state", w.state],
    ["owner run", w.owner_run_id ?? null],
    ["agent's name", displayName(c)],
    ["stored as", c.name],
    ["from", w.from],
    ["wakes the run", appSide ? (w.wake ? "yes" : "no") : null],
    ["listened to", appSide && w.listen !== undefined ? (w.listen ? "yes" : "no — read on demand") : null],
    ["max per minute", w.max_per_minute ? String(w.max_per_minute) : null],
    ["max bytes", w.max_bytes ? String(w.max_bytes) : null],
    ["schema", w.schema !== undefined ? <code>{JSON.stringify(w.schema)}</code> : null],
  ];
}

// WorkspaceMessages reads a workspace channel's messages a page at a time,
// oldest first, each page after the last. Read-only: nothing here acks.
export function WorkspaceMessages({ workspaceID, channel }: { workspaceID: string; channel: string }) {
  const [messages, setMessages] = useState<ChannelMessageItem[]>([]);
  const [next, setNext] = useState<string | undefined>(undefined);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  // Bumped by Reload: read again from the first page.
  const [reloadKey, setReloadKey] = useState(0);
  // Each first-page load starts a generation; a next page answered for an
  // earlier one (another channel, or before a reload) is dropped, so two
  // channels' pages never mix and a cursor never crosses channels.
  const gen = useRef(0);

  useEffect(() => {
    let cancelled = false;
    gen.current += 1;
    setMessages([]);
    setNext(undefined);
    setLoading(true);
    setErr(null);
    peekWorkspaceChannel(workspaceID, channel, { maxMessages: PEEK })
      .then((r) => {
        if (cancelled) return;
        setMessages(r.messages ?? []);
        setNext(r.next_cursor);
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
  }, [workspaceID, channel, reloadKey]);

  const more = () => {
    if (!next) return;
    const mine = gen.current;
    setLoading(true);
    peekWorkspaceChannel(workspaceID, channel, { maxMessages: PEEK, fromCursor: next })
      .then((r) => {
        if (gen.current !== mine) return;
        setMessages((cur) => [...cur, ...(r.messages ?? [])]);
        setNext(r.next_cursor);
        setLoading(false);
      })
      .catch((e: Error) => {
        if (gen.current !== mine) return;
        setErr(e.message);
        setLoading(false);
      });
  };

  return (
    <section aria-label="Messages">
      <div className="channel-peek-head">
        <span className="channel-peek-note">oldest first, {PEEK} at a time — a read, which moves no cursor</span>
        <button type="button" className="console-btn" onClick={() => setReloadKey((k) => k + 1)} disabled={loading}>
          {loading ? "loading…" : "Reload"}
        </button>
      </div>
      {err && <div className="error-banner">Reading the messages failed: {err}</div>}
      {!err && !loading && messages.length === 0 && <p className="settings-help">No messages.</p>}
      {messages.length > 0 && <MessageList messages={messages} />}
      {next && (
        <button type="button" className="console-btn" onClick={more} disabled={loading}>
          Next {PEEK}
        </button>
      )}
    </section>
  );
}
