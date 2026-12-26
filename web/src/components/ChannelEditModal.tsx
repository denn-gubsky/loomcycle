import { useEffect, useState } from "react";
import { CHANNEL_HOOK_EVENTS, HookEventsControl, type EventHooks } from "@loomcycle/def-fields";
import {
  type ChannelDescriptor,
  type ChannelCreateRequest,
  type ChannelUpdateRequest,
  createChannel,
  listHookDefNames,
  listOutboundWebhookNames,
  updateChannel,
} from "../api";
import { useChannelsT, type ChannelsT } from "../i18n/channels";
import { ApiError } from "../lib/apiError";
import { bindingsChanged, bindingsFromRows, rowsFromBindings, type BindingRow } from "../lib/channelWebhooks";
import ChannelWebhooksControl from "./ChannelWebhooksControl";

// ChannelEditModal — v0.11.5 runtime-substrate channel CRUD.
//
// Mode "create": all fields editable, POSTs /v1/_channels and the
// returned descriptor is handed to onSaved.
// Mode "edit": name + scope are locked (substrate primary key + the
// cursor namespace can't change); the four mutable fields (description,
// default_ttl, max_messages, semantic) PATCH /v1/_channels/{name}.
//
// yaml-declared channels never reach this modal — they're filtered by
// the caller via channel.source !== "yaml". Server-side check is
// authoritative (returns 409 channel_yaml_immutable).

export type ChannelEditMode = "create" | "edit";

export interface ChannelEditModalProps {
  mode: ChannelEditMode;
  existing?: ChannelDescriptor;
  onClose: () => void;
  onSaved: (desc: ChannelDescriptor) => void;
}

