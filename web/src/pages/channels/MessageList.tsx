import { useFormat } from "@loomcycle/i18n";
import type { ChannelMessageItem } from "../../api";
import { englishChannelsT, useChannelsT, type ChannelsT } from "../../i18n/channels";

// MessageList draws channel messages newest last as the server returns them: a
// one-line head (id, when) and the value as JSON, capped in height so a large
// payload scrolls inside its own box instead of pushing the rest away.
export function MessageList({ messages }: { messages: ChannelMessageItem[] }) {
  const t = useChannelsT();
  const f = useFormat();
  return (
    <ul className="channel-messages">
      {messages.map((m) => (
        <li key={m.id} className="channel-message">
          <div className="channel-message-meta">
            <code>{m.id}</code>
            {m.published_by && <span className="channel-message-by">{publisherLabel(m.published_by, t)}</span>}
            <time dateTime={m.published_at}>{f.dateTime(m.published_at)}</time>
          </div>
          <pre className="channel-message-value mono">{JSON.stringify(m.value, null, 2)}</pre>
        </li>
      ))}
    </ul>
  );
}

// publisherLabel names a workspace channel's sentinel publishers as a person
// reads them; anyone else by their id.
export function publisherLabel(by: string, t: ChannelsT = englishChannelsT): string {
  if (by === "_workspace_app") return t("channels.message.byApp");
  if (by === "_system") return t("channels.message.byRuntime");
  return by;
}
