import { useEffect, useRef, useState } from "react";
import { createDef, forkDef, type DefRow, type SubstrateKind } from "../api";
import { englishIntegrationEditT, useIntegrationEditT, type IntegrationEditT } from "../i18n/integrations";

// IntegrationEditModal — v0.24.0 manual-management UI for the four
// "Integrations" substrate families: WebhookDef, A2AServerCardDef,
// A2AAgentDef, MemoryBackendDef. Sibling of LibraryEditModal rather than
// an extension of it: these families share no fields with agent/skill/mcp
// (no tier/models/code-body) and each carries nested repeatable rows, so
// folding them into LibraryEditModal would nearly double it with
// never-co-active state. This keeps each modal cohesive while reusing the
// same .modal-* / .library-form-* CSS, the createDef/forkDef flow, and the
// 422-refusal "tool_refused" error-unwrap pattern.
//
// All four use the same op-discriminated envelope as agent/skill/mcp, so
// createDef/forkDef (api.ts) work unchanged once SubstrateKind is widened.
// Field coverage maps to each family's mergedXDef overlay struct
// (internal/tools/builtin/{webhookdef,a2aservercarddef,a2aagentdef,
// memorybackenddef}.go). Validation is server-authoritative; the local
// checks here only cover the common mistakes for a clearer message.

export type IntegrationKind =
  | "webhook"
  | "a2a-server-card"
  | "a2a-agent"
  | "memory-backend"
  | "document-source";
export type ModalMode = "create" | "fork";

export interface IntegrationEditModalProps {
  kind: IntegrationKind;
  mode: ModalMode;
  forkSource?: DefRow;
  existingNames?: string[];
  /** The caller may declare a document source trust: asserted (an admin, or a
   *  tenant operator). Anyone else never sees the field, and every source they
   *  save — a fork of a trusted one included — is sent as proposed, which the
   *  server would otherwise require of them. */
  canDeclareTrust?: boolean;
  onClose: () => void;
  onSaved: (row: DefRow) => void;
}

// Valid env-var name (mirrors envVarNameRe on the server side).
const ENV_VAR_RE = /^[A-Z][A-Z0-9_]*$/;

type KV = { key: string; value: string };

// ---- per-family form state shapes (UI-friendly: number fields as
// strings so an empty input reads as "unset / inherit") ----

export interface WebhookFormState {
  enabled: boolean;
  delivery: "spawn" | "channel" | "team" | "sync";
  agent: string;
  channel: string;
  team: string;
  vars: KV[];
  // delivery=sync (RFC IC P4): the bound document or folder a delivery syncs.
  syncScope: "tenant" | "user";
  syncDocumentId: string;
  syncUnderPath: string;
  syncDirection: "" | "pull" | "push" | "both";
  provider: "" | "github" | "gitea" | "gitlab";
  events: string; // comma-separated
  // "" leaves auth.kind out: the provider preset's (or hmac) applies.
  authKind: "" | "hmac" | "bearer" | "none";
  // "stored": auth.secret / previous_secret ("$cred:<name>"); "env": the
  // signing_secret_env / bearer_token_env form.
  secretSource: "stored" | "env";
  secret: string;
  previousSecret: string;
  algorithm: string;
  header: string;
  signingSecretEnv: string;
  deliveryIdHeader: string;
  bearerTokenEnv: string;
  userBearer: string;
  userTier: string;
  dedupKey: string; // one JSONPath per line
  dedupTTLSeconds: string;
  requireKnownUser: boolean;
  filtersJSON: string;
  eventShapesJSON: string;
  requestsPerMinute: string;
  burst: string;
  bodySizeLimitBytes: string;
  userCredentialsFromEnv: KV[];
  payloadMapping: KV[];
  syncEnabled: boolean;
  syncTimeoutMs: string;
}

interface ExposedAgentRow {
  agentName: string;
  skillId: string;
  skillName: string;
  description: string;
  tags: string; // comma-separated
  inputModes: string; // comma-separated
  outputModes: string; // comma-separated
}

interface A2AServerCardFormState {
  providerOrg: string;
  providerUrl: string;
  capStreaming: boolean;
  capPush: boolean;
  capExtended: boolean;
  exposedAgents: ExposedAgentRow[];
  securitySchemes: { kind: string; scheme: string }[];
  signWithKeyEnv: string;
}

interface A2AAgentFormState {
  reach: "card" | "direct";
  agentCardUrl: string;
  endpoint: string;
  binding: "jsonrpc" | "grpc" | "rest";
  authScheme: string; // "" | http | apiKey | oauth2 | mtls
  bearerCredentialRef: string;
  expectedSkills: { id: string; required: boolean }[];
  verifySignedCard: boolean;
}

export interface MemoryBackendFormState {
  kind: "inprocess" | "remote";
  // remote (kind:remote) — the peer loomcycle's connection. Only read when
  // kind === "remote".
  baseUrl: string;
  apiVersion: string;
  apiKeyEnv: string;
  tenancyKind: "" | "key_per_tenant" | "shared_key_with_prefix";
  envPattern: string;
  prefixPattern: string;
  fallbackOnError: "" | "inprocess";
  healthCheckIntervalSeconds: string;
}

// RFC CE — a remote document source (peer loomcycle). Simpler than a memory
// backend: no kind (a source is always a remote peer), no fallback/health-check;
// tenancy is "" or key_per_tenant (no shared_key_with_prefix — the document
// proxy has no key-prefix semantics).
export interface DocumentSourceFormState {
  baseUrl: string;
  apiVersion: string;
  apiKeyEnv: string;
  tenancyKind: "" | "key_per_tenant";
  envPattern: string;
  /** How a sync pull files the peer's statements: proposed (for review) or
   *  asserted. Only the operator may declare asserted. */
  trust: "proposed" | "asserted";
}

export default function IntegrationEditModal({
  kind,
  mode,
  forkSource,
  existingNames,
  canDeclareTrust = false,
  onClose,
  onSaved,
}: IntegrationEditModalProps) {
  const t = useIntegrationEditT();
  const [submitting, setSubmitting] = useState(false);
  const [submitErr, setSubmitErr] = useState<string | null>(null);

  const [name, setName] = useState(forkSource?.name ?? "");
  const [description, setDescription] = useState<string>(
    pickString(forkSource?.definition, "description"),
  );
  // Promote default: ON for create, OFF for fork (review before activating).
  const [promote, setPromote] = useState(mode === "create");

  // Hooks must run unconditionally, so all four state objects exist; only
  // the active `kind`'s state is read at build/validate time. Each is
  // seeded from forkSource when forking that kind.
  const [webhook, setWebhook] = useState<WebhookFormState>(() =>
    initWebhook(kind === "webhook" ? forkSource?.definition : undefined),
  );
  const [serverCard, setServerCard] = useState<A2AServerCardFormState>(() =>
    initServerCard(
      kind === "a2a-server-card" ? forkSource?.definition : undefined,
    ),
  );
  const [a2aAgent, setA2AAgent] = useState<A2AAgentFormState>(() =>
    initA2AAgent(kind === "a2a-agent" ? forkSource?.definition : undefined),
  );
  const [memBackend, setMemBackend] = useState<MemoryBackendFormState>(() =>
    initMemoryBackend(
      kind === "memory-backend" ? forkSource?.definition : undefined,
    ),
  );
  const [docSource, setDocSource] = useState<DocumentSourceFormState>(() =>
    initDocumentSource(
      kind === "document-source" ? forkSource?.definition : undefined,
    ),
  );

  const title = t(mode === "create" ? CREATE_TITLE[kind] : FORK_TITLE[kind]);

  // ESC closes (unless submitting). Holding onClose in a ref keeps the
  // listener registered once across parent re-renders (mirrors
  // LibraryEditModal).
  const onCloseRef = useRef(onClose);
  useEffect(() => {
    onCloseRef.current = onClose;
  });
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !submitting) onCloseRef.current();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [submitting]);

  const validateLocal = (): string | null => {
    if (!name.trim()) return t("integrations.edit.nameRequired");
    if (mode === "create" && existingNames?.includes(name.trim())) {
      return t("integrations.edit.exists", { name: name.trim() });
    }
    switch (kind) {
      case "webhook":
        return validateWebhook(webhook, t);
      case "a2a-server-card":
        return validateServerCard(serverCard, t);
      case "a2a-agent":
        return validateA2AAgent(a2aAgent, t);
      case "memory-backend":
        return validateMemoryBackend(memBackend, t);
      case "document-source":
        return validateDocumentSource(docSource, t);
    }
  };

  const buildOverlay = (): Record<string, unknown> => {
    switch (kind) {
      case "webhook":
        return buildWebhookOverlay(webhook, description);
      case "a2a-server-card":
        return buildServerCardOverlay(serverCard, description);
      case "a2a-agent":
        return buildA2AAgentOverlay(a2aAgent, description);
      case "memory-backend":
        return buildMemoryBackendOverlay(memBackend, description);
      case "document-source":
        return buildDocumentSourceOverlay(docSource, description, canDeclareTrust);
    }
  };

  const handleSubmit = async () => {
    const localErr = validateLocal();
    if (localErr) {
      setSubmitErr(localErr);
      return;
    }
    setSubmitErr(null);
    setSubmitting(true);
    try {
      const substrateKind = KIND_TO_SUBSTRATE[kind];
      const overlay = buildOverlay();
      let row: DefRow;
      if (mode === "create") {
        row = await createDef(substrateKind, name.trim(), overlay, promote);
      } else {
        const parentDefID =
          forkSource?.def_id && !forkSource.def_id.startsWith("static:")
            ? forkSource.def_id
            : undefined;
        row = await forkDef(
          substrateKind,
          name.trim(),
          overlay,
          promote,
          parentDefID,
        );
      }
      onSaved(row);
    } catch (e) {
      setSubmitErr(explainServerError(e, t));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={submitting ? undefined : onClose}>
      <div className="modal library-modal" onClick={(e) => e.stopPropagation()}>
        <h3>
          {title}
          {mode === "fork" && forkSource?.def_id?.startsWith("static:") && (
            <span className="library-modal-bootstrap-hint" title={t("integrations.edit.bootstrapTitle")}>
              {" "}
              {t("integrations.edit.bootstrap")}
            </span>
          )}
        </h3>

        <div className="library-form-row">
          <label htmlFor="int-name">{t("integrations.edit.name")}</label>
          <input
            id="int-name"
            type="text"
            value={name}
            onChange={(e) => setName(e.target.value)}
            disabled={mode === "fork" || submitting}
            placeholder={INTEGRATION_NAME_PLACEHOLDER[kind]}
            autoFocus={mode === "create"}
          />
        </div>

        <div className="library-form-row">
          <label htmlFor="int-desc">{t("integrations.edit.description")}</label>
          <input
            id="int-desc"
            type="text"
            value={description}
            onChange={(e) => setDescription(e.target.value)}
            disabled={submitting}
            placeholder={t("integrations.edit.descriptionPlaceholder")}
          />
        </div>

        {kind === "webhook" && (
          <WebhookFields state={webhook} set={setWebhook} submitting={submitting} />
        )}
        {kind === "a2a-server-card" && (
          <ServerCardFields
            state={serverCard}
            set={setServerCard}
            submitting={submitting}
          />
        )}
        {kind === "a2a-agent" && (
          <A2AAgentFields state={a2aAgent} set={setA2AAgent} submitting={submitting} />
        )}
        {kind === "memory-backend" && (
          <MemoryBackendFields
            state={memBackend}
            set={setMemBackend}
            submitting={submitting}
          />
        )}
        {kind === "document-source" && (
          <DocumentSourceFields
            state={docSource}
            set={setDocSource}
            submitting={submitting}
            canDeclareTrust={canDeclareTrust}
          />
        )}

        <div className="library-form-row library-form-row-checkbox">
          <label>
            <input
              type="checkbox"
              checked={promote}
              onChange={(e) => setPromote(e.target.checked)}
              disabled={submitting}
            />{" "}
            {t("integrations.edit.promote")}
          </label>
        </div>

        {submitErr && <div className="modal-err">{submitErr}</div>}

        <div className="modal-buttons">
          <button type="button" onClick={onClose} disabled={submitting}>
            {t("integrations.edit.cancel")}
          </button>
          <button
            type="button"
            className="primary"
            onClick={handleSubmit}
            disabled={submitting}
          >
            {t(submitting ? "integrations.edit.saving" : mode === "create" ? "integrations.edit.create" : "integrations.edit.saveFork")}
          </button>
        </div>
      </div>
    </div>
  );
}

