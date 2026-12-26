import { useEffect, useRef, useState, type ReactNode } from "react";
import { useFormat } from "@loomcycle/i18n";
import { peekChannel, peekWorkspaceChannel, type ChannelDescriptor, type ChannelMessageItem } from "../../api";
import { DetailHeader, MetaGrid } from "../../components/console/parts";
import { AwaitForm, BroadcastForm, PublishForm, ReleaseForm } from "./forms";
import { MessageList } from "./MessageList";
import { displayName, editable, readOnly, sectionOf, sectionText } from "./sections";
import { useChannelsT, type ChannelsT } from "../../i18n/channels";
import { bindingLabel } from "../../lib/channelWebhooks";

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
  const t = useChannelsT();
  const f = useFormat();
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

  const section = sectionText(sectionOf(channel), t);
  const tabs: { id: Tab; label: string }[] = shownOnly
    ? []
    : [
        { id: "messages", label: t("channels.detail.tab.messages", { count: channel.message_count }) },
        { id: "publish", label: t("channels.detail.tab.publish") },
        { id: "broadcast", label: t("channels.detail.tab.broadcast") },
        { id: "await", label: t("channels.detail.tab.await") },
        ...(channel.hold
          ? [{ id: "release" as const, label: t("channels.detail.tab.release", { count: channel.held_count ?? 0 }) }]
          : []),
      ];
  const ws = channel.workspace;
  const shownTab = tabs.some((tb) => tb.id === tab) ? tab : "messages";
  const hooks = channel.hooks ? Object.keys(channel.hooks) : [];

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[
          { label: section.label, onClick: onSelectSection },
          ...(ws ? [{ label: ws.name }] : []),
          { label: displayName(channel) },
        ]}
        actions={
          <>
            {channel.hold && !shownOnly && (
              <button
                type="button"
                className="console-primary"
                onClick={() => setTab("release")}
                title={t("channels.detail.releaseTitle")}
              >
                {t("channels.detail.release")}
              </button>
            )}
            {editable(channel) && (
              <>
                <button type="button" onClick={onEdit}>
                  {t("channels.detail.edit")}
                </button>
                <button type="button" className="danger" onClick={onDelete} title={t("channels.detail.deleteTitle")}>
                  {t("channels.detail.delete")}
                </button>
              </>
            )}
          </>
        }
      />
      <div className="console-detail-body">
        {channel.description && <p className="channel-description">{channel.description}</p>}
        {ws && (
          <p className="settings-help">{t("channels.detail.workspaceNote", { name: ws.name })}</p>
        )}
        <MetaGrid
          rows={[
            [t("channels.detail.key.source"), channel.source ?? null],
            ...(ws ? workspaceRows(channel, t) : []),
            [t("channels.detail.key.scope"), channel.scope ?? null],
            [t("channels.detail.key.semantic"), channel.semantic ?? null],
            [t("channels.detail.key.publisher"), channel.publisher ?? null],
            [t("channels.detail.key.period"), channel.period ?? null],
            [t("channels.detail.key.defaultTtl"), channel.default_ttl ? t("channels.detail.seconds", { n: channel.default_ttl }) : null],
            [t("channels.detail.key.maxMessages"), channel.max_messages ? String(channel.max_messages) : null],
            [t("channels.detail.key.hold"), channel.hold ? t("channels.detail.holdValue", { count: channel.held_count ?? 0 }) : null],
            [
              t("channels.detail.key.hooks"),
              hooks.length > 0 ? (
                <span title={t("channels.detail.hooksTitle")}>
                  {hooks.join(", ")}
                  {(channel.awaiting_hooks_count ?? 0) > 0
                    ? t("channels.detail.hooksAwaiting", { count: channel.awaiting_hooks_count ?? 0 })
                    : ""}
                </span>
              ) : null,
            ],
            [
              t("channels.detail.key.webhooks"),
              channel.webhooks && channel.webhooks.length > 0 ? (
                <span title={t("channels.detail.webhooksTitle")}>{channel.webhooks.map(bindingLabel).join("; ")}</span>
              ) : null,
            ],
            [t("channels.detail.key.messages"), f.number(channel.message_count)],
            [
              t("channels.detail.key.oldest"),
              channel.oldest_visible_at ? <time dateTime={channel.oldest_visible_at}>{channel.oldest_visible_at}</time> : null,
            ],
            [
              t("channels.detail.key.newest"),
              channel.newest_visible_at ? <time dateTime={channel.newest_visible_at}>{channel.newest_visible_at}</time> : null,
            ],
          ]}
        />

        {ws && <WorkspaceMessages workspaceID={ws.id} channel={ws.channel} />}

        {tabs.length > 0 && (
          <>
            <div className="console-tabs" role="tablist" aria-label={t("channels.detail.tabs")}>
              {tabs.map((tb) => (
                <button
                  key={tb.id}
                  type="button"
                  role="tab"
                  aria-selected={shownTab === tb.id}
                  className={shownTab === tb.id ? "active" : undefined}
                  onClick={() => setTab(tb.id)}
                >
                  {tb.label}
                </button>
              ))}
            </div>

            <div role="tabpanel" aria-label={tabs.find((x) => x.id === shownTab)?.label}>
              {shownTab === "messages" && (
                <>
                  <div className="channel-peek-head">
                    <span className="channel-peek-note">{t("channels.detail.peekNote", { count: PEEK })}</span>
                    <button type="button" className="console-btn" onClick={reload} disabled={peekLoading}>
                      {peekLoading ? t("channels.detail.loading") : t("channels.detail.reload")}
                    </button>
                  </div>
                  {peekErr && (
                    <div className="error-banner">
                      {t("channels.detail.peekFailed", { error: peekErr })}
                      <div className="error-banner-hint">{t("channels.detail.peekHint")}</div>
                    </div>
                  )}
                  {!peekErr && !peekLoading && messages.length === 0 && (
                    <p className="settings-help">{t("channels.detail.noGlobalMessages")}</p>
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
function workspaceRows(c: ChannelDescriptor, t: ChannelsT): [string, ReactNode][] {
  const w = c.workspace;
  if (!w) return [];
  const appSide = w.from !== "agent";
  const yes = t("channels.detail.yes");
  const no = t("channels.detail.no");
  return [
    [t("channels.detail.key.workspace"), `${w.name} (${w.id})`],
    [t("channels.detail.key.tenant"), w.tenant_id ?? null],
    [t("channels.detail.key.state"), w.state],
    [t("channels.detail.key.ownerRun"), w.owner_run_id ?? null],
    [t("channels.detail.key.agentName"), displayName(c)],
    [t("channels.detail.key.storedAs"), c.name],
    [t("channels.detail.key.from"), w.from],
    [t("channels.detail.key.wakes"), appSide ? (w.wake ? yes : no) : null],
    [
      t("channels.detail.key.listened"),
      appSide && w.listen !== undefined ? (w.listen ? yes : t("channels.detail.noOnDemand")) : null,
    ],
    [t("channels.detail.key.maxPerMinute"), w.max_per_minute ? String(w.max_per_minute) : null],
    [t("channels.detail.key.maxBytes"), w.max_bytes ? String(w.max_bytes) : null],
    [t("channels.detail.key.schema"), w.schema !== undefined ? <code>{JSON.stringify(w.schema)}</code> : null],
  ];
}

// WorkspaceMessages reads a workspace channel's messages a page at a time,
// oldest first, each page after the last. Read-only: nothing here acks.
export function WorkspaceMessages({ workspaceID, channel }: { workspaceID: string; channel: string }) {
  const t = useChannelsT();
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
    <section aria-label={t("channels.wsMessages.label")}>
      <div className="channel-peek-head">
        <span className="channel-peek-note">{t("channels.wsMessages.note", { count: PEEK })}</span>
        <button type="button" className="console-btn" onClick={() => setReloadKey((k) => k + 1)} disabled={loading}>
          {loading ? t("channels.detail.loading") : t("channels.detail.reload")}
        </button>
      </div>
      {err && <div className="error-banner">{t("channels.wsMessages.failed", { error: err })}</div>}
      {!err && !loading && messages.length === 0 && <p className="settings-help">{t("channels.wsMessages.none")}</p>}
      {messages.length > 0 && <MessageList messages={messages} />}
      {next && (
        <button type="button" className="console-btn" onClick={more} disabled={loading}>
          {t("channels.wsMessages.next", { count: PEEK })}
        </button>
      )}
    </section>
  );
}
