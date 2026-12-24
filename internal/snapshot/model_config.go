package snapshot

// The model_config section (RFC IU): the model configuration layers in force
// and the tenant policies. A document names models, providers and prices; it
// never holds a key. The history stays with the deployment that made it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/snapshot/migrations"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ModelConfigSection carries every layer in force and every tenant policy.
type ModelConfigSection struct {
	Version  string                   `json:"version"`
	Layers   []ModelConfigLayerEntry  `json:"layers"`
	Policies []ModelConfigPolicyEntry `json:"policies,omitempty"`
}

// ModelConfigLayerEntry is one layer's current revision.
type ModelConfigLayerEntry struct {
	Scope     string          `json:"scope"`
	TenantID  string          `json:"tenant_id"`
	Body      json.RawMessage `json:"body"`
	CreatedAt time.Time       `json:"created_at"`
	CreatedBy string          `json:"created_by,omitempty"`
}

// ModelConfigPolicyEntry is one tenant's policy.
type ModelConfigPolicyEntry struct {
	TenantID  string          `json:"tenant_id"`
	Policy    json.RawMessage `json:"policy"`
	UpdatedAt time.Time       `json:"updated_at"`
	UpdatedBy string          `json:"updated_by,omitempty"`
}

// captureModelConfig leaves out nil when nothing is stored, so a capture
// without any is byte-identical to one taken before the section existed.
func captureModelConfig(ctx context.Context, s store.Store, out **ModelConfigSection) error {
	rows, err := s.ModelConfigCurrent(ctx)
	if err != nil {
		return fmt.Errorf("snapshot model_config: %w", err)
	}
	policies, err := s.ModelConfigPolicyList(ctx)
	if err != nil {
		return fmt.Errorf("snapshot model_config: %w", err)
	}
	sec := &ModelConfigSection{Version: SectionVersion, Layers: []ModelConfigLayerEntry{}}
	for _, r := range rows {
		if r.Body == "{}" {
			continue // taken away: nothing to carry
		}
		body := json.RawMessage(r.Body)
		if !json.Valid(body) {
			slog.WarnContext(ctx, "snapshot: a stored model configuration is not JSON", "scope", r.Scope, "tenant", r.TenantID, "revision", r.Revision)
			if r.Scope == store.ModelConfigDeployment {
				continue // a restore would leave it out (restoreModelConfigSection)
			}
			body = asText(r.Body)
		}
		sec.Layers = append(sec.Layers, ModelConfigLayerEntry{Scope: r.Scope, TenantID: r.TenantID, Body: body,
			CreatedAt: r.CreatedAt.UTC(), CreatedBy: r.CreatedBy})
	}
	for _, p := range policies {
		if p.Body == "{}" {
			continue
		}
		body := json.RawMessage(p.Body)
		if !json.Valid(body) {
			slog.WarnContext(ctx, "snapshot: a stored model configuration policy is not JSON", "tenant", p.TenantID)
			body = asText(p.Body)
		}
		sec.Policies = append(sec.Policies, ModelConfigPolicyEntry{TenantID: p.TenantID, Policy: body,
			UpdatedAt: p.UpdatedAt.UTC(), UpdatedBy: p.UpdatedBy})
	}
	if len(sec.Layers) > 0 || len(sec.Policies) > 0 {
		*out = sec
	}
	return nil
}

// asText carries a tenant's damaged document as a JSON string. No version reads
// one as a document, so the tenant's runs are refused where it is restored, as
// they are here. Left out, they would go to the operator's models there.
func asText(body string) json.RawMessage {
	b, _ := json.Marshal(body) // a string always marshals
	return b
}

// restoreModelConfigSection writes each policy and layer the target never had
// (its place: restoreSectionOrder). One that is or was there is the target's
// newer word, a layer taken away included. Policies go first, so no layer is
// ever in force without the limits it was written under.
//
// A tenant's document this host cannot read is written as it came, with a
// warning: modelconfig.Manager refuses the tenant's runs over it until someone
// replaces or removes it. The tenant may have chosen its provider for a reason
// the operator's default does not meet, so its runs must not go there unasked.
// For the same reason a document the store does not take ends the restore. The
// deployment's own layer is left out instead: it is the operator's, and
// unreadable it would refuse every tenant's runs.
//
// Without a validator nothing is restored: only the runtime knows what a
// document may say.
func restoreModelConfigSection(ctx context.Context, rs *restoreRun) error {
	raw, ok := rs.sections[migrations.SectionModelConfig]
	if !ok {
		return nil
	}
	var sec ModelConfigSection
	if err := decodeWithMigration(migrations.SectionModelConfig, raw, &sec); err != nil {
		return err
	}
	validate := rs.opts.Validators[migrations.SectionModelConfig]
	warn := func(format string, args ...any) {
		rs.result.Warnings = append(rs.result.Warnings, fmt.Sprintf(format, args...))
	}
	if validate == nil {
		warn("model_config: skipped: nothing on this host can check it")
		return nil
	}
	check := func(e any) error {
		body, err := json.Marshal(e)
		if err != nil {
			return err
		}
		return validate(body)
	}
	restored := func() {
		rs.result.ModelConfigRestored++
		rs.result.Refresh.ModelConfig = true
	}
	var absent *store.ErrNotFound
	for _, p := range sec.Policies {
		where := "model configuration policy of tenant " + p.TenantID
		if _, err := rs.s.ModelConfigPolicyGet(ctx, p.TenantID); err == nil {
			continue
		} else if !errors.As(err, &absent) {
			return fmt.Errorf("%s: %w", where, err)
		}
		if err := rs.s.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: p.TenantID, Body: string(p.Policy), UpdatedAt: p.UpdatedAt, UpdatedBy: p.UpdatedBy}); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		restored()
		if err := check(p); err != nil {
			warn("%s: cannot be read here, so the tenant's runs are refused until an admin sets another or removes it: %v", where, err)
		}
	}
	for _, e := range sec.Layers {
		where := "model configuration of tenant " + e.TenantID
		unreadable := check(e)
		if e.Scope != store.ModelConfigTenant {
			where = "model configuration of the deployment"
			if unreadable != nil {
				warn("%s: skipped: %v", where, unreadable)
				continue
			}
		}
		if _, err := rs.s.ModelConfigGet(ctx, e.Scope, e.TenantID, 0); err == nil {
			continue
		} else if !errors.As(err, &absent) {
			return fmt.Errorf("%s: %w", where, err)
		}
		_, err := rs.s.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: e.Scope, TenantID: e.TenantID, Body: string(e.Body),
			Action: "snapshot", CreatedBy: e.CreatedBy, CreatedAt: e.CreatedAt}, 0)
		var newer *store.ErrConflict
		if errors.As(err, &newer) {
			continue // written on the target since the read above
		} else if err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		restored()
		if unreadable != nil {
			warn("%s: cannot be read here, so the tenant's runs are refused until it is replaced or removed: %v", where, unreadable)
		}
	}
	return nil
}