// ===================== Webhook =====================

const CRED_REF_RE = /^\$cred:[A-Za-z0-9_-]{1,128}$/;
const EVENT_RE = /^[A-Za-z0-9][A-Za-z0-9_ .:-]{0,63}$/;
const MAX_DEDUP_TTL_SECONDS = 90 * 24 * 3600;

// effectiveAuthKind is the auth.kind a delivery is checked with: the form's,
// else the provider preset's (gitlab sends a shared token), else hmac.
function effectiveAuthKind(s: WebhookFormState): "hmac" | "bearer" | "none" {
  if (s.authKind) return s.authKind;
  return s.provider === "gitlab" ? "bearer" : "hmac";
}

function splitEvents(s: string): string[] {
  return s
    .split(",")
    .map((e) => e.trim())
    .filter(Boolean);
}

function splitLines(s: string): string[] {
  return s
    .split("\n")
    .map((l) => l.trim())
    .filter(Boolean);
}

function WebhookFields(props: {
  state: WebhookFormState;
  set: (v: WebhookFormState) => void;
  submitting: boolean;
}) {
  const t = useIntegrationEditT();
  const { state: s, set, submitting } = props;
  const patch = (p: Partial<WebhookFormState>) => set({ ...s, ...p });
  const kind = effectiveAuthKind(s);
  return (
    <>
      <div className="library-form-row library-form-row-checkbox">
        <label>
          <input
            type="checkbox"
            checked={s.enabled}
            onChange={(e) => patch({ enabled: e.target.checked })}
            disabled={submitting}
          />{" "}
          {t("integrations.edit.wh.enabled")}
          <span className="library-modal-field-hint"> {t("integrations.edit.wh.enabledHint")}</span>
        </label>
      </div>

      <div className="library-form-row">
        <label>{t("integrations.edit.wh.delivery")}</label>
        <div className="library-radio-group">
          {(
            [
              ["spawn", t("integrations.edit.wh.delivery.spawn", { value: "spawn" })],
              ["channel", t("integrations.edit.wh.delivery.channel", { value: "channel" })],
              ["team", t("integrations.edit.wh.delivery.team", { value: "team" })],
              ["sync", t("integrations.edit.wh.delivery.sync", { value: "sync" })],
            ] as const
          ).map(([d, text]) => (
            <label key={d}>
              <input
                type="radio"
                name="int-wh-delivery"
                checked={s.delivery === d}
                onChange={() => patch({ delivery: d })}
                disabled={submitting}
              />{" "}
              {text}
            </label>
          ))}
        </div>
      </div>

      {s.delivery === "spawn" && (
        <div className="library-form-row">
          <label htmlFor="int-wh-agent">{t("integrations.edit.wh.agent")}</label>
          <input
            id="int-wh-agent"
            type="text"
            value={s.agent}
            onChange={(e) => patch({ agent: e.target.value })}
            disabled={submitting}
            placeholder={t("integrations.edit.wh.agentPlaceholder")}
          />
        </div>
      )}
      {s.delivery === "channel" && (
        <div className="library-form-row">
          <label htmlFor="int-wh-channel">{t("integrations.edit.wh.channel")}</label>
          <input
            id="int-wh-channel"
            type="text"
            value={s.channel}
            onChange={(e) => patch({ channel: e.target.value })}
            disabled={submitting}
            placeholder={t("integrations.edit.wh.channelPlaceholder")}
          />
        </div>
      )}
      {s.delivery === "team" && (
        <>
          <div className="library-form-row">
            <label htmlFor="int-wh-team">{t("integrations.edit.wh.team")}</label>
            <input
              id="int-wh-team"
              type="text"
              value={s.team}
              onChange={(e) => patch({ team: e.target.value })}
              disabled={submitting}
              placeholder={t("integrations.edit.wh.teamPlaceholder")}
            />
          </div>
          <KVRows
            label="vars"
            hint={t("integrations.edit.wh.varsHint")}
            rows={s.vars}
            setRows={(rows) => patch({ vars: rows })}
            keyPlaceholder="repo"
            valuePlaceholder="$.repository.full_name"
            submitting={submitting}
          />
        </>
      )}
      {s.delivery === "sync" && (
        <>
          <div className="library-form-row">
            <label htmlFor="int-wh-sync-scope">{t("integrations.edit.wh.syncScope")}</label>
            <select
              id="int-wh-sync-scope"
              value={s.syncScope}
              onChange={(e) => patch({ syncScope: e.target.value as WebhookFormState["syncScope"] })}
              disabled={submitting}
            >
              <option value="tenant">{/* i18n-allow: wire value */}tenant</option>
              <option value="user">{/* i18n-allow: wire value */}user</option>
            </select>
          </div>
          <div className="library-form-row">
            <label htmlFor="int-wh-sync-doc">{t("integrations.edit.wh.syncDocument")}</label>
            <input
              id="int-wh-sync-doc"
              type="text"
              value={s.syncDocumentId}
              onChange={(e) => patch({ syncDocumentId: e.target.value })}
              disabled={submitting}
            />
          </div>
          <div className="library-form-row">
            <label htmlFor="int-wh-sync-path">{t("integrations.edit.wh.syncUnderPath")}</label>
            <input
              id="int-wh-sync-path"
              type="text"
              value={s.syncUnderPath}
              onChange={(e) => patch({ syncUnderPath: e.target.value })}
              disabled={submitting}
              placeholder={t("integrations.edit.wh.syncUnderPathPlaceholder")}
            />
          </div>
          <div className="library-form-row">
            <label htmlFor="int-wh-sync-direction">{t("integrations.edit.wh.syncDirection")}</label>
            <select
              id="int-wh-sync-direction"
              value={s.syncDirection}
              onChange={(e) => patch({ syncDirection: e.target.value as WebhookFormState["syncDirection"] })}
              disabled={submitting}
            >
              <option value="">{t("integrations.edit.wh.syncDirectionBinding")}</option>
              <option value="pull">{/* i18n-allow: wire value */}pull</option>
              <option value="push">{/* i18n-allow: wire value */}push</option>
              <option value="both">{/* i18n-allow: wire value */}both</option>
            </select>
          </div>
        </>
      )}

      <div className="library-form-row library-form-row-quad">
        <label htmlFor="int-wh-provider">
          {t("integrations.edit.wh.provider")}
          <span className="library-modal-field-hint"> {t("integrations.edit.wh.providerHint")}</span>
        </label>
        <select
          id="int-wh-provider"
          value={s.provider}
          onChange={(e) => patch({ provider: e.target.value as WebhookFormState["provider"] })}
          disabled={submitting}
        >
          <option value="">{t("integrations.edit.none")}</option>
          <option value="github">{/* i18n-allow: product name */}github</option>
          <option value="gitea">{/* i18n-allow: product name */}gitea</option>
          <option value="gitlab">{/* i18n-allow: product name */}gitlab</option>
        </select>
        <label htmlFor="int-wh-events">
          {t("integrations.edit.wh.events")}
          <span className="library-modal-field-hint"> {t("integrations.edit.wh.eventsHint")}</span>
        </label>
        <input
          id="int-wh-events"
          type="text"
          value={s.events}
          onChange={(e) => patch({ events: e.target.value })}
          disabled={submitting}
          /* i18n-allow: example event names */ placeholder="push, pull_request"
        />
      </div>

      <div className="library-form-row">
        <label>{/* i18n-allow: config key */}auth.kind</label>
        <div className="library-radio-group">
          {(["", "hmac", "bearer", "none"] as const).map((k) => (
            <label key={k || "default"}>
              <input
                type="radio"
                name="int-wh-auth"
                checked={s.authKind === k}
                onChange={() => patch({ authKind: k })}
                disabled={submitting}
              />{" "}
              {k || t("integrations.edit.wh.providerDefault")}
            </label>
          ))}
        </div>
      </div>

      {kind !== "none" && (
        <div className="library-form-row">
          <label>{t("integrations.edit.wh.secret")}</label>
          <div className="library-radio-group">
            <label>
              <input
                type="radio"
                name="int-wh-secret-source"
                checked={s.secretSource === "stored"}
                onChange={() => patch({ secretSource: "stored" })}
                disabled={submitting}
              />{" "}
              {t("integrations.edit.wh.secretStored", { key: "auth.secret" })}
            </label>
            <label>
              <input
                type="radio"
                name="int-wh-secret-source"
                checked={s.secretSource === "env"}
                onChange={() => patch({ secretSource: "env" })}
                disabled={submitting}
              />{" "}
              {t("integrations.edit.wh.secretEnv")}
            </label>
          </div>
        </div>
      )}
      {kind !== "none" && s.secretSource === "stored" && (
        <div className="library-form-row library-form-row-quad">
          <label htmlFor="int-wh-cred">
            {/* i18n-allow: config key */}auth.secret
            <span className="library-modal-field-hint"> {t("integrations.edit.wh.secretHint", { ref: "$cred:<name>" })}</span>
          </label>
          <input
            id="int-wh-cred"
            type="text"
            value={s.secret}
            onChange={(e) => patch({ secret: e.target.value })}
            disabled={submitting}
            /* i18n-allow: example value */ placeholder="$cred:hook-secret"
          />
          <label htmlFor="int-wh-prev">
            {/* i18n-allow: config key */}auth.previous_secret
            <span className="library-modal-field-hint"> {t("integrations.edit.wh.previousSecretHint")}</span>
          </label>
          <input
            id="int-wh-prev"
            type="text"
            value={s.previousSecret}
            onChange={(e) => patch({ previousSecret: e.target.value })}
            disabled={submitting}
            /* i18n-allow: example value */ placeholder="$cred:hook-secret-old"
          />
        </div>
      )}
      {kind === "hmac" && s.secretSource === "env" && (
        <div className="library-form-row">
          <label htmlFor="int-wh-secret">
            {/* i18n-allow: config key */}auth.signing_secret_env
            <span className="library-modal-field-hint"> {t("integrations.edit.wh.signingSecretEnvHint")}</span>
          </label>
          <input
            id="int-wh-secret"
            type="text"
            value={s.signingSecretEnv}
            onChange={(e) => patch({ signingSecretEnv: e.target.value })}
            disabled={submitting}
            /* i18n-allow: env var name */ placeholder="LOOMCYCLE_WEBHOOK_SECRET"
          />
        </div>
      )}
      {kind === "bearer" && s.secretSource === "env" && (
        <div className="library-form-row">
          <label htmlFor="int-wh-bearer">
            {/* i18n-allow: config key */}auth.bearer_token_env
            <span className="library-modal-field-hint"> {t("integrations.edit.wh.bearerTokenEnvHint")}</span>
          </label>
          <input
            id="int-wh-bearer"
            type="text"
            value={s.bearerTokenEnv}
            onChange={(e) => patch({ bearerTokenEnv: e.target.value })}
            disabled={submitting}
            /* i18n-allow: env var name */ placeholder="LOOMCYCLE_WEBHOOK_BEARER"
          />
        </div>
      )}
      {kind === "hmac" && (
        <div className="library-form-row library-form-row-quad">
          <label htmlFor="int-wh-algo">{t("integrations.edit.wh.algorithm")}</label>
          <input
            id="int-wh-algo"
            type="text"
            value={s.algorithm}
            onChange={(e) => patch({ algorithm: e.target.value })}
            disabled={submitting}
            placeholder={t("integrations.edit.wh.algorithmPlaceholder")}
          />
          <label htmlFor="int-wh-header">{t("integrations.edit.wh.signatureHeader")}</label>
          <input
            id="int-wh-header"
            type="text"
            value={s.header}
            onChange={(e) => patch({ header: e.target.value })}
            disabled={submitting}
            placeholder={s.provider ? t("integrations.edit.wh.providersHeader") : "X-Hub-Signature-256"}
          />
        </div>
      )}

      {s.delivery === "spawn" && (
        <div className="library-form-row library-form-row-quad">
          <label htmlFor="int-wh-user-bearer">
            {/* i18n-allow: config key */}user_bearer
            <span className="library-modal-field-hint">
              {" "}
              {t("integrations.edit.wh.userBearerHint", { field: "${run.user_bearer}", ref: "$cred:<name>" })}
            </span>
          </label>
          <input
            id="int-wh-user-bearer"
            type="text"
            value={s.userBearer}
            onChange={(e) => patch({ userBearer: e.target.value })}
            disabled={submitting}
            /* i18n-allow: example value */ placeholder="$cred:forge-token"
          />
          <label htmlFor="int-wh-tier">{/* i18n-allow: config key */}user_tier</label>
          <input
            id="int-wh-tier"
            type="text"
            value={s.userTier}
            onChange={(e) => patch({ userTier: e.target.value })}
            disabled={submitting}
            placeholder={t("integrations.edit.wh.userTierPlaceholder")}
          />
        </div>
      )}

      <div className="library-form-row library-form-row-quad">
        <label htmlFor="int-wh-dedup">
          {/* i18n-allow: config key */}dedup_key
          <span className="library-modal-field-hint"> {t("integrations.edit.wh.dedupHint")}</span>
        </label>
        <textarea
          id="int-wh-dedup"
          rows={3}
          value={s.dedupKey}
          onChange={(e) => patch({ dedupKey: e.target.value })}
          disabled={submitting}
          /* i18n-allow: example JSONPaths */ placeholder={"$.repository.id\n$.ref\n$.after"}
        />
        <label htmlFor="int-wh-dedup-ttl">{/* i18n-allow: config key */}dedup_ttl_seconds</label>
        <input
          id="int-wh-dedup-ttl"
          type="number"
          min="0"
          value={s.dedupTTLSeconds}
          onChange={(e) => patch({ dedupTTLSeconds: e.target.value })}
          disabled={submitting}
          placeholder={t("integrations.edit.wh.dedupTtlPlaceholder")}
        />
      </div>

      <div className="library-form-row">
        <label htmlFor="int-wh-filters">
          {t("integrations.edit.wh.filters")}
          <span className="library-modal-field-hint">
            {" "}
            {t("integrations.edit.wh.filtersHint", { shape: '[{"path", "op": eq|ne|glob|in, "value" | "value_from"}]' })}
          </span>
        </label>
        <textarea
          id="int-wh-filters"
          rows={3}
          value={s.filtersJSON}
          onChange={(e) => patch({ filtersJSON: e.target.value })}
          disabled={submitting}
          /* i18n-allow: example JSON */ placeholder='[{"path": "$.ref", "op": "glob", "value": "refs/heads/*"}]'
        />
      </div>
      <div className="library-form-row">
        <label htmlFor="int-wh-shapes">
          {/* i18n-allow: config key */}event_shapes (JSON)
          <span className="library-modal-field-hint"> {t("integrations.edit.wh.eventShapesHint")}</span>
        </label>
        <textarea
          id="int-wh-shapes"
          rows={2}
          value={s.eventShapesJSON}
          onChange={(e) => patch({ eventShapesJSON: e.target.value })}
          disabled={submitting}
          /* i18n-allow: example JSON */ placeholder='{"star": ["$.action", "$.starred_at", "$.repository.id"]}'
        />
      </div>

      <div className="library-form-row library-form-row-quad">
        <label htmlFor="int-wh-rpm">{/* i18n-allow: config key */}rate_limit.requests_per_minute</label>
        <input
          id="int-wh-rpm"
          type="number"
          min="0"
          value={s.requestsPerMinute}
          onChange={(e) => patch({ requestsPerMinute: e.target.value })}
          disabled={submitting}
          placeholder={t("integrations.edit.unset")}
        />
        <label htmlFor="int-wh-burst">{/* i18n-allow: config key */}rate_limit.burst</label>
        <input
          id="int-wh-burst"
          type="number"
          min="0"
          value={s.burst}
          onChange={(e) => patch({ burst: e.target.value })}
          disabled={submitting}
          placeholder={t("integrations.edit.unset")}
        />
      </div>

      <div className="library-form-row">
        <label htmlFor="int-wh-bodysize">{/* i18n-allow: config key */}body_size_limit_bytes</label>
        <input
          id="int-wh-bodysize"
          type="number"
          min="0"
          value={s.bodySizeLimitBytes}
          onChange={(e) => patch({ bodySizeLimitBytes: e.target.value })}
          disabled={submitting}
          placeholder={t("integrations.edit.unset")}
        />
      </div>

      {s.delivery === "spawn" && (
        <KVRows
          label="user_credentials_from_env"
          hint={t("integrations.edit.wh.credentialsHint")}
          rows={s.userCredentialsFromEnv}
          setRows={(rows) => patch({ userCredentialsFromEnv: rows })}
          keyPlaceholder="jobs"
          valuePlaceholder="LOOMCYCLE_JOBS_BEARER"
          submitting={submitting}
        />
      )}

      <KVRows
        label="payload_mapping"
        hint={t("integrations.edit.wh.payloadHint")}
        rows={s.payloadMapping}
        setRows={(rows) => patch({ payloadMapping: rows })}
        keyPlaceholder="repo"
        valuePlaceholder="$.repository.full_name"
        submitting={submitting}
      />

      {(s.delivery === "spawn" || s.delivery === "team") && (
        <div className="library-form-row library-form-row-checkbox">
          <label>
            <input
              type="checkbox"
              checked={s.requireKnownUser}
              onChange={(e) => patch({ requireKnownUser: e.target.checked })}
              disabled={submitting}
            />{" "}
            {/* i18n-allow: config key */}require_known_user
            <span className="library-modal-field-hint"> {t("integrations.edit.wh.knownUserHint")}</span>
          </label>
        </div>
      )}

      {s.delivery === "spawn" && (
        <div className="library-form-row library-form-row-checkbox">
          <label>
            <input
              type="checkbox"
              checked={s.syncEnabled}
              onChange={(e) => patch({ syncEnabled: e.target.checked })}
              disabled={submitting}
            />{" "}
            {/* i18n-allow: config key */}sync_response.enabled
          </label>
        </div>
      )}
      {s.delivery === "spawn" && s.syncEnabled && (
        <div className="library-form-row">
          <label htmlFor="int-wh-sync-timeout">{/* i18n-allow: config key */}sync_response.timeout_ms</label>
          <input
            id="int-wh-sync-timeout"
            type="number"
            min="1"
            max="60000"
            value={s.syncTimeoutMs}
            onChange={(e) => patch({ syncTimeoutMs: e.target.value })}
            disabled={submitting}
            placeholder="1..60000"
          />
        </div>
      )}
    </>
  );
}

