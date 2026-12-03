import { useEffect, useState } from "react";
import {
  awaitChannels,
  broadcastChannels,
  releaseChannel,
  publishChannel,
  type ChannelAwaitMode,
  type ChannelMessageItem,
  type ChannelScope,
} from "../../api";
import { MessageList } from "./MessageList";

// The Channels page's forms, one per detail tab: release a hold, publish a message,
// broadcast one payload to a set of channels, await a set of channels.

// ReleaseForm is the operator's breakpoint step on a hold: channel: hand the
// oldest N held messages to whatever is subscribed. Rendered only when the
// channel is declared hold — on any other channel there is nothing to release.
export function ReleaseForm({
  channelName,
  onReleased,
}: {
  channelName: string;
  onReleased: () => void;
}) {
  const [count, setCount] = useState("1");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [result, setResult] = useState<{ released: number; held: number } | null>(
    null,
  );

  const submit = async () => {
    setErr(null);
    setResult(null);
    const n = parseInt(count.trim() || "1", 10);
    if (!Number.isInteger(n) || n <= 0) {
      setErr("count must be a positive integer.");
      return;
    }
    setBusy(true);
    try {
      const r = await releaseChannel(channelName, n);
      setResult({ released: r.released_count, held: r.still_held });
      onReleased();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="channel-form">
      <label className="modal-field">
        <span>count</span>
        <input
          type="number"
          min="1"
          value={count}
          onChange={(e) => setCount(e.target.value)}
        />
      </label>
      <button type="button" className="console-btn console-primary" onClick={submit} disabled={busy}>
        {busy ? "Releasing…" : "Release"}
      </button>
      {err && <div className="error-banner">{err}</div>}
      {result && (
        <div className="flash-ok">
          Released {result.released} message{result.released === 1 ? "" : "s"};{" "}
          {result.held} still held.
        </div>
      )}
    </div>
  );
}

// PublishForm posts a message to the selected channel via the admin
// publish route. payload is parsed client-side (must be valid, non-null
// JSON, matching the server's guard) so the operator sees a parse error
// before the round-trip; deliver_at is optional (RFC3339 → deferred).
export function PublishForm({
  channelName,
  onPublished,
}: {
  channelName: string;
  onPublished: () => void;
}) {
  const [payloadJSON, setPayloadJSON] = useState('{\n  "hello": "world"\n}');
  const [deliverAt, setDeliverAt] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [ok, setOk] = useState<string | null>(null);

  // Reset the form when the operator switches channels.
  useEffect(() => {
    setErr(null);
    setOk(null);
  }, [channelName]);

  const handlePublish = async () => {
    setErr(null);
    setOk(null);
    const raw = payloadJSON.trim();
    if (!raw) {
      setErr("payload is required (non-empty JSON value).");
      return;
    }
    let payload: unknown;
    try {
      payload = JSON.parse(raw);
    } catch (e) {
      setErr(`payload is not valid JSON: ${e instanceof Error ? e.message : String(e)}`);
      return;
    }
    if (payload === null) {
      setErr("payload may not be null.");
      return;
    }
    const body: { payload: unknown; deliver_at?: string } = { payload };
    if (deliverAt.trim()) body.deliver_at = deliverAt.trim();
    setBusy(true);
    try {
      const r = await publishChannel(channelName, body);
      setOk(
        r.visible_at
          ? `Published ${r.msg_id} (deferred to ${r.visible_at}).`
          : `Published ${r.msg_id}.`,
      );
      onPublished();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="channel-form">
      <label className="modal-field">
        <span>payload (JSON)</span>
        <textarea
          value={payloadJSON}
          onChange={(e) => setPayloadJSON(e.target.value)}
          rows={5}
          className="mono"
          spellCheck={false}
          placeholder='{"key": "value"}'
        />
      </label>
      <label className="modal-field">
        <span>deliver_at (optional, RFC3339)</span>
        <input
          type="text"
          value={deliverAt}
          onChange={(e) => setDeliverAt(e.target.value)}
          placeholder="2026-01-01T00:00:00Z — omit for publish now"
        />
      </label>
      {err && <div className="error-banner">{err}</div>}
      {ok && <div className="flash-ok">{ok}</div>}
      <button
        type="button"
        className="console-btn console-primary"
        onClick={handlePublish}
        disabled={busy}
      >
        {busy ? "Publishing…" : "Publish"}
      </button>
    </div>
  );
}

// Server caps a fan-out / fan-in set at 32 channels (connector
// ChannelBroadcastRequest / ChannelAwaitRequest). Validate client-side so the
// operator sees the limit before the round-trip.
const MAX_FAN_CHANNELS = 32;

// parseChannelList splits a comma/newline-separated textarea into a deduped,
// trimmed, non-empty channel-name list (order preserved).
function parseChannelList(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const tok of raw.split(/[\n,]+/)) {
    const name = tok.trim();
    if (name && !seen.has(name)) {
      seen.add(name);
      out.push(name);
    }
  }
  return out;
}

// BroadcastForm fans one payload OUT to a SET of channels (Channel.broadcast's
// wire twin). Seeded with the selected channel so the common "publish here +
// a couple more" case is one edit away. The op is atomic at the ACL pre-flight
// — one undeclared channel refuses the whole broadcast.
export function BroadcastForm({
  seedChannel,
  onBroadcast,
}: {
  seedChannel: string;
  onBroadcast: () => void;
}) {
  const [channelsRaw, setChannelsRaw] = useState(seedChannel);
  const [scope, setScope] = useState<ChannelScope>("global");
  const [scopeID, setScopeID] = useState("");
  const [payloadJSON, setPayloadJSON] = useState('{\n  "hello": "world"\n}');
  const [deliverAt, setDeliverAt] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [result, setResult] = useState<{
    published: number;
    failed: number;
    rows: { channel: string; msg_id?: string; visible_at?: string; error?: string }[];
  } | null>(null);

  // Re-seed when the operator switches channels.
  useEffect(() => {
    setChannelsRaw(seedChannel);
    setErr(null);
    setResult(null);
  }, [seedChannel]);

  const handleBroadcast = async () => {
    setErr(null);
    setResult(null);
    const channels = parseChannelList(channelsRaw);
    if (channels.length === 0) {
      setErr("at least one channel is required.");
      return;
    }
    if (channels.length > MAX_FAN_CHANNELS) {
      setErr(`too many channels (${channels.length}); the server caps a broadcast at ${MAX_FAN_CHANNELS}.`);
      return;
    }
    if (scope !== "global" && !scopeID.trim()) {
      setErr(`scope_id is required for scope=${scope}.`);
      return;
    }
    const raw = payloadJSON.trim();
    if (!raw) {
      setErr("payload is required (non-empty JSON value).");
      return;
    }
    let payload: unknown;
    try {
      payload = JSON.parse(raw);
    } catch (e) {
      setErr(`payload is not valid JSON: ${e instanceof Error ? e.message : String(e)}`);
      return;
    }
    if (payload === null) {
      setErr("payload may not be null.");
      return;
    }
    setBusy(true);
    try {
      const r = await broadcastChannels({
        channels,
        scope,
        scope_id: scope === "global" ? undefined : scopeID.trim(),
        payload,
        deliver_at: deliverAt.trim() || undefined,
      });
      setResult({
        published: r.published,
        failed: r.failed,
        rows: (r.results ?? []).map((e) => ({
          channel: e.channel,
          msg_id: e.msg_id,
          visible_at: e.visible_at,
          error: e.error,
        })),
      });
      onBroadcast();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="channel-form">
      <label className="modal-field">
        <span>channels (comma / newline separated)</span>
        <textarea
          value={channelsRaw}
          onChange={(e) => setChannelsRaw(e.target.value)}
          rows={2}
          className="mono"
          spellCheck={false}
          placeholder="c1, c2, c3"
        />
      </label>
      <div className="channel-fan-row">
        <label className="modal-field">
          <span>scope</span>
          <select value={scope} onChange={(e) => setScope(e.target.value as ChannelScope)}>
            <option value="global">global</option>
            <option value="user">user</option>
            <option value="agent">agent</option>
          </select>
        </label>
        {scope !== "global" && (
          <label className="modal-field">
            <span>scope_id</span>
            <input
              type="text"
              value={scopeID}
              onChange={(e) => setScopeID(e.target.value)}
              placeholder={scope === "user" ? "user_id" : "agent_id"}
            />
          </label>
        )}
      </div>
      <label className="modal-field">
        <span>payload (JSON)</span>
        <textarea
          value={payloadJSON}
          onChange={(e) => setPayloadJSON(e.target.value)}
          rows={4}
          className="mono"
          spellCheck={false}
          placeholder='{"key": "value"}'
        />
      </label>
      <label className="modal-field">
        <span>deliver_at (optional, RFC3339)</span>
        <input
          type="text"
          value={deliverAt}
          onChange={(e) => setDeliverAt(e.target.value)}
          placeholder="2026-01-01T00:00:00Z — omit for broadcast now"
        />
      </label>
      {err && <div className="error-banner">{err}</div>}
      {result && (
        <div className={result.failed > 0 ? "flash-warn" : "flash-ok"}>
          Broadcast: {result.published} published, {result.failed} failed.
          <ul className="channel-fan-results">
            {result.rows.map((row) => (
              <li key={row.channel} className="mono">
                {row.error ? (
                  <span className="channel-fan-error">
                    {row.channel}: {row.error}
                  </span>
                ) : (
                  <span>
                    {row.channel}: {row.msg_id}
                    {row.visible_at ? ` (deferred → ${row.visible_at})` : ""}
                  </span>
                )}
              </li>
            ))}
          </ul>
        </div>
      )}
      <button type="button" className="console-btn console-primary" onClick={handleBroadcast} disabled={busy}>
        {busy ? "Broadcasting…" : "Broadcast"}
      </button>
    </div>
  );
}

// AwaitForm fans IN across a SET of channels (Channel.await's wire twin): a
// bounded long-poll that returns when the mode predicate is met or wait_ms
// elapses. Reads are NON-committing — this is a detection probe, not a
// subscribe. The whole call blocks (button busy up to wait_ms).
export function AwaitForm({ seedChannel }: { seedChannel: string }) {
  const [channelsRaw, setChannelsRaw] = useState(seedChannel);
  const [scope, setScope] = useState<ChannelScope>("global");
  const [scopeID, setScopeID] = useState("");
  const [mode, setMode] = useState<ChannelAwaitMode>("any");
  const [n, setN] = useState("2");
  const [waitMS, setWaitMS] = useState("2000");
  const [maxMessages, setMaxMessages] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [result, setResult] = useState<{
    satisfied: boolean;
    timed_out: boolean;
    mode: string;
    fired: string[];
    total: number;
    results: Record<string, ChannelMessageItem[]>;
  } | null>(null);

  useEffect(() => {
    setChannelsRaw(seedChannel);
    setErr(null);
    setResult(null);
  }, [seedChannel]);

  const handleAwait = async () => {
    setErr(null);
    setResult(null);
    const channels = parseChannelList(channelsRaw);
    if (channels.length === 0) {
      setErr("at least one channel is required.");
      return;
    }
    if (channels.length > MAX_FAN_CHANNELS) {
      setErr(`too many channels (${channels.length}); the server caps an await at ${MAX_FAN_CHANNELS}.`);
      return;
    }
    if (scope !== "global" && !scopeID.trim()) {
      setErr(`scope_id is required for scope=${scope}.`);
      return;
    }
    let nVal: number | undefined;
    if (mode === "at_least") {
      nVal = parseInt(n.trim(), 10);
      if (!Number.isInteger(nVal) || nVal <= 0) {
        setErr("n must be a positive integer for mode=at_least.");
        return;
      }
    }
    // Bounded long-poll: clamp to 60s so an operator typo can't pin the tab.
    const wait = parseInt(waitMS.trim() || "2000", 10);
    if (!Number.isInteger(wait) || wait < 0 || wait > 60000) {
      setErr("wait_ms must be an integer between 0 and 60000.");
      return;
    }
    let maxMsg: number | undefined;
    if (maxMessages.trim()) {
      maxMsg = parseInt(maxMessages.trim(), 10);
      if (!Number.isInteger(maxMsg) || maxMsg < 0) {
        setErr("max_messages must be a non-negative integer.");
        return;
      }
    }
    setBusy(true);
    try {
      const r = await awaitChannels({
        channels,
        scope,
        scope_id: scope === "global" ? undefined : scopeID.trim(),
        mode,
        n: nVal,
        wait_ms: wait,
        max_messages: maxMsg,
      });
      const byChannel: Record<string, ChannelMessageItem[]> = {};
      for (const [name, entry] of Object.entries(r.results ?? {})) {
        byChannel[name] = entry.messages ?? [];
      }
      setResult({
        satisfied: r.satisfied,
        timed_out: r.timed_out,
        mode: r.mode,
        fired: r.fired ?? [],
        total: r.total_messages,
        results: byChannel,
      });
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="channel-form">
      <label className="modal-field">
        <span>channels (comma / newline separated)</span>
        <textarea
          value={channelsRaw}
          onChange={(e) => setChannelsRaw(e.target.value)}
          rows={2}
          className="mono"
          spellCheck={false}
          placeholder="c1, c2, c3"
        />
      </label>
      <div className="channel-fan-row">
        <label className="modal-field">
          <span>scope</span>
          <select value={scope} onChange={(e) => setScope(e.target.value as ChannelScope)}>
            <option value="global">global</option>
            <option value="user">user</option>
            <option value="agent">agent</option>
          </select>
        </label>
        {scope !== "global" && (
          <label className="modal-field">
            <span>scope_id</span>
            <input
              type="text"
              value={scopeID}
              onChange={(e) => setScopeID(e.target.value)}
              placeholder={scope === "user" ? "user_id" : "agent_id"}
            />
          </label>
        )}
      </div>
      <div className="channel-fan-row">
        <label className="modal-field">
          <span>mode</span>
          <select value={mode} onChange={(e) => setMode(e.target.value as ChannelAwaitMode)}>
            <option value="any">any</option>
            <option value="all">all</option>
            <option value="at_least">at_least</option>
          </select>
        </label>
        {mode === "at_least" && (
          <label className="modal-field">
            <span>n</span>
            <input
              type="number"
              min="1"
              value={n}
              onChange={(e) => setN(e.target.value)}
            />
          </label>
        )}
        <label className="modal-field">
          <span>wait_ms (≤ 60000)</span>
          <input
            type="number"
            min="0"
            max="60000"
            value={waitMS}
            onChange={(e) => setWaitMS(e.target.value)}
          />
        </label>
        <label className="modal-field">
          <span>max_messages (optional)</span>
          <input
            type="number"
            min="0"
            value={maxMessages}
            onChange={(e) => setMaxMessages(e.target.value)}
            placeholder="per channel"
          />
        </label>
      </div>
      {err && <div className="error-banner">{err}</div>}
      {result && (
        <div className={result.satisfied ? "flash-ok" : "flash-warn"}>
          {result.satisfied
            ? `Satisfied (mode=${result.mode}).`
            : `Timed out (mode=${result.mode}).`}{" "}
          {result.total} message{result.total === 1 ? "" : "s"} across{" "}
          {result.fired.length} fired channel{result.fired.length === 1 ? "" : "s"}.
          {Object.entries(result.results).map(([name, msgs]) => (
            <div key={name} className="channel-fan-channel">
              <div className="channel-fan-channel-name mono">
                {name}
                {result.fired.includes(name) && (
                  <span className="channel-fan-fired">fired</span>
                )}{" "}
                · {msgs.length} msg{msgs.length === 1 ? "" : "s"}
              </div>
              {msgs.length > 0 && <MessageList messages={msgs} />}
            </div>
          ))}
        </div>
      )}
      <button type="button" className="console-btn console-primary" onClick={handleAwait} disabled={busy}>
        {busy ? `Probing… (up to ${waitMS || "2000"}ms)` : "Await"}
      </button>
    </div>
  );
}
