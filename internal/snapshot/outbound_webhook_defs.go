package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/snapshot/migrations"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HX §3.3 / §6: outbound webhook definitions travel with their active
// pointers. A definition names its credentials by reference ($cred:<name>,
// RFC HX D6) and never holds a value, so nothing is stripped at capture. It
// names a URL the target will send to, so a restore holds each body to the
// authoring validator the call site injects (RestoreOptions.Validators under
// migrations.SectionOutboundWebhookDefs) and, with none wired, restores none.

// OutboundWebhookDefsSection carries every tenant's outbound webhook versions.
type OutboundWebhookDefsSection struct {
	Version string                    `json:"version"`
	Entries []OutboundWebhookDefEntry `json:"entries"`
}

// OutboundWebhookDefEntry is one outbound_webhook_defs row.
type OutboundWebhookDefEntry struct {
	DefID         string          `json:"def_id"`
	TenantID      string          `json:"tenant_id,omitempty"`
	Scope         string          `json:"scope"`
	ScopeID       string          `json:"scope_id,omitempty"`
	Name          string          `json:"name"`
	Version       int             `json:"version"`
	ParentDefID   string          `json:"parent_def_id,omitempty"`
	Definition    json.RawMessage `json:"definition"`
	Description   string          `json:"description,omitempty"`
	ContentSHA256 string          `json:"content_sha256"`
	CreatedAt     time.Time       `json:"created_at"`
	CreatedBy     string          `json:"created_by,omitempty"`
	Retired       bool            `json:"retired"`
}

// OutboundWebhookDefActiveSection carries every tenant's active pointers.
type OutboundWebhookDefActiveSection struct {
	Version string                          `json:"version"`
	Entries []OutboundWebhookDefActiveEntry `json:"entries"`
}

// OutboundWebhookDefActiveEntry is one outbound_webhook_def_active row.
type OutboundWebhookDefActiveEntry struct {
	TenantID   string    `json:"tenant_id,omitempty"`
	Scope      string    `json:"scope"`
	ScopeID    string    `json:"scope_id,omitempty"`
	Name       string    `json:"name"`
	DefID      string    `json:"def_id"`
	PromotedAt time.Time `json:"promoted_at"`
	PromotedBy string    `json:"promoted_by,omitempty"`
}

func captureOutboundWebhookDefs(ctx context.Context, s store.Store, out *OutboundWebhookDefsSection, active *OutboundWebhookDefActiveSection) error {
	out.Version, active.Version = SectionVersion, SectionVersion
	rows, err := s.SnapshotReadOutboundWebhookDefs(ctx)
	if err != nil {
		return fmt.Errorf("snapshot outbound_webhook_defs: %w", err)
	}
	out.Entries = make([]OutboundWebhookDefEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, OutboundWebhookDefEntry(r))
	}
	ptrs, err := s.SnapshotReadOutboundWebhookDefActive(ctx)
	if err != nil {
		return fmt.Errorf("snapshot outbound_webhook_def_active: %w", err)
	}
	active.Entries = make([]OutboundWebhookDefActiveEntry, 0, len(ptrs))
	for _, p := range ptrs {
		active.Entries = append(active.Entries, OutboundWebhookDefActiveEntry(p))
	}
	return nil
}

// outboundWebhookEntryShape is the structure a restored row must have before
// its body goes to the injected validator: a name, a level the store accepts,
// and a definition that is a JSON object.
func outboundWebhookEntryShape(e OutboundWebhookDefEntry) error {
	if e.Name == "" {
		return errors.New("the name is empty")
	}
	if err := store.ValidateOutboundWebhookScope(e.Scope, e.ScopeID); err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(e.Definition, &body); err != nil {
		return fmt.Errorf("the definition is not a JSON object: %w", err)
	}
	return nil
}

func outboundWebhookWhere(tenantID, scope, scopeID, name string) string {
	if scope == store.OutboundWebhookScopeUser {
		return fmt.Sprintf("outbound_webhook_def %s (user %s)", qualifiedName(tenantID, name), scopeID)
	}
	return "outbound_webhook_def " + qualifiedName(tenantID, name)
}

func restoreOutboundWebhookDefsSection(ctx context.Context, rs *restoreRun) error {
	s, opts, sections, result := rs.s, rs.opts, rs.sections, rs.result
	rawSection, ok := sections[migrations.SectionOutboundWebhookDefs]
	if !ok {
		return nil
	}
	var sec OutboundWebhookDefsSection
	if err := decodeWithMigration(migrations.SectionOutboundWebhookDefs, rawSection, &sec); err != nil {
		return err
	}
	for _, e := range sec.Entries {
		where := fmt.Sprintf("%s v%d (def %s)", outboundWebhookWhere(e.TenantID, e.Scope, e.ScopeID, e.Name), e.Version, e.DefID)
		if err := outboundWebhookEntryShape(e); err != nil {
			result.OutboundWebhookDefsRefused++
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: not restored: %v", where, err))
			continue
		}
		if !validRestoredBody(opts, migrations.SectionOutboundWebhookDefs, where, e.Definition, result) {
			result.OutboundWebhookDefsRefused++
			continue
		}
		inserted, err := s.SnapshotRestoreOutboundWebhookDef(ctx, store.OutboundWebhookDefRow(e))
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: %v", where, err))
			continue
		}
		if inserted {
			result.OutboundWebhookDefsRestored++
		}
	}
	return nil
}

// restoreOutboundWebhookDefActiveSection restores a pointer only to a live
// version of its own key; the store's insert checks that, so a pointer at a
// version this restore refused is not written.
func restoreOutboundWebhookDefActiveSection(ctx context.Context, rs *restoreRun) error {
	s, sections, result := rs.s, rs.sections, rs.result
	rawSection, ok := sections[migrations.SectionOutboundWebhookDefActive]
	if !ok {
		return nil
	}
	var sec OutboundWebhookDefActiveSection
	if err := decodeWithMigration(migrations.SectionOutboundWebhookDefActive, rawSection, &sec); err != nil {
		return err
	}
	for _, e := range sec.Entries {
		inserted, err := s.SnapshotRestoreOutboundWebhookDefActive(ctx, store.OutboundWebhookDefActiveEntry(e))
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s pointer: %v", outboundWebhookWhere(e.TenantID, e.Scope, e.ScopeID, e.Name), err))
			continue
		}
		if inserted {
			result.OutboundWebhookDefActiveRestored++
		}
	}
	return nil
}