function jsonText(v: unknown): string {
  return v === undefined || v === null ? "" : JSON.stringify(v, null, 2);
}

export function initWebhook(def: unknown): WebhookFormState {
  const auth = pickObject(def, "auth");
  const rl = pickObject(def, "rate_limit");
  const sync = pickObject(def, "sync_response");
  const deliveryRaw = pickString(def, "delivery");
  const docSync = pickObject(def, "document_sync");
  const syncDirRaw = pickString(docSync, "direction");
  const authKindRaw = pickString(auth, "kind");
  const providerRaw = pickString(def, "provider");
  const secret = pickString(auth, "secret");
  const filters = (def as Record<string, unknown> | undefined)?.filters;
  const shapes = (def as Record<string, unknown> | undefined)?.event_shapes;
  return {
    enabled: pickBool(def, "enabled"),
    delivery:
      deliveryRaw === "channel" || deliveryRaw === "team" || deliveryRaw === "sync" ? deliveryRaw : "spawn",
    agent: pickString(def, "agent"),
    channel: pickString(def, "channel"),
    team: pickString(def, "team"),
    vars: kvFromMap(def, "vars"),
    syncScope: pickString(docSync, "scope") === "user" ? "user" : "tenant",
    syncDocumentId: pickString(docSync, "document_id"),
    syncUnderPath: pickString(docSync, "under_path"),
    syncDirection: syncDirRaw === "pull" || syncDirRaw === "push" || syncDirRaw === "both" ? syncDirRaw : "",
    provider:
      providerRaw === "github" || providerRaw === "gitea" || providerRaw === "gitlab" ? providerRaw : "",
    events: pickStringArray(def, "events").join(", "),
    authKind: authKindRaw === "hmac" || authKindRaw === "bearer" || authKindRaw === "none" ? authKindRaw : "",
    secretSource: secret ? "stored" : pickString(auth, "signing_secret_env") || pickString(auth, "bearer_token_env") ? "env" : "stored",
    secret,
    previousSecret: pickString(auth, "previous_secret"),
    algorithm: pickString(auth, "algorithm"),
    header: pickString(auth, "header"),
    signingSecretEnv: pickString(auth, "signing_secret_env"),
    deliveryIdHeader: pickString(auth, "delivery_id_header"),
    bearerTokenEnv: pickString(auth, "bearer_token_env"),
    userBearer: pickString(def, "user_bearer"),
    userTier: pickString(def, "user_tier"),
    dedupKey: pickStringArray(def, "dedup_key").join("\n"),
    dedupTTLSeconds: pickNumStr(def, "dedup_ttl_seconds"),
    requireKnownUser: (def as { require_known_user?: unknown } | null | undefined)?.require_known_user === true,
    filtersJSON: Array.isArray(filters) && filters.length > 0 ? jsonText(filters) : "",
    eventShapesJSON: shapes && typeof shapes === "object" && Object.keys(shapes).length > 0 ? jsonText(shapes) : "",
    requestsPerMinute: pickNumStr(rl, "requests_per_minute"),
    burst: pickNumStr(rl, "burst"),
    bodySizeLimitBytes: pickNumStr(def, "body_size_limit_bytes"),
    userCredentialsFromEnv: kvFromMap(def, "user_credentials_from_env"),
    payloadMapping: kvFromMap(def, "payload_mapping"),
    syncEnabled: pickBool(sync, "enabled"),
    syncTimeoutMs: pickNumStr(sync, "timeout_ms"),
  };
}

