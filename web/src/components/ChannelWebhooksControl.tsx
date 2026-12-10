import { useId } from "react";
import { useChannelsT } from "../i18n/channels";
import type { BindingRow } from "../lib/channelWebhooks";

// ChannelWebhooksControl edits a channel's outbound webhook bindings (RFC HX):
// each a webhook name (the tenant's names offered) and literal values for its
// parameters. Which webhooks resolve, and whether they take these params, is
// the server's to say on save.
export default function ChannelWebhooksControl({
  rows,
  onChange,
  names,
  disabled,
}: {
  rows: BindingRow[];
  onChange: (rows: BindingRow[]) => void;
  names: string[];
  disabled?: boolean;
}) {
  const t = useChannelsT();
  const listId = useId();
  const update = (i: number, r: BindingRow) => onChange(rows.map((x, j) => (j === i ? r : x)));
  return (
    <div className="channel-webhooks">
      {names.length > 0 && (
        <datalist id={listId}>
          {names.map((n) => (
            <option key={n} value={n} />
          ))}
        </datalist>
      )}
      {rows.map((r, i) => (
        <div key={i} className="channel-webhook-row">
          <div className="library-header-row">
            <input
              type="text"
              aria-label={t("channels.modal.webhooks.name")}
              placeholder={t("channels.modal.webhooks.name")}
              value={r.name}
              list={names.length > 0 ? listId : undefined}
              onChange={(e) => update(i, { ...r, name: e.target.value })}
              disabled={disabled}
            />
            <button
              type="button"
              onClick={() => update(i, { ...r, params: [...r.params, { key: "", value: "" }] })}
              disabled={disabled}
            >
              {t("channels.modal.webhooks.addParam")}
            </button>
            <button
              type="button"
              onClick={() => onChange(rows.filter((_, j) => j !== i))}
              disabled={disabled}
              aria-label={t("channels.modal.webhooks.remove", { name: r.name || String(i + 1) })}
              title={t("channels.modal.webhooks.remove", { name: r.name || String(i + 1) })}
            >
              ×
            </button>
          </div>
          {r.params.map((p, k) => (
            <div key={k} className="library-header-row channel-webhook-param">
              <input
                type="text"
                aria-label={t("channels.modal.webhooks.paramName")}
                placeholder={t("channels.modal.webhooks.paramName")}
                value={p.key}
                onChange={(e) => update(i, { ...r, params: r.params.map((x, m) => (m === k ? { ...x, key: e.target.value } : x)) })}
                disabled={disabled}
              />
              <input
                type="text"
                aria-label={t("channels.modal.webhooks.paramValue")}
                placeholder={t("channels.modal.webhooks.paramValue")}
                value={p.value}
                onChange={(e) => update(i, { ...r, params: r.params.map((x, m) => (m === k ? { ...x, value: e.target.value } : x)) })}
                disabled={disabled}
              />
              <button
                type="button"
                onClick={() => update(i, { ...r, params: r.params.filter((_, m) => m !== k) })}
                disabled={disabled}
                aria-label={t("channels.modal.webhooks.removeParam", { name: p.key || String(k + 1) })}
                title={t("channels.modal.webhooks.removeParam", { name: p.key || String(k + 1) })}
              >
                ×
              </button>
            </div>
          ))}
        </div>
      ))}
      <button type="button" className="library-schema-hint-toggle" onClick={() => onChange([...rows, { name: "", params: [] }])} disabled={disabled}>
        {t("channels.modal.webhooks.add")}
      </button>
    </div>
  );
}
