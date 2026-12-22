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
		if !json.Valid([]byte(r.Body)) {
			slog.WarnContext(ctx, "snapshot: a stored model configuration is not JSON and is left out", "scope", r.Scope, "tenant", r.TenantID, "revision", r.Revision)
			continue
		}
		sec.Layers = append(sec.Layers, ModelConfigLayerEntry{Scope: r.Scope, TenantID: r.TenantID, Body: json.RawMessage(r.Body),
			CreatedAt: r.CreatedAt.UTC(), CreatedBy: r.CreatedBy})
	}
	for _, p := range policies {
		if p.Body == "{}" {
			continue
		}
		if !json.Valid([]byte(p.Body)) {
			slog.WarnContext(ctx, "snapshot: a stored model configuration policy is not JSON and is left out", "tenant", p.TenantID)
			continue
		}
		sec.Policies = append(sec.Policies, ModelConfigPolicyEntry{TenantID: p.TenantID, Policy: json.RawMessage(p.Body),
			UpdatedAt: p.UpdatedAt.UTC(), UpdatedBy: p.UpdatedBy})
	}
	if len(sec.Layers) > 0 || len(sec.Policies) > 0 {
		*out = sec
	}
	return nil
}

// restoreModelConfigSection writes each policy and layer the target never had
// (its place: restoreSectionOrder). One that is or was there is the target's
// newer word, a layer taken away included. Policies go first, so no layer is
// ever in force without the limits it was written under. Without a validator
// nothing is restored: only the runtime knows what a document may say.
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
	warn := func(where string, err error) {
		rs.result.Warnings = append(rs.result.Warnings, fmt.Sprintf("%s: skipped: %v", where, err))
	}
	if validate == nil {
		warn("model_config", errors.New("nothing on this host can check it"))
		return nil
	}
	check := func(e any) error {
		body, err := json.Marshal(e)
		if err != nil {
			return err
		}
		return validate(body)
	}
	missing := func(err error) (bool, error) {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return true, nil
		}
		return false, err
	}
	unlimited := map[string]bool{}
	for _, p := range sec.Policies {
		where := "model configuration policy of tenant " + p.TenantID
		if err := check(p); err != nil {
			warn(where, err)
			unlimited[p.TenantID] = true
			continue
		}
		_, err := rs.s.ModelConfigPolicyGet(ctx, p.TenantID)
		if absent, err := missing(err); err == nil && !absent {
			continue
		} else if err == nil {
			err = rs.s.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: p.TenantID, Body: string(p.Policy), UpdatedAt: p.UpdatedAt, UpdatedBy: p.UpdatedBy})
			if err == nil {
				rs.result.ModelConfigRestored++
				rs.result.Refresh.ModelConfig = true
				continue
			}
			warn(where, err)
		} else {
			warn(where, err)
		}
		unlimited[p.TenantID] = true
	}
	for _, e := range sec.Layers {
		where := "model configuration of tenant " + e.TenantID
		if e.Scope == store.ModelConfigDeployment {
			where = "model configuration of the deployment"
		} else if unlimited[e.TenantID] {
			warn(where, errors.New("the policy it was written under was not restored"))
			continue
		}
		if err := check(e); err != nil {
			warn(where, err)
			continue
		}
		_, err := rs.s.ModelConfigGet(ctx, e.Scope, e.TenantID, 0)
		if absent, err := missing(err); err != nil {
			warn(where, err)
			continue
		} else if !absent {
			continue
		}
		if _, err := rs.s.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: e.Scope, TenantID: e.TenantID, Body: string(e.Body),
			Action: "snapshot", CreatedBy: e.CreatedBy, CreatedAt: e.CreatedAt}, 0); err != nil {
			warn(where, err)
			continue
		}
		rs.result.ModelConfigRestored++
		rs.result.Refresh.ModelConfig = true
	}
	return nil
}