// parseJSONField parses an optional JSON text box: undefined when empty.
function parseJSONField(text: string): { value?: unknown; error?: string } {
  if (!text.trim()) return {};
  try {
    return { value: JSON.parse(text) };
  } catch (e) {
    return { error: (e as Error).message };
  }
}

// The validate* helpers return the form's first problem in the caller's
// language; with no translator they speak English (their unit tests).
export function validateWebhook(s: WebhookFormState, t: IntegrationEditT = englishIntegrationEditT): string | null {
  const ref = "$cred:<name>";
  if (s.delivery === "spawn") {
    if (!s.agent.trim()) return t("integrations.edit.wh.err.spawnAgent");
  } else if (s.delivery === "channel") {
    if (!s.channel.trim()) return t("integrations.edit.wh.err.channelChannel");
    if (s.userCredentialsFromEnv.some((r) => r.key.trim())) return t("integrations.edit.wh.err.channelCredentials");
  } else if (s.delivery === "sync") {
    if (!s.syncDocumentId.trim() === !s.syncUnderPath.trim()) return t("integrations.edit.wh.err.syncTarget");
    if (s.payloadMapping.some((r) => r.key.trim())) return t("integrations.edit.wh.err.syncPayloadMapping");
  } else if (!s.team.trim()) {
    return t("integrations.edit.wh.err.teamTeam");
  }
  for (const e of splitEvents(s.events)) {
    if (!EVENT_RE.test(e)) return t("integrations.edit.wh.err.event", { event: e });
  }
  const kind = effectiveAuthKind(s);
  if (kind !== "none") {
    if (s.secretSource === "stored") {
      if (!CRED_REF_RE.test(s.secret.trim())) return t("integrations.edit.wh.err.secret", { ref });
      if (s.previousSecret.trim() && !CRED_REF_RE.test(s.previousSecret.trim()))
        return t("integrations.edit.wh.err.previousSecret", { ref });
    } else if (kind === "hmac") {
      if (!s.signingSecretEnv.trim()) return t("integrations.edit.wh.err.hmacEnv");
      if (!ENV_VAR_RE.test(s.signingSecretEnv.trim()))
        return t("integrations.edit.wh.err.envName", { field: "signing_secret_env", value: s.signingSecretEnv.trim() });
    } else {
      if (!s.bearerTokenEnv.trim()) return t("integrations.edit.wh.err.bearerEnv");
      if (!ENV_VAR_RE.test(s.bearerTokenEnv.trim()))
        return t("integrations.edit.wh.err.envName", { field: "bearer_token_env", value: s.bearerTokenEnv.trim() });
    }
  }
  if (kind === "hmac") {
    const a = s.algorithm.trim().toLowerCase();
    if (a && a !== "sha256") return t("integrations.edit.wh.err.algorithm", { value: s.algorithm.trim() });
  }
  if (s.userBearer.trim()) {
    if (s.delivery !== "spawn") return t("integrations.edit.wh.err.userBearerDelivery");
    if (!CRED_REF_RE.test(s.userBearer.trim())) return t("integrations.edit.wh.err.userBearerRef", { ref });
  }
  const ttl = s.dedupTTLSeconds.trim();
  if (ttl) {
    const n = Number(ttl);
    if (!Number.isInteger(n) || n < 0) return t("integrations.edit.wh.err.ttlWhole");
    if (n > MAX_DEDUP_TTL_SECONDS) return t("integrations.edit.wh.err.ttlMax");
    if (n > 0 && splitLines(s.dedupKey).length === 0) return t("integrations.edit.wh.err.ttlKey");
  }
  const filters = parseJSONField(s.filtersJSON);
  if (filters.error) return t("integrations.edit.wh.err.filtersJson", { error: filters.error });
  if (filters.value !== undefined && !Array.isArray(filters.value)) return t("integrations.edit.wh.err.filtersList");
  const shapes = parseJSONField(s.eventShapesJSON);
  if (shapes.error) return t("integrations.edit.wh.err.shapesJson", { error: shapes.error });
  if (shapes.value !== undefined) {
    if (typeof shapes.value !== "object" || shapes.value === null || Array.isArray(shapes.value))
      return t("integrations.edit.wh.err.shapesObject");
    for (const [e, rules] of Object.entries(shapes.value as Record<string, unknown>)) {
      if (!Array.isArray(rules) || rules.some((r) => typeof r !== "string"))
        return t("integrations.edit.wh.err.shapesRules", { event: e });
    }
  }
  for (const r of s.userCredentialsFromEnv) {
    if (r.key.trim() && r.value.trim() && !ENV_VAR_RE.test(r.value.trim()))
      return t("integrations.edit.wh.err.credentialEnv", { key: r.key.trim(), value: r.value.trim() });
  }
  if (s.delivery === "spawn" && s.syncEnabled) {
    const ms = Number(s.syncTimeoutMs);
    if (!Number.isFinite(ms) || ms <= 0 || ms > 60000) return t("integrations.edit.wh.err.syncTimeout");
  }
  return null;
}

export function buildWebhookOverlay(s: WebhookFormState, description: string): Record<string, unknown> {
  const ov: Record<string, unknown> = {};
  if (description.trim()) ov.description = description.trim();
  if (s.enabled) ov.enabled = true;
  ov.delivery = s.delivery;
  if (s.delivery === "spawn") {
    if (s.agent.trim()) ov.agent = s.agent.trim();
  } else if (s.delivery === "channel") {
    if (s.channel.trim()) ov.channel = s.channel.trim();
  } else if (s.delivery === "sync") {
    const target: Record<string, unknown> = { scope: s.syncScope };
    if (s.syncDocumentId.trim()) target.document_id = s.syncDocumentId.trim();
    if (s.syncUnderPath.trim()) target.under_path = s.syncUnderPath.trim();
    if (s.syncDirection) target.direction = s.syncDirection;
    ov.document_sync = target;
  } else {
    if (s.team.trim()) ov.team = s.team.trim();
    const vars = mapFromKV(s.vars);
    if (Object.keys(vars).length > 0) ov.vars = vars;
  }
  if (s.provider) ov.provider = s.provider;
  const events = splitEvents(s.events);
  if (events.length > 0) ov.events = events;

  // auth.kind is sent only when chosen: left out, the provider preset (or
  // hmac) applies when a delivery arrives.
  const auth: Record<string, unknown> = {};
  if (s.authKind) auth.kind = s.authKind;
  const kind = effectiveAuthKind(s);
  if (kind !== "none") {
    if (s.secretSource === "stored") {
      if (s.secret.trim()) auth.secret = s.secret.trim();
      if (s.previousSecret.trim()) auth.previous_secret = s.previousSecret.trim();
    } else if (kind === "hmac") {
      if (s.signingSecretEnv.trim()) auth.signing_secret_env = s.signingSecretEnv.trim();
    } else if (s.bearerTokenEnv.trim()) {
      auth.bearer_token_env = s.bearerTokenEnv.trim();
    }
  }
  if (kind === "hmac") {
    if (s.algorithm.trim()) auth.algorithm = s.algorithm.trim();
    if (s.header.trim()) auth.header = s.header.trim();
  }
  if (s.deliveryIdHeader.trim()) auth.delivery_id_header = s.deliveryIdHeader.trim();
  ov.auth = auth;

  // An empty field is sent as "": left out, a fork keeps the parent's bearer,
  // so emptying it (or leaving spawn, which alone takes one) removed nothing.
  ov.user_bearer = s.delivery === "spawn" ? s.userBearer.trim() : "";
  if (s.delivery === "spawn") {
    if (s.userTier.trim()) ov.user_tier = s.userTier.trim();
  }
  const dedup = splitLines(s.dedupKey);
  if (dedup.length > 0) ov.dedup_key = dedup;
  const ttl = posInt(s.dedupTTLSeconds);
  if (ttl !== null) ov.dedup_ttl_seconds = ttl;
  // Sent also when off: left out, a fork keeps the parent's.
  ov.require_known_user = (s.delivery === "spawn" || s.delivery === "team") && s.requireKnownUser;
  const filters = parseJSONField(s.filtersJSON).value;
  if (filters !== undefined) ov.filters = filters;
  const shapes = parseJSONField(s.eventShapesJSON).value;
  if (shapes !== undefined) ov.event_shapes = shapes;

  const rl: Record<string, unknown> = {};
  const rpm = posInt(s.requestsPerMinute);
  if (rpm !== null) rl.requests_per_minute = rpm;
  const burst = posInt(s.burst);
  if (burst !== null) rl.burst = burst;
  if (Object.keys(rl).length > 0) ov.rate_limit = rl;

  const bsl = posInt(s.bodySizeLimitBytes);
  if (bsl !== null) ov.body_size_limit_bytes = bsl;

  if (s.delivery === "spawn") {
    const creds = mapFromKV(s.userCredentialsFromEnv);
    if (Object.keys(creds).length > 0) ov.user_credentials_from_env = creds;
  }
  // A sync delivery's target is the definition's alone: no payload_mapping.
  const mapping = mapFromKV(s.payloadMapping);
  if (Object.keys(mapping).length > 0 && s.delivery !== "sync") ov.payload_mapping = mapping;

  if (s.delivery === "spawn" && s.syncEnabled) {
    const t = posInt(s.syncTimeoutMs);
    ov.sync_response = { enabled: true, timeout_ms: t ?? 0 };
  }
  return ov;
}

