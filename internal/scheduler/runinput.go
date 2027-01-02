package scheduler

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// scheduleDef is the wire shape the sweeper unmarshals from
// store.ScheduleDueRow.Definition. It mirrors mergedScheduleDef in
// internal/tools/builtin (write side) + lookup.SubstrateScheduleDef
// (read adapter side); the drift test in the builtin package pins
// parity so a field added on either side without the matching
// addition here fails CI loudly.
//
// We re-declare the shape here (vs importing the builtin's
// mergedScheduleDef) to avoid a builtin → scheduler dependency
// cycle: builtin's ScheduleDef tool already imports the store, and
// the scheduler imports the store + runner. A shared canonical type
// would require a new shared package; the duplication is small
// enough that locking it with the drift test is cheaper.
type scheduleDef struct {
	// Delivery / Channel are the RFC CY tick target: "" / "run" invokes the
	// agent, "channel" publishes and starts no run.
	Delivery               string              `json:"delivery,omitempty"`
	Channel                string              `json:"channel,omitempty"`
	Agent                  string              `json:"agent,omitempty"`
	Prompt                 []schedulePromptSeg `json:"prompt,omitempty"`
	Schedule               string              `json:"schedule,omitempty"`
	UserTierSchedules      map[string]string   `json:"user_tier_schedules,omitempty"`
	RequiredCredentials    []string            `json:"required_credentials,omitempty"`
	Timezone               string              `json:"timezone,omitempty"`
	Enabled                *bool               `json:"enabled,omitempty"`
	CatchUpMax             int                 `json:"catch_up_max,omitempty"`
	MaxFires               int                 `json:"max_fires,omitempty"`          // RFC S / F36 lifetime cap
	ConcurrencyPolicy      string              `json:"concurrency_policy,omitempty"` // forbid (default) | allow | replace
	UserID                 string              `json:"user_id,omitempty"`
	UserCredentials        map[string]string   `json:"user_credentials,omitempty"`
	UserCredentialsFromEnv map[string]string   `json:"user_credentials_from_env,omitempty"`
	UserBearer             string              `json:"user_bearer,omitempty"`
	UserTier               string              `json:"user_tier,omitempty"`
	OnComplete             []scheduleHook      `json:"on_complete,omitempty"`
	Metadata               map[string]any      `json:"metadata,omitempty"`
	TenantID               string              `json:"tenant_id,omitempty"`
	// OperatorKeyRestricted is the RFC AX bit captured on the def at authoring;
	// copied into RunInput so the fired run keeps the creator's restriction.
	OperatorKeyRestricted bool `json:"operator_key_restricted,omitempty"`
	// Isolated is the RFC BX P2b confinement bit captured on the def at authoring;
	// copied into RunInput so the fired run keeps the creator's confinement.
	Isolated bool `json:"isolated,omitempty"`
	// ACLOwner is the author whose access-control set binds each fire (RFC EZ
	// §1.5), captured on the def; copied into RunInput, where RunOnce compiles
	// its current set. nil (a yaml row, an older def) fires as before.
	ACLOwner *authz.SubjectRef `json:"acl_owner,omitempty"`
	// UserScopeCredentials is captured when the def is written: its author
	// was an operator, or wrote it for themselves (user_id is theirs). Only
	// then does a fired run's $cred: resolve in user_id's own scope.
	UserScopeCredentials bool `json:"user_scope_credentials,omitempty"`
	// staticRow marks a def bootstrapped from the operator's yaml: written
	// by the operator, so it may act as any user. Set by fireOne, never read
	// from the body.
	staticRow bool
	// rowName / rowDefID name the def in a log line. Set by fireOne, never read
	// from the body.
	rowName, rowDefID string
	// CaptureDisabled marks a def restored from a snapshot without its
	// literal credentials. fireOne treats it as disabled even if `enabled`
	// says otherwise: a schedule must not fire without the credentials it was
	// authored with, whichever path wrote the body.
	CaptureDisabled *scheduleCaptureDisabled `json:"capture_disabled,omitempty"`
	// Team / Vars / Input are the delivery=team target: the team whose walk a
	// tick starts, its variable values (literals) and its input.
	Team  string            `json:"team,omitempty"`
	Vars  map[string]string `json:"vars,omitempty"`
	Input string            `json:"input,omitempty"`
	// DocumentSync is the delivery=sync target (RFC IC P4).
	DocumentSync *config.TriggerDocumentSync `json:"document_sync,omitempty"`
	// OperatorLayer is the server-stamped bit saying the def was written, with
	// no tenant, by a caller holding operator authority. Only such a def (or a
	// row bootstrapped from the operator's yaml) may run a consolidation fan-out
	// across every tenant — see operatorLayerFanout.
	OperatorLayer bool `json:"operator_layer,omitempty"`
}

