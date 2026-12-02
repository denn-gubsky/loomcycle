import type { ChannelMessageItem } from "../../api";

// MessageList draws channel messages newest last as the server returns them: a
// one-line head (id, when) and the value as JSON, capped in height so a large
// payload scrolls inside its own box instead of pushing the rest away.
export function MessageList({ messages }: { messages: ChannelMessageItem[] }) {
  return (
    <ul className="channel-messages">
      {messages.map((m) => (
        <li key={m.id} className="channel-message">
          <div className="channel-message-meta">
            <code>{m.id}</code>
            <time dateTime={m.published_at}>{new Date(m.published_at).toLocaleString()}</time>
          </div>
          <pre className="channel-message-value mono">{JSON.stringify(m.value, null, 2)}</pre>
        </li>
      ))}
    </ul>
  );
}