// ===================== A2A Server Card =====================

function ServerCardFields(props: {
  state: A2AServerCardFormState;
  set: (v: A2AServerCardFormState) => void;
  submitting: boolean;
}) {
  const t = useIntegrationEditT();
  const { state: s, set, submitting } = props;
  const patch = (p: Partial<A2AServerCardFormState>) => set({ ...s, ...p });
  const updateAgent = (i: number, p: Partial<ExposedAgentRow>) => {
    const next = [...s.exposedAgents];
    next[i] = { ...next[i]!, ...p };
    patch({ exposedAgents: next });
  };
  const updateScheme = (i: number, p: Partial<{ kind: string; scheme: string }>) => {
    const next = [...s.securitySchemes];
    next[i] = { ...next[i]!, ...p };
    patch({ securitySchemes: next });
  };
  return (
    <>
      <div className="library-form-row library-form-row-quad">
        <label htmlFor="int-sc-org">{/* i18n-allow: config key */}provider.organization</label>
        <input
          id="int-sc-org"
          type="text"
          value={s.providerOrg}
          onChange={(e) => patch({ providerOrg: e.target.value })}
          disabled={submitting}
          /* i18n-allow: example organization name */ placeholder="Acme Inc"
        />
        <label htmlFor="int-sc-url">{/* i18n-allow: config key */}provider.url</label>
        <input
          id="int-sc-url"
          type="text"
          value={s.providerUrl}
          onChange={(e) => patch({ providerUrl: e.target.value })}
          disabled={submitting}
          /* i18n-allow: example URL */ placeholder="https://acme.example.com"
        />
      </div>

      <div className="library-form-row">
        <label>{t("integrations.edit.sc.capabilities")}</label>
        <div className="library-checkbox-group">
          <label>
            <input
              type="checkbox"
              checked={s.capStreaming}
              onChange={(e) => patch({ capStreaming: e.target.checked })}
              disabled={submitting}
            />{" "}
            {/* i18n-allow: config key */}streaming
          </label>
          <label>
            <input
              type="checkbox"
              checked={s.capPush}
              onChange={(e) => patch({ capPush: e.target.checked })}
              disabled={submitting}
            />{" "}
            {/* i18n-allow: config key */}push_notifications
          </label>
          <label>
            <input
              type="checkbox"
              checked={s.capExtended}
              onChange={(e) => patch({ capExtended: e.target.checked })}
              disabled={submitting}
            />{" "}
            {/* i18n-allow: config key */}extended_agent_card
          </label>
        </div>
      </div>

      <div className="library-form-row">
        <label>
          {t("integrations.edit.sc.exposedAgents", { key: "exposed_agents" })}
          <button
            type="button"
            className="library-schema-hint-toggle"
            onClick={() =>
              patch({
                exposedAgents: [...s.exposedAgents, emptyExposedAgent()],
              })
            }
            disabled={submitting}
          >
            {t("integrations.edit.sc.addAgent")}
          </button>
        </label>
        <div className="library-headers-grid">
          {s.exposedAgents.map((a, i) => (
            <div key={i} className="library-models-tier-row">
              <div className="library-form-row-quad">
                <label>{/* i18n-allow: config key */}agent_name</label>
                <input
                  type="text"
                  value={a.agentName}
                  onChange={(e) => updateAgent(i, { agentName: e.target.value })}
                  disabled={submitting}
                  /* i18n-allow: example agent name */ placeholder="researcher"
                />
                <label>{/* i18n-allow: config key */}skill_id</label>
                <input
                  type="text"
                  value={a.skillId}
                  onChange={(e) => updateAgent(i, { skillId: e.target.value })}
                  disabled={submitting}
                  placeholder={t("integrations.edit.optional")}
                />
              </div>
              <div className="library-form-row-quad">
                <label>{/* i18n-allow: config key */}skill_name</label>
                <input
                  type="text"
                  value={a.skillName}
                  onChange={(e) => updateAgent(i, { skillName: e.target.value })}
                  disabled={submitting}
                  placeholder={t("integrations.edit.optional")}
                />
                <label>{/* i18n-allow: config key */}description</label>
                <input
                  type="text"
                  value={a.description}
                  onChange={(e) =>
                    updateAgent(i, { description: e.target.value })
                  }
                  disabled={submitting}
                  placeholder={t("integrations.edit.optional")}
                />
              </div>
              <input
                type="text"
                value={a.tags}
                onChange={(e) => updateAgent(i, { tags: e.target.value })}
                disabled={submitting}
                placeholder={t("integrations.edit.sc.tagsPlaceholder")}
              />
              <input
                type="text"
                value={a.inputModes}
                onChange={(e) => updateAgent(i, { inputModes: e.target.value })}
                disabled={submitting}
                placeholder={t("integrations.edit.commaSeparated", { key: "input_modes" })}
              />
              <input
                type="text"
                value={a.outputModes}
                onChange={(e) =>
                  updateAgent(i, { outputModes: e.target.value })
                }
                disabled={submitting}
                placeholder={t("integrations.edit.commaSeparated", { key: "output_modes" })}
              />
              <button
                type="button"
                onClick={() =>
                  patch({
                    exposedAgents: s.exposedAgents.filter((_, idx) => idx !== i),
                  })
                }
                disabled={submitting}
                title={t("integrations.edit.sc.removeAgentTitle")}
              >
                {t("integrations.edit.sc.removeAgent")}
              </button>
            </div>
          ))}
        </div>
      </div>

      <div className="library-form-row">
        <label>
          {/* i18n-allow: config key */}security_schemes
          <button
            type="button"
            className="library-schema-hint-toggle"
            onClick={() =>
              patch({
                securitySchemes: [
                  ...s.securitySchemes,
                  { kind: "http", scheme: "" },
                ],
              })
            }
            disabled={submitting}
          >
            {t("integrations.edit.sc.addScheme")}
          </button>
        </label>
        <div className="library-headers-grid">
          {s.securitySchemes.map((sc, i) => (
            <div key={i} className="library-header-row">
              <select
                value={sc.kind}
                onChange={(e) => updateScheme(i, { kind: e.target.value })}
                disabled={submitting}
              >
                {["http", "apiKey", "oauth2", "mtls"].map((k) => (
                  <option key={k} value={k}>
                    {k}
                  </option>
                ))}
              </select>
              <input
                type="text"
                value={sc.scheme}
                onChange={(e) => updateScheme(i, { scheme: e.target.value })}
                disabled={submitting}
                placeholder={t("integrations.edit.sc.schemePlaceholder")}
              />
              <button
                type="button"
                onClick={() =>
                  patch({
                    securitySchemes: s.securitySchemes.filter(
                      (_, idx) => idx !== i,
                    ),
                  })
                }
                disabled={submitting}
                title={t("integrations.edit.remove")}
              >
                ×
              </button>
            </div>
          ))}
        </div>
      </div>

      <div className="library-form-row">
        <label htmlFor="int-sc-signkey">
          {/* i18n-allow: config key */}sign_with_key_env
          <span className="library-modal-field-hint"> {t("integrations.edit.sc.signKeyHint")}</span>
        </label>
        <input
          id="int-sc-signkey"
          type="text"
          value={s.signWithKeyEnv}
          onChange={(e) => patch({ signWithKeyEnv: e.target.value })}
          disabled={submitting}
          /* i18n-allow: env var name */ placeholder="LOOMCYCLE_A2A_CARD_SIGNING_KEY"
        />
      </div>
    </>
  );
}

function emptyExposedAgent(): ExposedAgentRow {
  return {
    agentName: "",
    skillId: "",
    skillName: "",
    description: "",
    tags: "",
    inputModes: "",
    outputModes: "",
  };
}

function initServerCard(def: unknown): A2AServerCardFormState {
  const provider = pickObject(def, "provider");
  const caps = pickObject(def, "capabilities");
  const exposed = pickObjectArray(def, "exposed_agents").map((e) => ({
    agentName: pickString(e, "agent_name"),
    skillId: pickString(e, "skill_id"),
    skillName: pickString(e, "skill_name"),
    description: pickString(e, "description"),
    tags: pickStringArray(e, "tags").join(", "),
    inputModes: pickStringArray(e, "input_modes").join(", "),
    outputModes: pickStringArray(e, "output_modes").join(", "),
  }));
  const schemes = pickObjectArray(def, "security_schemes").map((sc) => ({
    kind: pickString(sc, "kind") || "http",
    scheme: pickString(sc, "scheme"),
  }));
  return {
    providerOrg: pickString(provider, "organization"),
    providerUrl: pickString(provider, "url"),
    capStreaming: pickBool(caps, "streaming"),
    capPush: pickBool(caps, "push_notifications"),
    capExtended: pickBool(caps, "extended_agent_card"),
    exposedAgents: exposed.length > 0 ? exposed : [emptyExposedAgent()],
    securitySchemes: schemes,
    signWithKeyEnv: pickString(def, "sign_with_key_env"),
  };
}

function validateServerCard(s: A2AServerCardFormState, t: IntegrationEditT = englishIntegrationEditT): string | null {
  const named = s.exposedAgents.filter((a) => a.agentName.trim());
  if (named.length === 0) return t("integrations.edit.sc.err.exposed");
  if (s.signWithKeyEnv.trim() && !ENV_VAR_RE.test(s.signWithKeyEnv.trim()))
    return t("integrations.edit.sc.err.signKey", { value: s.signWithKeyEnv.trim() });
  return null;
}