// scheduleCaptureDisabled mirrors mergedScheduleCaptureDisabled.
type scheduleCaptureDisabled struct {
	StrippedCredentials []string `json:"stripped_credentials,omitempty"`
}

type schedulePromptSeg struct {
	Role    string                  `json:"role,omitempty"`
	Content []schedulePromptContent `json:"content,omitempty"`
}

type schedulePromptContent struct {
	Type string `json:"type,omitempty"`
	Text string `json:"text,omitempty"`
	Kind string `json:"kind,omitempty"`
}

// scheduleHook mirrors mergedScheduleHook on the substrate side. Three
// closed-set kinds: channel.publish / mcp.call / memory.set. Anything
// else is refused at validation time on the write side; the sweeper
// re-validates defensively in dispatch.go.
type scheduleHook struct {
	Kind    string                 `json:"kind,omitempty"`
	Channel string                 `json:"channel,omitempty"`
	Server  string                 `json:"server,omitempty"`
	Tool    string                 `json:"tool,omitempty"`
	Scope   string                 `json:"scope,omitempty"`
	Key     string                 `json:"key,omitempty"`
	Args    map[string]interface{} `json:"args,omitempty"`
	Payload map[string]interface{} `json:"payload,omitempty"`
	// IncludeResult: channel.publish adds the run's answer (RFC HR D17).
	IncludeResult bool `json:"include_result,omitempty"`
}

// namesStoredCredential reports whether a credentials map holds a $cred:,
// $ghapp: or $oauth: reference, which resolves by scope. A prefix match, wider
// than the reference grammar, so it errs toward seeing one.
func namesStoredCredential(creds map[string]string) bool {
	for _, v := range creds {
		if strings.Contains(v, "$cred:") || strings.Contains(v, "$ghapp:") || strings.Contains(v, "$oauth:") {
			return true
		}
	}
	return false
}

// unmarshalDef converts the store-side JSON body into the runtime
// shape. Returns a typed error so the sweeper can record the def
// as "failed" rather than crash on a malformed row.
func unmarshalDef(body []byte) (scheduleDef, error) {
	var def scheduleDef
	if err := json.Unmarshal(body, &def); err != nil {
		return scheduleDef{}, fmt.Errorf("decode schedule definition: %w", err)
	}
	// RFC CY: a channel tick has no agent BY DESIGN — the requirement is
	// per-delivery, not universal. Keeping the check here (rather than
	// dropping it) means a run-delivery def with no agent still fails at
	// decode, where the sweeper records it as a def problem instead of
	// discovering it inside the runner.
	switch def.Delivery {
	case "channel":
		if def.Channel == "" {
			return def, fmt.Errorf("schedule definition has delivery=channel but no `channel` field")
		}
	case "team":
		if def.Team == "" {
			return def, fmt.Errorf("schedule definition has delivery=team but no `team` field")
		}
	case "sync":
		if err := config.CheckTriggerDocumentSync(def.DocumentSync); err != nil {
			return def, fmt.Errorf("schedule definition has delivery=sync: %w", err)
		}
	case "", "run":
		if def.Agent == "" {
			return def, fmt.Errorf("schedule definition missing required `agent` field")
		}
	default:
		// Both write paths refuse an unknown delivery, so a row carrying one
		// should not exist. Refusing it HERE anyway is the fail-closed
		// direction: with a default-run fallthrough, a delivery this sweeper
		// does not understand would quietly fire the agent — the loudest
		// possible action taken because of a value nobody could interpret.
		return def, fmt.Errorf("schedule definition has unknown delivery %q (want run, channel, team or sync)", def.Delivery)
	}
	return def, nil
}

// buildTeamWalkInput is buildRunInput's twin for a team tick: the same
// identity fields from the same places, for a walk instead of a run.
//
// Every one of them comes from the def. TenantID is where the walk executes
// and the only tenant its team is looked up in; the two bits are the author's
// captured confinement, the only authority there is with no principal on a
// tick. The agent-run fields (prompt, credentials, tier, metadata) have no
// counterpart — a team tick is refused them when it is written.
func buildTeamWalkInput(def scheduleDef) runner.TeamWalkInput {
	return runner.TeamWalkInput{
		Team:                  def.Team,
		Vars:                  def.Vars,
		Input:                 def.Input,
		TenantID:              def.TenantID,
		UserID:                def.UserID,
		OperatorKeyRestricted: def.OperatorKeyRestricted,
		Isolated:              def.Isolated,
		// As buildRunInput: only a def whose author could act as user_id
		// resolves in its scope.
		CredentialsNoUserScope: !(def.UserScopeCredentials || def.staticRow),
		// RFC EZ §1.5: the author's set, as buildRunInput carries it for an
		// agent tick, binds the walk and every member it spawns.
		ACLOwner: def.ACLOwner,
	}
}

