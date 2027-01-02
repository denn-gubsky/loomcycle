package webhook

import (
	"log/slog"
	"regexp"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// credentialsPrefix is the payload-mapping target namespace that overlays
// resolved credentials. A mapping key "user_credentials.GITHUB_TOKEN"
// projects a value from the request body into the GITHUB_TOKEN credential.
const credentialsPrefix = "user_credentials."

// metadataPrefix is the payload-mapping target namespace that routes a body
// field into the run's UNTRUSTED PayloadMetadata. A mapping key
// "run_metadata.repo" projects $.repository.full_name into payload_metadata.repo,
// which the agent receives fenced (LLM: <run_metadata> block; code-js:
// input.payload_metadata). Distinct from the static, TRUSTED w.Metadata.
const metadataPrefix = "run_metadata."

// collectPrefixed returns the projected fields whose target begins with prefix,
// re-keyed by the name after the prefix. Empty names and empty VALUES are
// skipped: projectPayload records an absent optional path as "" (and in
// MissingKeys), and a missing optional field must not surface as a real
// {name:""} entry — neither a blanked credential nor a phantom metadata key.
// Shared by the user_credentials.* and run_metadata.* projection passes so the
// two namespaces can't drift in scan/skip semantics. Returns nil when empty.
func collectPrefixed(fields map[string]string, prefix string) map[string]string {
	var out map[string]string
	for target, val := range fields {
		if !strings.HasPrefix(target, prefix) {
			continue
		}
		name := strings.TrimPrefix(target, prefix)
		if name == "" || val == "" {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[name] = val
	}
	return out
}

// payloadCredentialRef returns the name of a user_credentials.<name> value
// projected from the payload that is, or holds, a stored-credential
// reference ($cred:<name>, $ghapp:<name>, $oauth:<name>), and true; "" and
// false when there is none. Only a definition's author may name a stored
// credential: the MCP client and the A2A tool resolve a reference wherever
// it appears in a credential, so a sender that put one in its body would
// choose which of the tenant's secrets is sent.
func payloadCredentialRef(fields map[string]string) (string, bool) {
	var names []string
	for name, val := range collectPrefixed(fields, credentialsPrefix) {
		if credential.HasAnyRef(val) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "", false
	}
	sort.Strings(names) // one stable name for the log
	return names[0], true
}

// deliveryLabelRe is the shape a delivery id must have to be passed to a run:
// a UUID (what GitHub, Gitea and GitLab send), a hex digest (the body-hash id
// is "sha256:<hex>") or a number. The id is the sender's unsigned header, and
// the run reads its metadata as trusted — an LLM agent as trusted prompt text
// — so a token of letters, which can spell an instruction, is left out with
// anything else.
var deliveryLabelRe = regexp.MustCompile(`^(?:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|(?:sha256:)?[0-9a-fA-F]{1,64}|[0-9]{1,20})$`)

// withWebhookMetadata returns meta (the definition's trusted metadata) with
// config.WebhookMetadataKey set to what the receiver knows of the delivery:
// {provider, event, delivery_id} (RFC EK §8). Only for a definition that
// lists events — the event is put there after the signed body was found to
// have its shape — so a definition without events keeps its metadata as it
// was. meta is copied, never written: it is the definition's own map.
//
// delivery_id is a label, not proof of anything: the forge does not sign it.
func withWebhookMetadata(meta map[string]any, wd config.Webhook, event, did string) map[string]any {
	if len(wd.Events) == 0 || event == "" {
		return meta
	}
	wh := map[string]any{"event": event}
	if wd.Provider != "" {
		wh["provider"] = wd.Provider
	}
	if deliveryLabelRe.MatchString(did) {
		wh["delivery_id"] = did
	}
	out := make(map[string]any, len(meta)+1)
	for k, v := range meta {
		out[k] = v
	}
	out[config.WebhookMetadataKey] = wh
	return out
}

// effectiveGoal returns the text that becomes the agent's single
// `webhook_payload` segment.
//
//   - If the def declares a `goal` target in payload_mapping, that projected
//     value is used verbatim — the operator chose WHICH field is the goal, and
//     it is respected even when it resolves empty (their explicit choice).
//   - Otherwise the agent receives the RAW signed body (F28). Without this, a
//     webhook with no `goal` mapping spawned the agent with an empty payload and
//     it silently no-op'd — the opposite of the GitHub-pattern expectation that
//     "the agent receives the event". projectPayload already validated RawBody as
//     JSON, so it is deterministic, safe text; it is still fenced as an
//     untrusted-block by the caller (the value is attacker-influenceable).
//
// Indexing a nil PayloadMapping is safe (zero value, mapped=false).
func effectiveGoal(w config.Webhook, proj projectResult) string {
	if _, mapped := w.PayloadMapping["goal"]; mapped {
		return proj.Fields["goal"]
	}
	return string(proj.RawBody)
}

// actsAsUser names the webhook on the runs it starts as their users; nil when
// it does not (act_as_user).
func actsAsUser(name string, w config.Webhook) *runner.ActsAsUser {
	if !w.ActAsUser {
		return nil
	}
	return &runner.ActsAsUser{Trigger: "webhook:" + name, DefID: w.DefID}
}

// buildRunInput converts a resolved webhook Def + projected payload into the
// RunInput the runner consumes. It MIRRORS the scheduler's buildRunInput
// credential pattern (env-allowlist gate over user_credentials_from_env)
// and ADDS the webhook-specific rule: a payload_mapping target under
// `user_credentials.<name>` overlays the env-resolved value, and the
// PAYLOAD WINS. Rationale: the webhook payload is the live, per-delivery
// secret (e.g. a per-call token the sender minted), whereas the env var is
// the static fallback; the more specific source should override.
//
// envAllowlist is credentialEnv's answer for this webhook: the operator lists,
// plus a yaml webhook's own names.
//
// getenv is injected so tests drive the env branches deterministically.
// logger may be nil (nothing is logged).
func buildRunInput(name string, w config.Webhook, proj projectResult, envAllowlist map[string]bool, getenv func(string) string, logger *slog.Logger) runner.RunInput {
	creds := make(map[string]string)

	// 1. Env-resolved credentials, gated by the allowlist (scheduler parity).
	for k, envName := range w.UserCredentialsFromEnv {
		// loomcycle's own secrets are never handed to a run, whatever a list says.
		if config.IsInfraSecretEnv(envName) {
			if logger != nil {
				logger.Warn("webhook: env var for credential key is one of loomcycle's own secrets — skipping", "webhook", name, "def_id", w.DefID, "env_var", envName, "credential_key", k)
			}
			continue
		}
		if !envAllowlist[envName] {
			if logger != nil {
				logger.Warn("webhook: env var for credential key is not in the allowlist, or verifies a yaml webhook's deliveries — skipping", "webhook", name, "def_id", w.DefID, "env_var", envName, "credential_key", k)
			}
			continue
		}
		v := getenv(envName)
		if v == "" {
			if logger != nil {
				logger.Warn("webhook: env var for credential key is empty — skipping", "webhook", name, "def_id", w.DefID, "env_var", envName, "credential_key", k)
			}
			continue
		}
		creds[k] = v
	}

	// 1b. Fork-time explicit credentials (RFC F, ScheduleDef parity) override
	//     the env-resolved value. The payload overlay (step 2) still wins over
	//     these, preserving "the live per-delivery token is most specific".
	//     Precedence: env-resolved < fork-time user_credentials < payload.
	for k, v := range w.UserCredentials {
		if v == "" {
			continue
		}
		creds[k] = v
	}

	// 2. Payload overlay: user_credentials.<name> mapping targets win over the
	//    env-resolved + fork-time value for the same key. collectPrefixed skips
	//    empty projected values, so an absent optional path does NOT clobber a
	//    prior source (a missing optional field shouldn't blank the fallback).
	for name, val := range collectPrefixed(proj.Fields, credentialsPrefix) {
		if _, had := creds[name]; had && logger != nil {
			logger.Info("webhook: credential key has both a non-payload source + payload source — payload value wins", "credential_key", name)
		}
		creds[name] = val
	}

	// Non-secret payload metadata: payload_mapping targets under
	// `run_metadata.<name>` are projected from the (signed) inbound body —
	// attacker-influenceable, so UNTRUSTED. Collected from the otherwise-
	// discarded projection targets (empties skipped, like credentials) and
	// fenced downstream.
	var payloadMeta map[string]any
	if m := collectPrefixed(proj.Fields, metadataPrefix); len(m) > 0 {
		payloadMeta = make(map[string]any, len(m))
		for name, val := range m {
			payloadMeta[name] = val
		}
	}

	goal := effectiveGoal(w, proj)
	seg := loop.PromptSegment{
		Role: "user",
		Content: []loop.PromptContentBlock{
			// The goal is projected from an EXTERNAL, attacker-influenceable
			// webhook payload (a PR title, an issue body, a commit message).
			// Wrap it as an untrusted-block so the loop fences it in
			// <untrusted> tags before the model sees it — the operator's
			// payload_mapping chooses WHICH field becomes the goal, but the
			// VALUE is not trusted. (Contrast the scheduler, which uses
			// trusted-text: its prompt is operator-authored static text, not
			// live external input.) This is the prompt-injection boundary for
			// webhook-triggered runs.
			{Type: "untrusted-block", Kind: "webhook_payload", Text: goal},
		},
	}

	return runner.RunInput{
		Agent:    w.Agent,
		Segments: []loop.PromptSegment{seg},
		// UserID is projected from the EXTERNAL, attacker-influenceable payload
		// when the operator maps it (attribution / on_complete scope).
		//
		// UserTier is PINNED from the STATIC def `w` — NEVER from the payload:
		// it selects the provider/model policy (cost), so a signed sender must
		// not be able to pick the most expensive tier. A payload-mapped
		// user_tier is deliberately ignored here (load-time warning flags it).
		// deliverSpawn still rejects an unknown w.UserTier (typo guard).
		UserID:          proj.Fields["user_id"],
		UserTier:        w.UserTier,
		UserCredentials: creds,
		// A "$cred:<name>" reference from the def, never from the payload,
		// and never opened here: the MCP client resolves it for each
		// request, for that server's URL.
		UserBearer: w.UserBearer,
		// The run's user can come from the delivery, so a $cred: it resolves
		// is never looked up in that user's own scope — unless an admin let
		// this webhook act as its users.
		CredentialsNoUserScope: !w.ActAsUser,
		ActsAsUser:             actsAsUser(name, w),
		// RFC IK: a run with no person behind it, so a parent in its tree may
		// lend a child its credentials.
		LendEligible: !w.ActAsUser,
		// Metadata is the static, operator-authored def blob → TRUSTED.
		// PayloadMetadata is projected from the inbound body → UNTRUSTED.
		Metadata:        w.Metadata,
		PayloadMetadata: payloadMeta,
		// TenantID picks which tenant's agents/skills/MCP resolve and whose
		// memory/runs the spawned run is isolated to. SECURITY: it comes from
		// the STATIC def `w` ONLY — NEVER from proj.Fields (the signed-but-
		// attacker-influenceable payload). There is deliberately no
		// payload_mapping / run_metadata path for tenant (RFC N follow-up).
		TenantID: w.TenantID,
		// RFC AX: the captured operator-key restriction — no principal is on ctx
		// at delivery time, so the def's captured bit is authority (anti-bypass).
		OperatorKeyRestricted: w.OperatorKeyRestricted,
		// RFC BX P2b: the captured isolation bit — same anti-bypass rationale as
		// OperatorKeyRestricted (no principal at delivery time).
		Isolated: w.Isolated,
		// RFC EZ §1.5: the def author's access-control set, compiled as it
		// stands at this delivery, narrows the run; the two bits above stay as
		// the fallback for a def that records no owner (a yaml webhook).
		ACLOwner: w.ACLOwner,
		// IdempotencyKey is set by the caller (deliverSpawn) to the
		// webhook-scoped delivery key (dedupKey), keeping this builder's
		// signature focused on the Def + projected payload. See RFC H Decision 10 "Layer 2".
	}
}