function buildServerCardOverlay(
  s: A2AServerCardFormState,
  description: string,
): Record<string, unknown> {
  const ov: Record<string, unknown> = {};
  if (description.trim()) ov.description = description.trim();
  const provider: Record<string, unknown> = {};
  if (s.providerOrg.trim()) provider.organization = s.providerOrg.trim();
  if (s.providerUrl.trim()) provider.url = s.providerUrl.trim();
  if (Object.keys(provider).length > 0) ov.provider = provider;

  // All-false capabilities marshals to the zero struct server-side and is
  // ignored (inherits parent); any true value applies the block.
  ov.capabilities = {
    streaming: s.capStreaming,
    push_notifications: s.capPush,
    extended_agent_card: s.capExtended,
  };

  ov.exposed_agents = s.exposedAgents
    .filter((a) => a.agentName.trim())
    .map((a) => {
      const o: Record<string, unknown> = { agent_name: a.agentName.trim() };
      if (a.skillId.trim()) o.skill_id = a.skillId.trim();
      if (a.skillName.trim()) o.skill_name = a.skillName.trim();
      if (a.description.trim()) o.description = a.description.trim();
      const tags = parseCommaList(a.tags);
      if (tags.length > 0) o.tags = tags;
      const im = parseCommaList(a.inputModes);
      if (im.length > 0) o.input_modes = im;
      const om = parseCommaList(a.outputModes);
      if (om.length > 0) o.output_modes = om;
      return o;
    });

  const schemes = s.securitySchemes
    .filter((sc) => sc.scheme.trim() || sc.kind.trim())
    .map((sc) => ({ kind: sc.kind, scheme: sc.scheme.trim() }));
  if (schemes.length > 0) ov.security_schemes = schemes;

  if (s.signWithKeyEnv.trim()) ov.sign_with_key_env = s.signWithKeyEnv.trim();
  return ov;
}

// ===================== A2A Agent (peer) =====================

function A2AAgentFields(props: {
  state: A2AAgentFormState;
  set: (v: A2AAgentFormState) => void;
  submitting: boolean;
}) {
  const t = useIntegrationEditT();
  const { state: s, set, submitting } = props;
  const patch = (p: Partial<A2AAgentFormState>) => set({ ...s, ...p });
  const updateSkill = (i: number, p: Partial<{ id: string; required: boolean }>) => {
    const next = [...s.expectedSkills];
    next[i] = { ...next[i]!, ...p };
    patch({ expectedSkills: next });
  };
  return (
    <>
      <div className="library-form-row">
        <label>{t("integrations.edit.a2a.reachability")}</label>
        <div className="library-radio-group">
          <label>
            <input
              type="radio"
              name="int-a2a-reach"
              checked={s.reach === "card"}
              onChange={() => patch({ reach: "card" })}
              disabled={submitting}
            />{" "}
            {/* i18n-allow: config key */}agent_card_url
          </label>
          <label>
            <input
              type="radio"
              name="int-a2a-reach"
              checked={s.reach === "direct"}
              onChange={() => patch({ reach: "direct" })}
              disabled={submitting}
            />{" "}
            {/* i18n-allow: config key */}endpoint + binding
          </label>
        </div>
      </div>

      {s.reach === "card" ? (
        <div className="library-form-row">
          <label htmlFor="int-a2a-cardurl">{/* i18n-allow: config key */}agent_card_url</label>
          <input
            id="int-a2a-cardurl"
            type="text"
            value={s.agentCardUrl}
            onChange={(e) => patch({ agentCardUrl: e.target.value })}
            disabled={submitting}
            /* i18n-allow: example URL */ placeholder="https://peer.example.com/.well-known/agent-card.json"
          />
        </div>
      ) : (
        <div className="library-form-row library-form-row-quad">
          <label htmlFor="int-a2a-endpoint">{/* i18n-allow: config key */}endpoint</label>
          <input
            id="int-a2a-endpoint"
            type="text"
            value={s.endpoint}
            onChange={(e) => patch({ endpoint: e.target.value })}
            disabled={submitting}
            /* i18n-allow: example URL */ placeholder="https://peer.example.com/a2a"
          />
          <label htmlFor="int-a2a-binding">{/* i18n-allow: config key */}binding</label>
          <select
            id="int-a2a-binding"
            value={s.binding}
            onChange={(e) =>
              patch({ binding: e.target.value as A2AAgentFormState["binding"] })
            }
            disabled={submitting}
          >
            {(["jsonrpc", "grpc", "rest"] as const).map((b) => (
              <option key={b} value={b}>
                {b}
              </option>
            ))}
          </select>
        </div>
      )}

      <div className="library-form-row library-form-row-quad">
        <label htmlFor="int-a2a-scheme">{/* i18n-allow: config key */}auth.scheme</label>
        <select
          id="int-a2a-scheme"
          value={s.authScheme}
          onChange={(e) => patch({ authScheme: e.target.value })}
          disabled={submitting}
        >
          <option value="">{t("integrations.edit.none")}</option>
          {["http", "apiKey", "oauth2", "mtls"].map((k) => (
            <option key={k} value={k}>
              {k}
            </option>
          ))}
        </select>
        <label htmlFor="int-a2a-credref">{/* i18n-allow: config key */}auth.bearer_credential_ref</label>
        <input
          id="int-a2a-credref"
          type="text"
          value={s.bearerCredentialRef}
          onChange={(e) => patch({ bearerCredentialRef: e.target.value })}
          disabled={submitting}
          /* i18n-allow: example credential name */ placeholder="peer-token"
        />
      </div>

      <div className="library-form-row">
        <label>
          {/* i18n-allow: config key */}expected_skills
          <button
            type="button"
            className="library-schema-hint-toggle"
            onClick={() =>
              patch({
                expectedSkills: [
                  ...s.expectedSkills,
                  { id: "", required: false },
                ],
              })
            }
            disabled={submitting}
          >
            {t("integrations.edit.a2a.addSkill")}
          </button>
        </label>
        <div className="library-headers-grid">
          {s.expectedSkills.map((sk, i) => (
            <div key={i} className="library-header-row">
              <input
                type="text"
                value={sk.id}
                onChange={(e) => updateSkill(i, { id: e.target.value })}
                disabled={submitting}
                placeholder={t("integrations.edit.a2a.skillIdPlaceholder")}
              />
              <label>
                <input
                  type="checkbox"
                  checked={sk.required}
                  onChange={(e) => updateSkill(i, { required: e.target.checked })}
                  disabled={submitting}
                />{" "}
                {t("integrations.edit.a2a.required")}
              </label>
              <button
                type="button"
                onClick={() =>
                  patch({
                    expectedSkills: s.expectedSkills.filter(
                      (_, idx) => idx !== i,
                    ),
                  })
                }
                disabled={submitting}
                title={t("integrations.edit.remove")}
              >
                ×
              </button>
            </div>
          ))}
        </div>
      </div>

      <div className="library-form-row library-form-row-checkbox">
        <label>
          <input
            type="checkbox"
            checked={s.verifySignedCard}
            onChange={(e) => patch({ verifySignedCard: e.target.checked })}
            disabled={submitting}
          />{" "}
          {/* i18n-allow: config key */}verify_signed_card
        </label>
      </div>
    </>
  );
}

function initA2AAgent(def: unknown): A2AAgentFormState {
  const auth = pickObject(def, "auth");
  const cardURL = pickString(def, "agent_card_url");
  const endpoint = pickString(def, "endpoint");
  const bindingRaw = pickString(def, "binding");
  const skills = pickObjectArray(def, "expected_skills").map((sk) => ({
    id: pickString(sk, "id"),
    required: pickBool(sk, "required"),
  }));
  return {
    reach: endpoint || bindingRaw ? "direct" : "card",
    agentCardUrl: cardURL,
    endpoint,
    binding:
      bindingRaw === "grpc" ? "grpc" : bindingRaw === "rest" ? "rest" : "jsonrpc",
    authScheme: pickString(auth, "scheme"),
    bearerCredentialRef: pickString(auth, "bearer_credential_ref"),
    expectedSkills: skills,
    verifySignedCard: pickBool(def, "verify_signed_card"),
  };
}

function validateA2AAgent(s: A2AAgentFormState, t: IntegrationEditT = englishIntegrationEditT): string | null {
  if (s.reach === "card") {
    if (!s.agentCardUrl.trim()) return t("integrations.edit.a2a.err.cardUrlRequired");
    if (!isHTTPURL(s.agentCardUrl.trim())) return t("integrations.edit.a2a.err.cardUrlInvalid");
  } else {
    if (!s.endpoint.trim()) return t("integrations.edit.a2a.err.endpointRequired");
    if (s.binding !== "grpc" && !isHTTPURL(s.endpoint.trim())) return t("integrations.edit.a2a.err.endpointInvalid");
  }
  return null;
}

function buildA2AAgentOverlay(
  s: A2AAgentFormState,
  description: string,
): Record<string, unknown> {
  const ov: Record<string, unknown> = {};
  if (description.trim()) ov.description = description.trim();
  if (s.reach === "card") {
    ov.agent_card_url = s.agentCardUrl.trim();
  } else {
    ov.endpoint = s.endpoint.trim();
    ov.binding = s.binding;
  }
  const auth: Record<string, unknown> = {};
  if (s.authScheme.trim()) auth.scheme = s.authScheme.trim();
  if (s.bearerCredentialRef.trim())
    auth.bearer_credential_ref = s.bearerCredentialRef.trim();
  if (Object.keys(auth).length > 0) ov.auth = auth;
  const skills = s.expectedSkills
    .filter((sk) => sk.id.trim())
    .map((sk) => ({ id: sk.id.trim(), required: sk.required }));
  if (skills.length > 0) ov.expected_skills = skills;
  if (s.verifySignedCard) ov.verify_signed_card = true;
  return ov;
}

// ===================== Memory Backend =====================

