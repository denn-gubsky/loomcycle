import { useEffect, useState } from "react";
import { getWebhookDeliveries, type DefRow, type WebhookDeliveries } from "../../api";
import CaptureDisabledBadge from "../../components/CaptureDisabledBadge";
import { useIntegrationsT } from "../../i18n/integrations";
import type { FamilyKey } from "./model";

// How each Integrations family's definition is drawn in the detail pane. Each
// render* returns a component, so the drawing can read the page's translator.
// The definition's field keys (enabled, auth.kind, dedup_key…) are shown as
// written in it, in every language.

// ---- per-family Definition renderers ----

export function renderWebhook(row: DefRow) {
  return <WebhookDefinition row={row} />;
}

function WebhookDefinition({ row }: { row: DefRow }) {
  const t = useIntegrationsT();
  const d = (row.definition as Record<string, unknown>) ?? {};
  const auth = obj(d.auth);
  const rl = obj(d.rate_limit);
  const creds = strMap(d.user_credentials_from_env);
  const mapping = strMap(d.payload_mapping);
  const onComplete = Array.isArray(d.on_complete) ? d.on_complete.length : 0;
  const events = Array.isArray(d.events) ? d.events.map(str).filter(Boolean) : [];
  const dedupKey = Array.isArray(d.dedup_key) ? d.dedup_key.map(str).filter(Boolean) : [];
  const filters = Array.isArray(d.filters) ? d.filters : [];
  const shapes = Object.keys(obj(d.event_shapes));
  return (
    <div className="def-body">
      <CaptureDisabledBadge def={d} />
      {str(d.description) && <Field label={t("integrations.def.description")} value={str(d.description)} />}
      <MetaRow
        items={[
          ["enabled", String(d.enabled === true)],
          ["delivery", str(d.delivery) || "spawn"],
          ["agent", str(d.agent)],
          ["channel", str(d.channel)],
          ["team", str(d.team)],
          ["provider", str(d.provider)],
          ["auth.kind", str(auth.kind) || (str(d.provider) ? t("integrations.def.providerDefault") : "hmac")],
          ["auth.secret", str(auth.secret)],
          ["auth.previous_secret", str(auth.previous_secret)],
          ["auth.signing_secret_env", str(auth.signing_secret_env)],
          ["auth.bearer_token_env", str(auth.bearer_token_env)],
          ["user_bearer", str(d.user_bearer)],
          ["user_tier", str(d.user_tier)],
          ["require_known_user", d.require_known_user === true ? "true" : ""],
          ["act_as_user", d.act_as_user === true ? "true" : ""],
          ["act_as_users", Array.isArray(d.act_as_users) ? d.act_as_users.join(", ") : ""],
          ["dedup_ttl_seconds", numStr(d.dedup_ttl_seconds)],
          ["rate_limit.rpm", numStr(rl.requests_per_minute)],
          ["rate_limit.burst", numStr(rl.burst)],
          ["body_size_limit_bytes", numStr(d.body_size_limit_bytes)],
          [t("integrations.def.hooks", { key: "on_complete" }), onComplete > 0 ? String(onComplete) : ""],
        ]}
      />
      {events.length > 0 && <Pills label={t("integrations.def.events")} items={events} />}
      {shapes.length > 0 && <Pills label={t("integrations.def.ownShapes", { key: "event_shapes" })} items={shapes} />}
      {filters.length > 0 && (
        <Pills
          label={t("integrations.def.filters")}
          items={filters.map((f) => {
            const o = obj(f);
            const rhs = o.value_from !== undefined ? str(o.value_from) : JSON.stringify(o.value);
            return `${str(o.path)} ${str(o.op)} ${rhs}`;
          })}
        />
      )}
      {dedupKey.length > 0 && <Pills label="dedup_key" ident items={dedupKey} />}
      <KVField label="user_credentials_from_env" map={creds} />
      <KVField label="payload_mapping" map={mapping} />
      <KVField label="vars" map={strMap(d.vars)} />
      <WebhookDeliveriesField defID={row.def_id} />
    </div>
  );
}

