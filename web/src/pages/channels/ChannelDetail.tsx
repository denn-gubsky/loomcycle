import { useEffect, useState } from "react";
import { peekChannel, type ChannelDescriptor, type ChannelMessageItem } from "../../api";
import { DetailHeader, MetaGrid } from "../../components/console/parts";
import { AwaitForm, BroadcastForm, PublishForm, ReleaseForm } from "./forms";
import { MessageList } from "./MessageList";
import { SECTIONS, editable, sectionOf } from "./sections";

// ChannelDetail is the Channels console's right pane: one header line (the section,
// the channel, then its actions), what the channel is, and tabs — the recent
// messages first, then a form each to publish, broadcast and await, and on a hold
// channel, to release.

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

  useEffect(() => {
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
  }, [channel.name, reloadKey]);

  const section = SECTIONS.find((s) => s.id === sectionOf(channel));
  const tabs: { id: Tab; label: string }[] = [
    { id: "messages", label: `messages ${channel.message_count.toLocaleString("en-US")}` },
    { id: "publish", label: "publish" },
    { id: "broadcast", label: "broadcast" },
    { id: "await", label: "await" },
    ...(channel.hold ? [{ id: "release" as const, label: `release ${channel.held_count ?? 0}` }] : []),
  ];
  const shownTab = tabs.some((t) => t.id === tab) ? tab : "messages";
  const hooks = channel.hooks ? Object.keys(channel.hooks) : [];

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: section?.label ?? "channels", onClick: onSelectSection }, { label: channel.name }]}
        actions={
          <>
            {channel.hold && (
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
        <MetaGrid
          rows={[
            ["source", channel.source ?? null],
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
      </div>
    </div>
  );
}