function MemoryBackendFields(props: {
  state: MemoryBackendFormState;
  set: (v: MemoryBackendFormState) => void;
  submitting: boolean;
}) {
  const t = useIntegrationEditT();
  const { state: s, set, submitting } = props;
  const patch = (p: Partial<MemoryBackendFormState>) => set({ ...s, ...p });
  return (
    <>
      {/* inprocess = this instance's own store; remote = proxy an agent's
          memory to a PEER loomcycle's /v1/_memory/* (the peer embeds
          server-side). RFC CD Part B. */}
      <div className="library-form-row">
        <label>{t("integrations.edit.mb.kind")}</label>
        <div className="library-radio-group">
          <label>
            <input
              type="radio"
              name="int-mb-kind"
              checked={s.kind === "inprocess"}
              onChange={() => patch({ kind: "inprocess" })}
              disabled={submitting}
            />{" "}
            {/* i18n-allow: wire value */}inprocess
          </label>
          <label>
            <input
              type="radio"
              name="int-mb-kind"
              checked={s.kind === "remote"}
              onChange={() =>
                patch({
                  kind: "remote",
                  // shared_key_with_prefix is not valid for a remote peer (the
                  // peer search API has no key-prefix param), so drop it.
                  tenancyKind:
                    s.tenancyKind === "shared_key_with_prefix"
                      ? ""
                      : s.tenancyKind,
                })
              }
              disabled={submitting}
            />{" "}
            {t("integrations.edit.mb.remote", { value: "remote" })}
          </label>
        </div>
      </div>

      {s.kind === "remote" && (
        <>
          <div className="library-form-row">
            <label htmlFor="int-mb-baseurl">{/* i18n-allow: config key */}config.base_url</label>
            <input
              id="int-mb-baseurl"
              type="text"
              value={s.baseUrl}
              onChange={(e) => patch({ baseUrl: e.target.value })}
              disabled={submitting}
              /* i18n-allow: example URL */ placeholder="https://peer.example:8787"
            />
          </div>
          <div className="library-form-row">
            <label htmlFor="int-mb-apikeyenv">
              {/* i18n-allow: config key */}config.api_key_env
              <span className="library-modal-field-hint"> {t("integrations.edit.apiKeyEnvHint")}</span>
            </label>
            <input
              id="int-mb-apikeyenv"
              type="text"
              value={s.apiKeyEnv}
              onChange={(e) => patch({ apiKeyEnv: e.target.value })}
              disabled={submitting}
              /* i18n-allow: env var name */ placeholder="LOOMCYCLE_PEER_MEMORY_KEY"
            />
          </div>
          <div className="library-form-row">
            <label htmlFor="int-mb-apiversion">{/* i18n-allow: config key */}config.api_version</label>
            <input
              id="int-mb-apiversion"
              type="text"
              value={s.apiVersion}
              onChange={(e) => patch({ apiVersion: e.target.value })}
              disabled={submitting}
              placeholder={t("integrations.edit.optionalParen")}
            />
          </div>
        </>
      )}

      <div className="library-form-row">
        <label htmlFor="int-mb-tenancy">{/* i18n-allow: config key */}tenancy_strategy.kind</label>
        <select
          id="int-mb-tenancy"
          value={s.tenancyKind}
          onChange={(e) =>
            patch({
              tenancyKind: e.target.value as MemoryBackendFormState["tenancyKind"],
            })
          }
          disabled={submitting}
        >
          <option value="">{t("integrations.edit.default")}</option>
          <option value="key_per_tenant">{/* i18n-allow: wire value */}key_per_tenant</option>
          {/* shared_key_with_prefix has no meaning for a remote peer (its
              search API takes no key-prefix), so offer it only for inprocess. */}
          {s.kind !== "remote" && (
            <option value="shared_key_with_prefix">{/* i18n-allow: wire value */}shared_key_with_prefix</option>
          )}
        </select>
      </div>
      {s.tenancyKind === "key_per_tenant" && (
        <div className="library-form-row">
          <label htmlFor="int-mb-envpat">
            {/* i18n-allow: config key */}tenancy_strategy.env_pattern
            <span className="library-modal-field-hint"> {t("integrations.edit.envPatternHint", { token: "{tenant_id}" })}</span>
          </label>
          <input
            id="int-mb-envpat"
            type="text"
            value={s.envPattern}
            onChange={(e) => patch({ envPattern: e.target.value })}
            disabled={submitting}
            /* i18n-allow: env var pattern */ placeholder="LOOMCYCLE_MEMORY_KEY_{tenant_id}"
          />
        </div>
      )}
      {s.tenancyKind === "shared_key_with_prefix" && (
        <div className="library-form-row">
          <label htmlFor="int-mb-prefixpat">
            {/* i18n-allow: config key */}tenancy_strategy.prefix_pattern
            <span className="library-modal-field-hint"> {t("integrations.edit.mb.prefixPatternHint", { token: "{tenant_id}" })}</span>
          </label>
          <input
            id="int-mb-prefixpat"
            type="text"
            value={s.prefixPattern}
            onChange={(e) => patch({ prefixPattern: e.target.value })}
            disabled={submitting}
            /* i18n-allow: example key prefix */ placeholder="tenant/{tenant_id}/"
          />
        </div>
      )}

      <div className="library-form-row library-form-row-quad">
        <label htmlFor="int-mb-fallback">{/* i18n-allow: config key */}fallback_on_error</label>
        <select
          id="int-mb-fallback"
          value={s.fallbackOnError}
          onChange={(e) =>
            patch({
              fallbackOnError: e.target
                .value as MemoryBackendFormState["fallbackOnError"],
            })
          }
          disabled={submitting}
        >
          <option value="">{t("integrations.edit.none")}</option>
          <option value="inprocess">{/* i18n-allow: wire value */}inprocess</option>
        </select>
        <label htmlFor="int-mb-health">{/* i18n-allow: config key */}health_check_interval_seconds</label>
        <input
          id="int-mb-health"
          type="number"
          min="0"
          value={s.healthCheckIntervalSeconds}
          onChange={(e) =>
            patch({ healthCheckIntervalSeconds: e.target.value })
          }
          disabled={submitting}
          placeholder={t("integrations.edit.unset")}
        />
      </div>
    </>
  );
}

export function initMemoryBackend(def: unknown): MemoryBackendFormState {
  const tenancy = pickObject(def, "tenancy_strategy");
  const tenancyRaw = pickString(tenancy, "kind");
  const fallbackRaw = pickString(def, "fallback_on_error");
  const config = pickObject(def, "config");
  // A def persisted by an older build may say kind:mem9 (removed) — anything
  // that is not the peer-proxy "remote" normalises to the local "inprocess".
  const kind = pickString(def, "kind") === "remote" ? "remote" : "inprocess";
  return {
    kind,
    baseUrl: pickString(config, "base_url"),
    apiVersion: pickString(config, "api_version"),
    apiKeyEnv: pickString(config, "api_key_env"),
    tenancyKind:
      tenancyRaw === "key_per_tenant"
        ? "key_per_tenant"
        : tenancyRaw === "shared_key_with_prefix"
          ? "shared_key_with_prefix"
          : "",
    envPattern: pickString(tenancy, "env_pattern"),
    prefixPattern: pickString(tenancy, "prefix_pattern"),
    fallbackOnError: fallbackRaw === "inprocess" ? "inprocess" : "",
    healthCheckIntervalSeconds: pickNumStr(def, "health_check_interval_seconds"),
  };
}

export function validateMemoryBackend(
  s: MemoryBackendFormState,
  t: IntegrationEditT = englishIntegrationEditT,
): string | null {
  if (s.kind === "remote") {
    const url = s.baseUrl.trim();
    if (!url) return t("integrations.edit.mb.err.baseUrlRequired");
    let u: URL;
    try {
      u = new URL(url);
    } catch {
      return t("integrations.edit.baseUrlInvalid");
    }
    if ((u.protocol !== "http:" && u.protocol !== "https:") || !u.host) return t("integrations.edit.baseUrlNotHttp");
    if (s.tenancyKind === "shared_key_with_prefix") return t("integrations.edit.mb.err.sharedPrefixRemote");
  }
  if (
    s.tenancyKind === "key_per_tenant" &&
    s.envPattern.trim() &&
    !s.envPattern.includes("{tenant_id}")
  )
    return t("integrations.edit.envPatternToken", { token: "{tenant_id}" });
  if (
    s.tenancyKind === "shared_key_with_prefix" &&
    !s.prefixPattern.includes("{tenant_id}")
  )
    return t("integrations.edit.mb.err.prefixToken", { token: "{tenant_id}" });
  return null;
}

export function buildMemoryBackendOverlay(
  s: MemoryBackendFormState,
  description: string,
): Record<string, unknown> {
  const ov: Record<string, unknown> = {};
  if (description.trim()) ov.description = description.trim();
  ov.kind = s.kind;
  if (s.kind === "remote") {
    const config: Record<string, unknown> = { base_url: s.baseUrl.trim() };
    if (s.apiVersion.trim()) config.api_version = s.apiVersion.trim();
    if (s.apiKeyEnv.trim()) config.api_key_env = s.apiKeyEnv.trim();
    ov.config = config;
  }
  if (s.tenancyKind) {
    const ten: Record<string, unknown> = { kind: s.tenancyKind };
    if (s.tenancyKind === "key_per_tenant" && s.envPattern.trim())
      ten.env_pattern = s.envPattern.trim();
    if (s.tenancyKind === "shared_key_with_prefix" && s.prefixPattern.trim())
      ten.prefix_pattern = s.prefixPattern.trim();
    ov.tenancy_strategy = ten;
  }
  if (s.fallbackOnError) ov.fallback_on_error = s.fallbackOnError;
  const hci = posInt(s.healthCheckIntervalSeconds);
  if (hci !== null) ov.health_check_interval_seconds = hci;
  return ov;
}

// ===================== Document Source (RFC CE) =====================

function DocumentSourceFields(props: {
  state: DocumentSourceFormState;
  set: (v: DocumentSourceFormState) => void;
  submitting: boolean;
  canDeclareTrust: boolean;
}) {
  const t = useIntegrationEditT();
  const { state: s, set, submitting, canDeclareTrust } = props;
  const patch = (p: Partial<DocumentSourceFormState>) => set({ ...s, ...p });
  return (
    <>
      <div className="library-form-row">
        <label htmlFor="int-ds-baseurl">{/* i18n-allow: config key */}config.base_url</label>
        <input
          id="int-ds-baseurl"
          type="text"
          value={s.baseUrl}
          onChange={(e) => patch({ baseUrl: e.target.value })}
          disabled={submitting}
          /* i18n-allow: example URL */ placeholder="https://peer.example:8787"
        />
      </div>
      <div className="library-form-row">
        <label htmlFor="int-ds-apikeyenv">
          {/* i18n-allow: config key */}config.api_key_env
          <span className="library-modal-field-hint"> {t("integrations.edit.apiKeyEnvHint")}</span>
        </label>
        <input
          id="int-ds-apikeyenv"
          type="text"
          value={s.apiKeyEnv}
          onChange={(e) => patch({ apiKeyEnv: e.target.value })}
          disabled={submitting}
          /* i18n-allow: env var name */ placeholder="LOOMCYCLE_PEER_DOC_KEY"
        />
      </div>
      <div className="library-form-row">
        <label htmlFor="int-ds-apiversion">{/* i18n-allow: config key */}config.api_version</label>
        <input
          id="int-ds-apiversion"
          type="text"
          value={s.apiVersion}
          onChange={(e) => patch({ apiVersion: e.target.value })}
          disabled={submitting}
          placeholder={t("integrations.edit.optionalParen")}
        />
      </div>
      <div className="library-form-row">
        <label htmlFor="int-ds-tenancy">{/* i18n-allow: config key */}tenancy_strategy.kind</label>
        <select
          id="int-ds-tenancy"
          value={s.tenancyKind}
          onChange={(e) =>
            patch({
              tenancyKind: e.target
                .value as DocumentSourceFormState["tenancyKind"],
            })
          }
          disabled={submitting}
        >
          <option value="">{t("integrations.edit.default")}</option>
          <option value="key_per_tenant">{/* i18n-allow: wire value */}key_per_tenant</option>
        </select>
      </div>
      {s.tenancyKind === "key_per_tenant" && (
        <div className="library-form-row">
          <label htmlFor="int-ds-envpat">
            {/* i18n-allow: config key */}tenancy_strategy.env_pattern
            <span className="library-modal-field-hint"> {t("integrations.edit.envPatternHint", { token: "{tenant_id}" })}</span>
          </label>
          <input
            id="int-ds-envpat"
            type="text"
            value={s.envPattern}
            onChange={(e) => patch({ envPattern: e.target.value })}
            disabled={submitting}
            /* i18n-allow: env var pattern */ placeholder="LOOMCYCLE_PEER_{tenant_id}_KEY"
          />
        </div>
      )}
      {canDeclareTrust && (
        <div className="library-form-row">
          <label htmlFor="int-ds-trust">
            {t("integrations.edit.ds.trust")}
            <span className="library-modal-field-hint">
              {" "}
              {t("integrations.edit.ds.trustHint", { proposed: "proposed", asserted: "asserted" })}
            </span>
          </label>
          <select
            id="int-ds-trust"
            value={s.trust}
            onChange={(e) =>
              patch({ trust: e.target.value as DocumentSourceFormState["trust"] })
            }
            disabled={submitting}
          >
            <option value="proposed">{t("integrations.edit.ds.proposedDefault", { value: "proposed" })}</option>
            <option value="asserted">{/* i18n-allow: wire value */}asserted</option>
          </select>
        </div>
      )}
    </>
  );
}