// WebhookDeliveriesField shows how the webhook's deliveries were answered.
// The counts belong to the webhook's name, so every version shows the same.
function WebhookDeliveriesField({ defID }: { defID: string }) {
  const t = useIntegrationsT();
  const [counts, setCounts] = useState<WebhookDeliveries | null>(null);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let live = true;
    getWebhookDeliveries(defID)
      .then((c) => live && setCounts(c))
      .catch(() => live && setFailed(true));
    return () => {
      live = false;
    };
  }, [defID]);
  if (failed) return <Field label={t("integrations.def.deliveries")} value={t("integrations.def.deliveriesUnread")} />;
  if (!counts) return null;
  const refused = Object.entries(counts.refused ?? {});
  const other = Object.entries(counts.other ?? {});
  const items = [
    t("integrations.def.delivery.accepted", { count: counts.accepted }),
    t("integrations.def.delivery.duplicate", { count: counts.duplicate }),
    t("integrations.def.delivery.ping", { count: counts.ping }),
    t("integrations.def.delivery.ignored", { count: counts.ignored }),
    t("integrations.def.delivery.filtered", { count: counts.filtered }),
    ...refused.map(([why, n]) => t("integrations.def.delivery.refused", { why, count: n })),
    ...other.map(([why, n]) => t("integrations.def.delivery.other", { why, count: n })),
  ];
  return (
    <>
      <Pills label={t("integrations.def.deliveriesAll")} items={items} />
      {counts.last_at && <Field label={t("integrations.def.deliveriesLast")} value={counts.last_at} />}
    </>
  );
}

export function renderServerCard(row: DefRow) {
  return <ServerCardDefinition row={row} />;
}

function ServerCardDefinition({ row }: { row: DefRow }) {
  const t = useIntegrationsT();
  const d = (row.definition as Record<string, unknown>) ?? {};
  const provider = obj(d.provider);
  const caps = obj(d.capabilities);
  const exposed = Array.isArray(d.exposed_agents) ? d.exposed_agents : [];
  const schemes = Array.isArray(d.security_schemes) ? d.security_schemes : [];
  const capList = [
    caps.streaming === true ? "streaming" : "",
    caps.push_notifications === true ? "push_notifications" : "",
    caps.extended_agent_card === true ? "extended_agent_card" : "",
  ].filter(Boolean);
  return (
    <div className="def-body">
      {str(d.description) && <Field label={t("integrations.def.description")} value={str(d.description)} />}
      <MetaRow
        items={[
          ["provider.organization", str(provider.organization)],
          ["provider.url", str(provider.url)],
          ["sign_with_key_env", str(d.sign_with_key_env)],
        ]}
      />
      {capList.length > 0 && <Pills label={t("integrations.def.capabilities")} items={capList} />}
      {exposed.length > 0 && (
        <Pills
          label="exposed_agents"
          ident
          items={exposed.map((e) => str(obj(e).agent_name) || t("integrations.def.unnamed"))}
        />
      )}
      {schemes.length > 0 && (
        <Pills
          label="security_schemes"
          ident
          items={schemes.map((s) => {
            const o = obj(s);
            return `${str(o.kind)}${o.scheme ? `:${str(o.scheme)}` : ""}`;
          })}
        />
      )}
    </div>
  );
}

export function renderA2AAgent(row: DefRow) {
  return <A2AAgentDefinition row={row} />;
}

function A2AAgentDefinition({ row }: { row: DefRow }) {
  const t = useIntegrationsT();
  const d = (row.definition as Record<string, unknown>) ?? {};
  const auth = obj(d.auth);
  const skills = Array.isArray(d.expected_skills) ? d.expected_skills : [];
  return (
    <div className="def-body">
      {str(d.description) && <Field label={t("integrations.def.description")} value={str(d.description)} />}
      <MetaRow
        items={[
          ["agent_card_url", str(d.agent_card_url)],
          ["endpoint", str(d.endpoint)],
          ["binding", str(d.binding)],
          ["auth.scheme", str(auth.scheme)],
          ["auth.bearer_credential_ref", str(auth.bearer_credential_ref)],
          ["verify_signed_card", String(d.verify_signed_card === true)],
        ]}
      />
      {skills.length > 0 && (
        <Pills
          label="expected_skills"
          ident
          items={skills.map((s) => {
            const o = obj(s);
            return o.required === true ? t("integrations.def.required", { id: str(o.id) }) : str(o.id);
          })}
        />
      )}
    </div>
  );
}

export function renderMemoryBackend(row: DefRow) {
  return <MemoryBackendDefinition row={row} />;
}