export default function ChannelEditModal({
  mode,
  existing,
  onClose,
  onSaved,
}: ChannelEditModalProps) {
  const t = useChannelsT();
  const [name, setName] = useState(existing?.name ?? "");
  const [description, setDescription] = useState(existing?.description ?? "");
  const [scope, setScope] = useState(existing?.scope ?? "global");
  const [semantic, setSemantic] = useState(existing?.semantic ?? "queue");
  const [defaultTTL, setDefaultTTL] = useState<string>(
    existing?.default_ttl !== undefined ? String(existing.default_ttl) : "0",
  );
  const [maxMessages, setMaxMessages] = useState<string>(
    existing?.max_messages !== undefined ? String(existing.max_messages) : "0",
  );
  const [hold, setHold] = useState<boolean>(existing?.hold ?? false);
  const [hooks, setHooks] = useState<EventHooks | undefined>(existing?.hooks as EventHooks | undefined);
  const [hookNames, setHookNames] = useState<string[]>([]);
  useEffect(() => {
    let cancelled = false;
    listHookDefNames().then(
      (r) => { if (!cancelled) setHookNames([...new Set((r.names ?? []).map((n) => n.name))]); },
      () => {},
    );
    return () => { cancelled = true; };
  }, []);
  // Outbound webhook bindings (RFC HX). The tenant's webhook names are
  // offered, best effort: a caller who may not list them types the name.
  const [webhooks, setWebhooks] = useState<BindingRow[]>(() => rowsFromBindings(existing?.webhooks));
  const [webhookNames, setWebhookNames] = useState<string[]>([]);
  useEffect(() => {
    let cancelled = false;
    listOutboundWebhookNames({ level: "tenant" }).then(
      (r) => { if (!cancelled) setWebhookNames(r.map((n) => n.name)); },
      () => {},
    );
    return () => { cancelled = true; };
  }, []);
  // An agent-scope channel has a stream per agent, which nothing delivers;
  // the server refuses a binding there, so the control says so instead.
  const webhooksBlocked = scope === "agent";
  const [submitting, setSubmitting] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const submit = async () => {
    setSubmitting(true);
    setErr(null);
    try {
      const ttl = parseIntOr0(defaultTTL);
      const max = parseIntOr0(maxMessages);
      let saved: ChannelDescriptor;
      if (mode === "create") {
        const req: ChannelCreateRequest = {
          name: name.trim(),
          description,
          scope,
          semantic,
          default_ttl: ttl,
          max_messages: max,
          hold,
        };
        if (hooks) req.hooks = hooks;
        const ws = bindingsFromRows(webhooks);
        if (ws.length > 0) req.webhooks = ws;
        saved = await createChannel(req);
      } else {
        if (!existing) throw new Error(t("channels.modal.noExisting"));
        const patch: ChannelUpdateRequest = {
          description,
          default_ttl: ttl,
          max_messages: max,
          semantic,
          hold,
          // Always sent on edit: {} is how the last hook is removed.
          hooks: hooks ?? {},
        };
        // Sent only when changed: the server checks every binding it is sent,
        // so an unrelated edit must not trip over a webhook changed since.
        if (bindingsChanged(existing.webhooks, webhooks)) patch.webhooks = bindingsFromRows(webhooks);
        saved = await updateChannel(existing.name, patch);
      }
      onSaved(saved);
    } catch (e) {
      // A binding's refusal names the webhook and the field: shown as written.
      if (e instanceof ApiError && e.code === "invalid_request" && e.detail) setErr(e.detail);
      else setErr(explainChannelRefusal(e instanceof Error ? e.message : String(e), t));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={onClose}>
      <div className="modal library-modal" onClick={(e) => e.stopPropagation()}>
        <h3>{mode === "create" ? t("channels.modal.create") : t("channels.modal.edit", { name: existing?.name ?? "" })}</h3>

        <div className="library-modal-fields">
          <label className="library-modal-field">
            <span>{t("channels.modal.name")}</span>
            <input
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              disabled={mode === "edit"}
              placeholder={t("channels.modal.namePlaceholder")}
              autoFocus={mode === "create"}
            />
          </label>

          <label className="library-modal-field">
            <span>{t("channels.modal.description")}</span>
            <input
              type="text"
              value={description}
              onChange={(e) => setDescription(e.target.value)}
              placeholder={t("channels.modal.descriptionPlaceholder")}
            />
          </label>

          <div className="library-modal-field-row">
            <label className="library-modal-field">
              <span>{t("channels.modal.scope")}</span>
              <select
                value={scope}
                onChange={(e) => setScope(e.target.value)}
                disabled={mode === "edit"}
              >
                <option value="global">{/* i18n-allow: scope value */}global</option>
                <option value="tenant">{/* i18n-allow: scope value */}tenant</option>
                <option value="agent">{/* i18n-allow: scope value */}agent</option>
                <option value="user">{/* i18n-allow: scope value */}user</option>
              </select>
            </label>

            <label className="library-modal-field">
              <span>{t("channels.modal.semantic")}</span>
              <select
                value={semantic}
                onChange={(e) => setSemantic(e.target.value)}
              >
                <option value="queue">{/* i18n-allow: semantic value */}queue</option>
                <option value="topic">{/* i18n-allow: semantic value */}topic</option>
              </select>
            </label>
          </div>

          <div className="library-modal-field-row">
            <label className="library-modal-field">
              <span>{t("channels.modal.ttl")}</span>
              <input
                type="number"
                min="0"
                value={defaultTTL}
                onChange={(e) => setDefaultTTL(e.target.value)}
              />
            </label>

            <label className="library-modal-field">
              <span>{t("channels.modal.maxMessages")}</span>
              <input
                type="number"
                min="0"
                value={maxMessages}
                onChange={(e) => setMaxMessages(e.target.value)}
              />
            </label>
          </div>

          <label className="library-modal-field">
            <span>
              <input
                type="checkbox"
                checked={hold}
                onChange={(e) => setHold(e.target.checked)}
              />{" "}
              {t("channels.modal.hold")}
            </span>
            <small>{t("channels.modal.holdHint")}</small>
          </label>

          <div className="library-modal-field">
            <span>{t("channels.modal.hooks")}</span>
            <small>{t("channels.modal.hooksHint")}</small>
            <HookEventsControl
              value={hooks}
              events={CHANNEL_HOOK_EVENTS}
              hookNames={hookNames}
              disabled={submitting}
              onChange={(v) => setHooks(v as EventHooks | undefined)}
            />
          </div>

          <div className="library-modal-field">
            <span>{t("channels.modal.webhooks")}</span>
            <small>{webhooksBlocked ? t("channels.modal.webhooks.agentScope") : t("channels.modal.webhooks.hint")}</small>
            <ChannelWebhooksControl
              rows={webhooks}
              onChange={setWebhooks}
              names={webhookNames}
              disabled={submitting || webhooksBlocked}
            />
          </div>
        </div>

        {err && <div className="error-banner">{err}</div>}

        <div className="modal-buttons">
          <button type="button" onClick={onClose} disabled={submitting}>
            {t("channels.modal.cancel")}
          </button>
          <button
            type="button"
            className="primary"
            onClick={submit}
            disabled={submitting || (mode === "create" && !name.trim())}
          >
            {submitting ? t("channels.modal.saving") : mode === "create" ? t("channels.modal.createSubmit") : t("channels.modal.save")}
          </button>
        </div>
      </div>
    </div>
  );
}

function parseIntOr0(s: string): number {
  const n = parseInt(s, 10);
  return Number.isFinite(n) && n >= 0 ? n : 0;
}

// explainChannelRefusal turns the raw fetch-error message into a
// friendlier human sentence by pattern-matching the JSON error code
// the server wraps refusals in.
function explainChannelRefusal(msg: string, t: ChannelsT): string {
  if (msg.includes("channel_yaml_immutable")) {
    return t("channels.modal.yamlImmutable");
  }
  if (msg.includes("channel_name_in_use")) {
    return t("channels.modal.nameInUse");
  }
  if (msg.includes("channel_not_found")) {
    return t("channels.modal.notFound");
  }
  if (msg.includes("channel_hooks_invalid")) {
    const match = msg.match(/"error":"([^"]+)"/);
    return t("channels.modal.hookInvalid", { detail: match?.[1] ?? msg });
  }
  if (msg.includes("invalid_request") || msg.includes("invalid_body")) {
    // Strip the {…} envelope prefix to surface the human text.
    const match = msg.match(/"error":"([^"]+)"/);
    if (match) return match[1] ?? msg;
  }
  return msg;
}
