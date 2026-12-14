package config

import (
	"fmt"
	"strings"
)

// A schedule or a webhook with `delivery: sync` syncs a bound document, or a
// bound folder, instead of starting an agent run (RFC IC P4, 3.7). The target
// is the definition's, never the payload's: which scope, which document or
// folder, and the direction. Whether the target is bound is known only when
// the trigger fires; the sync then asks every check a caller's op=sync asks.

// TriggerDocumentSync is a `delivery: sync` target.
type TriggerDocumentSync struct {
	// Scope is "tenant" or "user". A user-scope sync reaches the definition
	// author's own user scope (a yaml definition, which has no author: its
	// user_id's).
	Scope string `json:"scope,omitempty" yaml:"scope"`
	// DocumentID names a bound document; UnderPath a bound folder. Exactly
	// one.
	DocumentID string `json:"document_id,omitempty" yaml:"document_id"`
	UnderPath  string `json:"under_path,omitempty" yaml:"under_path"`
	// Direction is pull, push or both; "" runs the binding's own.
	Direction string `json:"direction,omitempty" yaml:"direction"`
	// AuthorGrant is the document_sync grant (pull, push) the definition's
	// writer held when it wrote the definition in a run. Server authority:
	// the def tools stamp it on every write, whatever an overlay sends, and
	// yaml cannot set it. nil: written off any run (an operator, a person),
	// where no grant is asked. A sync outside it is refused at fire.
	AuthorGrant []string `json:"author_grant,omitempty" yaml:"-"`
}

// MaxSyncTargetLen bounds a sync target's id and path.
const MaxSyncTargetLen = 512

// CheckTriggerDocumentSync checks a sync delivery's target, as both the yaml
// load and the ScheduleDef / WebhookDef tools write it.
func CheckTriggerDocumentSync(t *TriggerDocumentSync) error {
	if t == nil {
		return fmt.Errorf("delivery=sync requires document_sync")
	}
	switch t.Scope {
	case "tenant", "user":
	default:
		return fmt.Errorf("document_sync.scope must be tenant or user, got %q", t.Scope)
	}
	if (t.DocumentID == "") == (t.UnderPath == "") {
		return fmt.Errorf("document_sync names a document_id or an under_path (a bound folder), exactly one")
	}
	if len(t.DocumentID) > MaxSyncTargetLen || len(t.UnderPath) > MaxSyncTargetLen {
		return fmt.Errorf("document_sync: document_id and under_path are at most %d bytes", MaxSyncTargetLen)
	}
	if strings.ContainsAny(t.DocumentID, " /\n\r\t") {
		return fmt.Errorf("document_sync.document_id %q is not a document id", t.DocumentID)
	}
	if t.UnderPath != "" && !strings.HasPrefix(t.UnderPath, "/") {
		return fmt.Errorf("document_sync.under_path %q must be an absolute Path folder", t.UnderPath)
	}
	switch t.Direction {
	case "", "pull", "push", "both":
	default:
		return fmt.Errorf("document_sync.direction must be pull, push or both, got %q", t.Direction)
	}
	return nil
}

// WebhookSyncDeliveryForbids names the first field a delivery=sync webhook
// sets that only another delivery reads, "" when there is none. A sync
// starts no run, so every run-shaped field is refused rather than ignored.
func WebhookSyncDeliveryForbids(w Webhook) string {
	switch {
	case w.Agent != "":
		return "`agent` (a sync starts no run)"
	case w.Channel != "":
		return "`channel` (set delivery: channel to publish instead)"
	case w.Team != "" || len(w.Vars) > 0:
		return "`team` and `vars` (set delivery: team to start a team walk)"
	case w.UserTier != "":
		return "`user_tier` (a sync calls no model)"
	case len(w.UserCredentials) > 0 || len(w.UserCredentialsFromEnv) > 0 || w.UserBearer != "":
		return "credentials (the binding's source names its own credential)"
	case len(w.Metadata) > 0:
		return "`metadata` (nothing reads it)"
	case len(w.OnComplete) > 0:
		return "`on_complete` (a sync dispatches no hooks)"
	case w.SyncResponse.Enabled:
		return "`sync_response` (the delivery is answered when the sync is accepted)"
	case len(w.PayloadMapping) > 0:
		return "`payload_mapping` (the sync's target is the definition's, never the payload's)"
	}
	return ""
}

// ScheduleSyncDeliveryForbids names the first run-shaped field a delivery=sync
// schedule sets, "" when there is none. It takes flags rather than a
// ScheduledRun so the ScheduleDef tool, whose stored shape differs, asks the
// same question.
func ScheduleSyncDeliveryForbids(agent, channel string, prompt, onComplete, credentials, metadata, teamFields bool) string {
	switch {
	case agent != "":
		return "`agent` (a sync starts no run)"
	case channel != "":
		return "`channel` (set delivery: channel to publish instead)"
	case teamFields:
		return "`team`, `vars` and `input` (set delivery: team to start a team walk)"
	case prompt:
		return "`prompt` (a sync calls no model)"
	case onComplete:
		return "`on_complete` (a sync dispatches no hooks)"
	case credentials:
		return "credentials (the binding's source names its own credential)"
	case metadata:
		return "`metadata` (nothing reads it)"
	}
	return ""
}