// buildRunInput converts a unmarshaled schedule definition into the
// RunInput the runner consumes. Credential resolution happens here:
// the def's `user_credentials` map (explicit fork-time values) is
// merged with `user_credentials_from_env` (resolved against os.Getenv).
// Explicit values win when both are set for the same key, with a
// warning logged via the supplied logger.
//
// envAllowlist gates which env vars are readable. Operators who set
// LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST gate this; the empty allowlist
// (default) means UserCredentialsFromEnv is ignored entirely — a
// safe-by-default posture that requires opt-in to surface env-var
// values to scheduled runs.
func buildRunInput(def scheduleDef, envAllowlist map[string]bool, logger *slog.Logger) runner.RunInput {
	creds := make(map[string]string)
	for k, envName := range def.UserCredentialsFromEnv {
		// A ScheduleDef fork drops a key by storing an empty name for it.
		if envName == "" {
			continue
		}
		// loomcycle's own secrets are never handed to a run, whatever a list says.
		if config.IsInfraSecretEnv(envName) {
			if logger != nil {
				logger.Warn("scheduler: env var for credential key is one of loomcycle's own secrets — skipping", "schedule", def.rowName, "def_id", def.rowDefID, "env_var", envName, "credential_key", k)
			}
			continue
		}
		if !envAllowlist[envName] {
			if logger != nil {
				logger.Warn("scheduler: env var for credential key is not in the allowlist, or verifies a yaml webhook's deliveries — skipping", "schedule", def.rowName, "def_id", def.rowDefID, "env_var", envName, "credential_key", k)
			}
			continue
		}
		v := os.Getenv(envName)
		if v == "" {
			if logger != nil {
				logger.Warn("scheduler: env var for credential key is empty — skipping", "schedule", def.rowName, "def_id", def.rowDefID, "env_var", envName, "credential_key", k)
			}
			continue
		}
		creds[k] = v
	}
	for k, v := range def.UserCredentials {
		if _, hadEnv := creds[k]; hadEnv && logger != nil {
			logger.Warn("scheduler: credential key has both explicit + env source — explicit value wins", "credential_key", k)
		}
		creds[k] = v
	}

	segs := make([]loop.PromptSegment, 0, len(def.Prompt))
	for _, p := range def.Prompt {
		out := loop.PromptSegment{Role: p.Role}
		for _, c := range p.Content {
			out.Content = append(out.Content, loop.PromptContentBlock{
				Type: c.Type,
				Text: c.Text,
				Kind: c.Kind,
			})
		}
		segs = append(segs, out)
	}

	return runner.RunInput{
		Agent:           def.Agent,
		Segments:        segs,
		UserID:          def.UserID,
		UserTier:        def.UserTier,
		UserCredentials: creds,
		// A "$cred:<name>" reference, never opened here: the MCP client
		// resolves it for each request, for that server's URL.
		UserBearer: def.UserBearer,
		// Only a def whose author could act as user_id resolves in its scope.
		CredentialsNoUserScope: !(def.UserScopeCredentials || def.staticRow),
		// RFC IK: such a run has no person behind it; it may lend.
		LendEligible: !(def.UserScopeCredentials || def.staticRow),
		// Non-secret, operator-authored → TRUSTED. The scheduler has no
		// external inbound body, so there is no PayloadMetadata here.
		Metadata: def.Metadata,
		// TenantID comes from the def ONLY (operator-authored) — the run
		// executes as this tenant, resolving its agents/skills/MCP and
		// isolating memory/runs. "" = shared/default (RFC N follow-up).
		TenantID: def.TenantID,
		// RFC AX: carry the captured operator-key restriction into the run — no
		// principal is on ctx at fire time, so the def's captured bit is authority.
		OperatorKeyRestricted: def.OperatorKeyRestricted,
		// RFC BX P2b: carry the captured isolation bit into the run — same
		// no-principal-at-fire-time rationale as OperatorKeyRestricted.
		Isolated: def.Isolated,
		// RFC EZ §1.5: the author's access-control set, compiled as it stands
		// at this fire, narrows the run; the two bits above stay as the
		// fallback for a def that records no owner.
		ACLOwner: def.ACLOwner,
	}
}