export function initDocumentSource(def: unknown): DocumentSourceFormState {
  const config = pickObject(def, "config");
  const tenancy = pickObject(def, "tenancy_strategy");
  return {
    baseUrl: pickString(config, "base_url"),
    apiVersion: pickString(config, "api_version"),
    apiKeyEnv: pickString(config, "api_key_env"),
    tenancyKind:
      pickString(tenancy, "kind") === "key_per_tenant" ? "key_per_tenant" : "",
    envPattern: pickString(tenancy, "env_pattern"),
    trust: pickString(def, "trust") === "asserted" ? "asserted" : "proposed",
  };
}

export function validateDocumentSource(
  s: DocumentSourceFormState,
  t: IntegrationEditT = englishIntegrationEditT,
): string | null {
  const url = s.baseUrl.trim();
  if (!url) return t("integrations.edit.ds.err.baseUrlRequired");
  let u: URL;
  try {
    u = new URL(url);
  } catch {
    return t("integrations.edit.baseUrlInvalid");
  }
  if ((u.protocol !== "http:" && u.protocol !== "https:") || !u.host) return t("integrations.edit.baseUrlNotHttp");
  if (
    s.tenancyKind === "key_per_tenant" &&
    s.envPattern.trim() &&
    !s.envPattern.includes("{tenant_id}")
  )
    return t("integrations.edit.envPatternToken", { token: "{tenant_id}" });
  return null;
}

export function buildDocumentSourceOverlay(
  s: DocumentSourceFormState,
  description: string,
  canDeclareTrust = false,
): Record<string, unknown> {
  const ov: Record<string, unknown> = {};
  if (description.trim()) ov.description = description.trim();
  const config: Record<string, unknown> = { base_url: s.baseUrl.trim() };
  if (s.apiVersion.trim()) config.api_version = s.apiVersion.trim();
  if (s.apiKeyEnv.trim()) config.api_key_env = s.apiKeyEnv.trim();
  ov.config = config;
  if (s.tenancyKind) {
    const ten: Record<string, unknown> = { kind: s.tenancyKind };
    if (s.envPattern.trim()) ten.env_pattern = s.envPattern.trim();
    ov.tenancy_strategy = ten;
  }
  // Always explicit: a fork inherits its parent's trust, so a caller who may
  // not declare asserted forks a trusted source as proposed rather than being
  // refused.
  ov.trust = canDeclareTrust ? s.trust : "proposed";
  return ov;
}

// ===================== shared KV-rows editor =====================

function KVRows(props: {
  label: string;
  hint: string;
  rows: KV[];
  setRows: (v: KV[]) => void;
  keyPlaceholder: string;
  valuePlaceholder: string;
  submitting: boolean;
}) {
  const t = useIntegrationEditT();
  const update = (i: number, p: Partial<KV>) => {
    const next = [...props.rows];
    next[i] = { ...next[i]!, ...p };
    props.setRows(next);
  };
  return (
    <div className="library-form-row">
      <label>
        {props.label}
        <span className="library-modal-field-hint"> — {props.hint}</span>
        <button
          type="button"
          className="library-schema-hint-toggle"
          onClick={() => props.setRows([...props.rows, { key: "", value: "" }])}
          disabled={props.submitting}
        >
          {t("integrations.edit.addRow")}
        </button>
      </label>
      <div className="library-headers-grid">
        {props.rows.map((r, i) => (
          <div key={i} className="library-header-row">
            <input
              type="text"
              placeholder={props.keyPlaceholder}
              value={r.key}
              onChange={(e) => update(i, { key: e.target.value })}
              disabled={props.submitting}
            />
            <input
              type="text"
              placeholder={props.valuePlaceholder}
              value={r.value}
              onChange={(e) => update(i, { value: e.target.value })}
              disabled={props.submitting}
            />
            <button
              type="button"
              onClick={() =>
                props.setRows(props.rows.filter((_, idx) => idx !== i))
              }
              disabled={props.submitting}
              title={t("integrations.edit.remove")}
            >
              ×
            </button>
          </div>
        ))}
      </div>
    </div>
  );
}

// ===================== constants + helpers =====================

// The dialog's title per kind: whole phrases, so a language can decline the
// family's name after the verb.
const CREATE_TITLE = {
  webhook: "integrations.edit.title.create.webhook",
  "a2a-server-card": "integrations.edit.title.create.a2a-server-card",
  "a2a-agent": "integrations.edit.title.create.a2a-agent",
  "memory-backend": "integrations.edit.title.create.memory-backend",
  "document-source": "integrations.edit.title.create.document-source",
} as const satisfies Record<IntegrationKind, string>;

const FORK_TITLE = {
  webhook: "integrations.edit.title.fork.webhook",
  "a2a-server-card": "integrations.edit.title.fork.a2a-server-card",
  "a2a-agent": "integrations.edit.title.fork.a2a-agent",
  "memory-backend": "integrations.edit.title.fork.memory-backend",
  "document-source": "integrations.edit.title.fork.document-source",
} as const satisfies Record<IntegrationKind, string>;

// i18n-allow: example names (identifiers). A definition name is ASCII by rule
// ([A-Za-z0-9_-]), so these examples stay English in every language.
const INTEGRATION_NAME_PLACEHOLDER: Record<IntegrationKind, string> = {
  webhook: "github-push",
  "a2a-server-card": "my-card",
  "a2a-agent": "peer-researcher",
  "memory-backend": "team-memory",
  "document-source": "peer-docs",
};

const KIND_TO_SUBSTRATE: Record<IntegrationKind, SubstrateKind> = {
  webhook: "webhookdef",
  "a2a-server-card": "a2aservercarddef",
  "a2a-agent": "a2aagentdef",
  "memory-backend": "memorybackenddef",
  "document-source": "documentsourcedef",
};

function pickString(def: unknown, key: string): string {
  if (!def || typeof def !== "object") return "";
  const v = (def as Record<string, unknown>)[key];
  return typeof v === "string" ? v : "";
}

function pickBool(def: unknown, key: string): boolean {
  if (!def || typeof def !== "object") return false;
  return (def as Record<string, unknown>)[key] === true;
}

function pickNumStr(def: unknown, key: string): string {
  if (!def || typeof def !== "object") return "";
  const v = (def as Record<string, unknown>)[key];
  return typeof v === "number" && Number.isFinite(v) ? String(v) : "";
}

function pickStringArray(def: unknown, key: string): string[] {
  if (!def || typeof def !== "object") return [];
  const v = (def as Record<string, unknown>)[key];
  if (!Array.isArray(v)) return [];
  return v.filter((x): x is string => typeof x === "string");
}

function pickObject(def: unknown, key: string): unknown {
  if (!def || typeof def !== "object") return undefined;
  const v = (def as Record<string, unknown>)[key];
  return v && typeof v === "object" && !Array.isArray(v) ? v : undefined;
}

function pickObjectArray(def: unknown, key: string): unknown[] {
  if (!def || typeof def !== "object") return [];
  const v = (def as Record<string, unknown>)[key];
  return Array.isArray(v) ? v.filter((x) => x && typeof x === "object") : [];
}

function kvFromMap(def: unknown, key: string): KV[] {
  if (!def || typeof def !== "object") return [];
  const v = (def as Record<string, unknown>)[key];
  if (!v || typeof v !== "object" || Array.isArray(v)) return [];
  return Object.entries(v as Record<string, unknown>)
    .filter(([, val]) => typeof val === "string")
    .map(([k, val]) => ({ key: k, value: val as string }));
}

function mapFromKV(rows: KV[]): Record<string, string> {
  const out: Record<string, string> = {};
  for (const { key, value } of rows) {
    const k = key.trim();
    if (k) out[k] = value;
  }
  return out;
}

function parseCommaList(s: string): string[] {
  return s
    .split(",")
    .map((t) => t.trim())
    .filter((t) => t.length > 0);
}

// posInt returns a positive integer or null for empty/zero/invalid — so
// the overlay omits the field (substrate inherits parent / default).
function posInt(s: string): number | null {
  const t = s.trim();
  if (t === "") return null;
  const n = Number(t);
  return Number.isFinite(n) && Number.isInteger(n) && n > 0 ? n : null;
}

function isHTTPURL(s: string): boolean {
  try {
    const u = new URL(s);
    return u.protocol === "http:" || u.protocol === "https:";
  } catch {
    return false;
  }
}

// explainServerError unwraps the jsonFetch "<status>: {tool_refused JSON}"
// message and maps known substrings to friendlier text. Mirrors
// LibraryEditModal.explainServerError but with the integration families'
// refusal phrasings; kept local to avoid touching the shipped modal.
function explainServerError(e: unknown, t: IntegrationEditT): string {
  const raw = e instanceof Error ? e.message : String(e);
  const jsonIdx = raw.indexOf("{");
  let inner = raw;
  if (jsonIdx >= 0) {
    try {
      const parsed = JSON.parse(raw.slice(jsonIdx));
      if (parsed && typeof parsed.error === "string") inner = parsed.error;
    } catch {
      // not JSON / truncated — fall through with raw
    }
  }
  if (inner.includes("matches a static cfg.")) return t("integrations.edit.server.static");
  if (inner.includes("has neither a DB version nor a static")) return t("integrations.edit.server.noVersion");
  if (inner.includes("not configured (no Store backend)")) return t("integrations.edit.server.noStore");
  if (inner.includes("not configured (no Config")) return t("integrations.edit.server.noConfig");
  // Webhook / A2A / memory-backend validator phrasings are already
  // human-readable; surface them verbatim.
  return inner || raw;
}