function MemoryBackendDefinition({ row }: { row: DefRow }) {
  const t = useIntegrationsT();
  const d = (row.definition as Record<string, unknown>) ?? {};
  const config = obj(d.config);
  const tenancy = obj(d.tenancy_strategy);
  return (
    <div className="def-body">
      {str(d.description) && <Field label={t("integrations.def.description")} value={str(d.description)} />}
      <MetaRow
        items={[
          ["kind", str(d.kind) || "inprocess"],
          ["config.base_url", str(config.base_url)],
          ["config.api_version", str(config.api_version)],
          ["config.api_key_env", str(config.api_key_env)],
          ["tenancy_strategy.kind", str(tenancy.kind)],
          ["tenancy_strategy.env_pattern", str(tenancy.env_pattern)],
          ["tenancy_strategy.prefix_pattern", str(tenancy.prefix_pattern)],
          ["fallback_on_error", str(d.fallback_on_error)],
          ["health_check_interval_seconds", numStr(d.health_check_interval_seconds)],
        ]}
      />
    </div>
  );
}

export function renderDocumentSource(row: DefRow) {
  return <DocumentSourceDefinition row={row} />;
}

function DocumentSourceDefinition({ row }: { row: DefRow }) {
  const t = useIntegrationsT();
  const d = (row.definition as Record<string, unknown>) ?? {};
  const config = obj(d.config);
  const tenancy = obj(d.tenancy_strategy);
  return (
    <div className="def-body">
      {str(d.description) && <Field label={t("integrations.def.description")} value={str(d.description)} />}
      <MetaRow
        items={[
          ["config.base_url", str(config.base_url)],
          ["config.api_version", str(config.api_version)],
          ["config.api_key_env", str(config.api_key_env)],
          ["tenancy_strategy.kind", str(tenancy.kind)],
          ["tenancy_strategy.env_pattern", str(tenancy.env_pattern)],
        ]}
      />
    </div>
  );
}

// ---- small render helpers (local; mirror LibraryView's DefMetaRow) ----

export function Field({ label, value }: { label: string; value: string }) {
  return (
    <div className="def-field">
      <span className="def-field-label">{label}</span>
      <span>{value}</span>
    </div>
  );
}

// ident marks a label that is the definition's own field key, kept as written.
export function Pills({ label, items, ident }: { label: string; items: string[]; ident?: boolean }) {
  return (
    <div className="def-field">
      <span className="def-field-label" data-i18n-ignore={ident || undefined}>
        {label}
      </span>
      <div className="def-pill-row">
        {items.map((t, i) => (
          <span key={`${i}-${t}`} className="def-pill mono">
            {t}
          </span>
        ))}
      </div>
    </div>
  );
}

// A KVField's label is always a field key of the definition.
export function KVField({ label, map }: { label: string; map: Record<string, string> }) {
  const entries = Object.entries(map);
  if (entries.length === 0) return null;
  return (
    <div className="def-field">
      <span className="def-field-label" data-i18n-ignore>
        {label}
      </span>
      <pre className="def-prompt mono">
        {entries.map(([k, v]) => `${k}: ${v}`).join("\n")}
      </pre>
    </div>
  );
}

export function MetaRow({ items }: { items: [string, string | undefined][] }) {
  const present = items.filter(([, v]) => v !== undefined && v !== "");
  if (present.length === 0) return null;
  return (
    <div className="def-meta-row">
      {present.map(([k, v]) => (
        <span key={k} className="def-meta-item">
          <span className="def-meta-key mono" data-i18n-ignore>
            {k}
          </span>
          <span className="def-meta-value mono">{v}</span>
        </span>
      ))}
    </div>
  );
}

export function obj(v: unknown): Record<string, unknown> {
  return v && typeof v === "object" && !Array.isArray(v)
    ? (v as Record<string, unknown>)
    : {};
}

export function str(v: unknown): string {
  return typeof v === "string" ? v : "";
}

export function numStr(v: unknown): string {
  return typeof v === "number" && Number.isFinite(v) && v !== 0 ? String(v) : "";
}

export function strMap(v: unknown): Record<string, string> {
  const o = obj(v);
  const out: Record<string, string> = {};
  for (const [k, val] of Object.entries(o)) {
    if (typeof val === "string") out[k] = val;
  }
  return out;
}

export const RENDERERS: Record<FamilyKey, (row: DefRow) => React.ReactNode> = {
  webhooks: renderWebhook,
  "a2a-server-cards": renderServerCard,
  "a2a-agents": renderA2AAgent,
  "memory-backends": renderMemoryBackend,
  "document-sources": renderDocumentSource,
};
