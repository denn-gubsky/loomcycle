package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The model configuration changed while the service runs (RFC IU). Every
// transport calls ModelConfig below, which holds who may, the rules (in
// internal/modelconfig) and the audit.
//
// Who: an admin for the deployment's layer, any tenant's and the policies; a
// tenant operator for its own layer, unless the operator turned self_service
// off; never a member (memberpath.CarvedOut), and never a token held to the run
// plane.

const modelConfigWriteTimeout = 30 * time.Second

// ModelConfigManager is the manager of the model configuration changed while
// the service runs, nil without a store.
func (s *Server) ModelConfigManager() *modelconfig.Manager { return s.modelConfig }

// modelConfigCall is one checked request: whose layer it is about.
type modelConfigCall struct {
	m             *modelconfig.Manager
	scope, tenant string
	admin         bool
}

// ModelConfig implements connector.Connector.
func (s *Server) ModelConfig(ctx context.Context, req connector.ModelConfigRequest) (connector.ModelConfigResult, error) {
	res, err := s.modelConfigDo(ctx, req)
	if err != nil {
		return connector.ModelConfigResult{}, modelConfigPublicErr(ctx, modelConfigErr(err))
	}
	return res, nil
}

// modelConfigPublicErr passes a refusal every transport knows, and keeps the
// text of any other error here, for all of them at once.
func modelConfigPublicErr(ctx context.Context, err error) error {
	var (
		denied *errACLDenied
		over   *connector.TokenLimitError
	)
	if connector.ModelConfigErrorCode(err) != "" || errors.As(err, &denied) || errors.As(err, &over) ||
		errors.Is(err, runner.ErrRateLimited) || concurrency.IsPerUserQuotaExhausted(err) {
		return err
	}
	slog.ErrorContext(ctx, "model configuration request failed", "err", err)
	return connector.WithMessage(connector.ErrModelConfigFailed, "the model configuration request failed")
}

func (s *Server) modelConfigDo(ctx context.Context, req connector.ModelConfigRequest) (connector.ModelConfigResult, error) {
	none := connector.ModelConfigResult{}
	call, err := s.modelConfigCaller(ctx, req)
	if err != nil {
		return none, err
	}
	switch req.Op {
	case connector.ModelConfigOpGet, connector.ModelConfigOpRevisions:
	case connector.ModelConfigOpUpdate, connector.ModelConfigOpDelete, connector.ModelConfigOpRestore, connector.ModelConfigOpSetPolicy,
		// They store nothing, but spend a key on an outbound call.
		connector.ModelConfigOpTest, connector.ModelConfigOpProviderModels:
		// Asked here as well as at each transport's gate, so a gate that read
		// the op wrongly cannot skip it.
		if err := s.connectorAsk(ctx, authz.Surface{Action: "manage", Type: "runtime", Name: "routing"}); err != nil {
			return none, err
		}
	default:
		return none, connector.WithMessage(connector.ErrModelConfigInvalid,
			"op must be one of: get, update, delete, revisions, restore, test, provider_models, set_policy")
	}
	if err := modelConfigFields(req); err != nil {
		return none, err
	}
	switch req.Op {
	case connector.ModelConfigOpGet:
		return s.modelConfigView(ctx, call)
	case connector.ModelConfigOpRevisions:
		res, err := s.modelConfigRevisions(ctx, call, req.Revision)
		res.CanEdit = s.modelConfigCanEdit(ctx, call)
		return res, err
	case connector.ModelConfigOpTest:
		res, err := s.modelConfigTest(ctx, call, req.Provider, req.Model)
		res.CanEdit = s.modelConfigCanEdit(ctx, call)
		return res, err
	case connector.ModelConfigOpProviderModels:
		res, err := s.modelConfigProviderModels(ctx, call, req.Provider)
		res.CanEdit = s.modelConfigCanEdit(ctx, call)
		return res, err
	case connector.ModelConfigOpSetPolicy:
		return s.modelConfigSetPolicy(ctx, call, req.Policy)
	}
	return s.modelConfigChange(ctx, call, req)
}

// modelConfigFields refuses a field its op does not read. Ignored, a dry_run
// where there is none would do what the caller asked not to do.
func modelConfigFields(req connector.ModelConfigRequest) error {
	changes := req.Op == connector.ModelConfigOpUpdate || req.Op == connector.ModelConfigOpDelete || req.Op == connector.ModelConfigOpRestore
	for _, f := range []struct {
		name       string
		given, may bool
	}{
		{"dry_run", req.DryRun, changes},
		{"base_revision", req.BaseRevision != nil, changes},
		{"patch", len(req.Patch) > 0, req.Op == connector.ModelConfigOpUpdate},
		{"revision", req.Revision != 0, req.Op == connector.ModelConfigOpRestore || req.Op == connector.ModelConfigOpRevisions},
		{"provider", req.Provider != "", req.Op == connector.ModelConfigOpTest || req.Op == connector.ModelConfigOpProviderModels},
		{"model", req.Model != "", req.Op == connector.ModelConfigOpTest},
		{"policy", len(req.Policy) > 0, req.Op == connector.ModelConfigOpSetPolicy},
	} {
		if f.given && !f.may {
			return connector.WithMessage(connector.ErrModelConfigInvalid, fmt.Sprintf("%s takes no %s", req.Op, f.name))
		}
	}
	return nil
}

// modelConfigCaller settles who is asking and whose layer it is about. Asked
// here as well as at each transport's gate, because this is the one function
// all of them call.
func (s *Server) modelConfigCaller(ctx context.Context, req connector.ModelConfigRequest) (modelConfigCall, error) {
	none := modelConfigCall{}
	if s.modelConfig == nil {
		return none, connector.WithMessage(connector.ErrModelConfigNoStore, "the model configuration cannot be changed: this server has no store")
	}
	forbidden := func(msg string) (modelConfigCall, error) {
		return none, connector.WithMessage(connector.ErrModelConfigForbidden, msg)
	}
	call := modelConfigCall{m: s.modelConfig, scope: req.Scope, tenant: strings.TrimSpace(req.Tenant), admin: true}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		call.admin = auth.HasScope(p.Scopes, auth.ScopeAdmin)
		if !auth.HasScope(p.Scopes, auth.ScopeTenant) || p.Restrictions.RunPlaneOnly() {
			return forbidden("the model configuration is for an admin or a tenant operator")
		}
		if req.Scope != store.ModelConfigDeployment {
			switch {
			case call.tenant == "":
				call.tenant = p.TenantID
			case !call.admin && call.tenant != p.TenantID:
				return forbidden("a tenant operator manages its own tenant's model configuration only")
			}
		}
	}
	switch call.scope {
	case store.ModelConfigDeployment:
		if !call.admin {
			return forbidden("the deployment's model configuration is an admin's")
		}
		if call.tenant != "" {
			return none, connector.WithMessage(connector.ErrModelConfigInvalid, "scope deployment names no tenant")
		}
	case "", store.ModelConfigTenant:
		call.scope = store.ModelConfigTenant
		if call.tenant == "" {
			return none, connector.WithMessage(connector.ErrModelConfigInvalid,
				"name the tenant, or use scope deployment: work of no tenant runs on the deployment's configuration")
		}
	default:
		return none, connector.WithMessage(connector.ErrModelConfigInvalid, "scope must be tenant or deployment")
	}
	return call, nil
}

// mayEdit reports whether the caller may change the layer.
func (c modelConfigCall) mayEdit(pol modelconfig.Policy) bool { return c.admin || pol.SelfService }

// modelConfigCanEdit is mayEdit for an answer that does not read the policy
// itself. A policy that cannot be read lets nobody but an admin change anything.
func (s *Server) modelConfigCanEdit(ctx context.Context, call modelConfigCall) bool {
	if call.admin {
		return true
	}
	pol, err := call.m.Policy(ctx, call.tenant)
	return err == nil && call.mayEdit(pol)
}

// modelConfigView is what is stored and what it amounts to.
func (s *Server) modelConfigView(ctx context.Context, call modelConfigCall) (connector.ModelConfigResult, error) {
	row, err := call.m.Layer(ctx, call.scope, call.tenant)
	if err != nil {
		return connector.ModelConfigResult{}, err
	}
	res := connector.ModelConfigResult{
		Scope: call.scope, Tenant: call.tenant, Revision: row.Revision, UpdatedAt: rfc3339(row.CreatedAt), UpdatedBy: row.CreatedBy,
		Layer: json.RawMessage(row.Body), CanEdit: call.admin,
	}
	if call.scope == store.ModelConfigTenant {
		stored, err := call.m.StoredPolicy(ctx, call.tenant)
		if err != nil {
			return connector.ModelConfigResult{}, err
		}
		if stored != nil {
			res.StoredPolicy = json.RawMessage(stored.Body)
		}
	}
	models, err := call.m.Effective(ctx, call.tenant)
	if errors.Is(err, modelconfig.ErrUnavailable) {
		// Still answered: the caller must see what is stored to remove it.
		res.CanEdit = s.modelConfigCanEdit(ctx, call)
		res.Problems = []connector.ModelConfigIssue{{Message: err.Error()}}
		return res, nil
	}
	if err != nil {
		return connector.ModelConfigResult{}, err
	}
	inherited, err := call.m.Inherited(ctx, call.tenant)
	if err != nil {
		return connector.ModelConfigResult{}, err
	}
	res.CanEdit = call.mayEdit(models.Policy)
	res.Effective, res.Inherited = modelConfigWire(models), modelConfigWire(inherited)
	res.Problems = modelConfigIssues("", models.Problems())
	res.Providers = s.modelConfigProviders(ctx, call, models)
	if call.scope == store.ModelConfigTenant {
		res.Policy = &connector.ModelConfigPolicy{
			SelfService: models.Policy.SelfService, Providers: nonNil(models.Policy.Providers), Models: nonNil(models.Policy.Models),
			OwnProviders: models.Policy.OwnProviders, OperatorKey: models.Policy.OperatorKey,
		}
	}
	defs, truncated, err := s.tenantAgents(ctx, call.tenant)
	if err != nil {
		return connector.ModelConfigResult{}, err
	}
	res.AgentsTruncated = truncated
	usable := s.usableProviders(ctx, call.tenant, models)
	for _, d := range defs {
		res.Agents = append(res.Agents, s.modelConfigAgent(models, usable, d))
	}
	return res, nil
}

func (s *Server) modelConfigRevisions(ctx context.Context, call modelConfigCall, revision int64) (connector.ModelConfigResult, error) {
	res := connector.ModelConfigResult{Scope: call.scope, Tenant: call.tenant}
	wire := func(r store.ModelConfigRow) connector.ModelConfigRevision {
		return connector.ModelConfigRevision{Revision: r.Revision, Action: r.Action, CreatedAt: rfc3339(r.CreatedAt), CreatedBy: r.CreatedBy}
	}
	cur, err := call.m.Layer(ctx, call.scope, call.tenant)
	if err != nil {
		return res, err
	}
	res.Revision = cur.Revision
	switch {
	case revision < 0:
		return res, connector.WithMessage(connector.ErrModelConfigInvalid, "revision must be positive")
	case revision > 0:
		row, err := call.m.Revision(ctx, call.scope, call.tenant, revision)
		if err != nil {
			return res, err
		}
		one := wire(row)
		one.Layer = json.RawMessage(row.Body)
		res.Revisions = []connector.ModelConfigRevision{one}
		return res, nil
	}
	rows, err := call.m.Revisions(ctx, call.scope, call.tenant)
	for _, r := range rows {
		res.Revisions = append(res.Revisions, wire(r))
	}
	return res, err
}

// modelConfigChange plans an update, a delete or a restore and, unless it is a
// dry run, stores it.
func (s *Server) modelConfigChange(ctx context.Context, call modelConfigCall, req connector.ModelConfigRequest) (connector.ModelConfigResult, error) {
	none := connector.ModelConfigResult{}
	if call.scope == store.ModelConfigTenant && !call.admin {
		pol, err := call.m.Policy(ctx, call.tenant)
		if err != nil {
			return none, err
		}
		if !call.mayEdit(pol) {
			return none, connector.WithMessage(connector.ErrModelConfigForbidden,
				"the operator does not let this tenant change its own model configuration (model_config.tenant_policy.self_service)")
		}
	}
	var (
		c   *modelconfig.Change
		err error
	)
	switch req.Op {
	case connector.ModelConfigOpUpdate:
		if len(req.Patch) == 0 {
			return none, connector.WithMessage(connector.ErrModelConfigInvalid, "update needs a patch")
		}
		if req.BaseRevision == nil && !req.DryRun {
			return none, connector.WithMessage(connector.ErrModelConfigInvalid,
				"update needs base_revision, the revision the change was made from (0 when nothing is stored yet)")
		}
		c, err = call.m.PlanPatch(ctx, call.scope, call.tenant, req.Patch)
	case connector.ModelConfigOpDelete:
		c, err = call.m.PlanDelete(ctx, call.scope, call.tenant)
	default:
		c, err = call.m.PlanRestore(ctx, call.scope, call.tenant, req.Revision)
	}
	if err != nil {
		return none, err
	}
	if req.BaseRevision != nil && *req.BaseRevision != c.Base {
		return none, modelConfigConflict()
	}
	// Computed before it is stored: after it, "before" is gone.
	moves, warnings, err := s.modelConfigEffect(ctx, call, c)
	if err != nil {
		return none, err
	}
	res := connector.ModelConfigResult{Scope: call.scope, Tenant: call.tenant, Revision: c.Base, CanEdit: true,
		Layer: json.RawMessage(c.Body), Effective: modelConfigWire(c.After), Problems: modelConfigIssues("", c.After.Problems())}
	changed := !c.Same()
	if changed && !req.DryRun {
		var row store.ModelConfigRow
		err := s.auditedModelConfigWrite(ctx, "model_config_"+c.Action, call, c.Base+1, c.Paths(), func(ctx context.Context) (err error) {
			row, err = call.m.Commit(ctx, c, principalSubject(ctx))
			return err
		})
		if err != nil {
			return none, err
		}
		res.Revision = row.Revision
		slog.InfoContext(ctx, "model configuration changed", "by", principalSubject(ctx), "action", c.Action,
			"scope", call.scope, "tenant", call.tenant, "revision", row.Revision)
	}
	if !req.DryRun {
		if view, err := s.modelConfigView(ctx, call); err == nil {
			res = view
		} else {
			// The change stands: answered as a failure, it would be repeated.
			slog.WarnContext(ctx, "model configuration changed, but could not be read back", "err", err)
		}
	}
	res.DryRun, res.Changed, res.Moves, res.Warnings = req.DryRun, changed, moves, warnings
	return res, nil
}

func (s *Server) modelConfigSetPolicy(ctx context.Context, call modelConfigCall, body json.RawMessage) (connector.ModelConfigResult, error) {
	none := connector.ModelConfigResult{}
	if !call.admin {
		return none, connector.WithMessage(connector.ErrModelConfigForbidden, "what a tenant may change is an admin's decision")
	}
	if call.scope != store.ModelConfigTenant {
		return none, connector.WithMessage(connector.ErrModelConfigInvalid,
			"a stored policy is one tenant's; the deployment's is model_config.tenant_policy in the yaml")
	}
	if len(body) == 0 {
		return none, connector.WithMessage(connector.ErrModelConfigInvalid, "name the policy to set, or null to take the tenant's own away")
	}
	if strings.TrimSpace(string(body)) == "null" {
		body = nil // SetPolicy takes the policy away only for a nil body
	}
	if len(body) > 0 {
		if _, _, err := modelconfig.DecodePolicy(body); err != nil {
			return none, err
		}
	}
	stored, err := call.m.StoredPolicy(ctx, call.tenant)
	if err != nil {
		return none, err
	}
	var before []byte
	if stored != nil {
		before = []byte(stored.Body)
	}
	err = s.auditedModelConfigWrite(ctx, "model_config_policy", call, 0, policyChanges(before, body), func(ctx context.Context) error {
		return call.m.SetPolicy(ctx, call.tenant, body, principalSubject(ctx))
	})
	if err != nil {
		return none, err
	}
	slog.InfoContext(ctx, "model configuration policy set", "by", principalSubject(ctx), "tenant", call.tenant, "removed", body == nil)
	res, err := s.modelConfigView(ctx, call)
	if err != nil {
		slog.WarnContext(ctx, "model configuration policy set, but could not be read back", "err", err)
		return connector.ModelConfigResult{Scope: call.scope, Tenant: call.tenant, StoredPolicy: body, CanEdit: true}, nil
	}
	return res, nil
}

// policyChanges are the entries two policy documents differ in, as the audit
// names them. A policy has no history, so this is the only record of which
// limit an admin moved.
func policyChanges(before, after []byte) []string {
	var a, b map[string]any
	_ = json.Unmarshal(before, &a) // a stored one no version can read counts as empty
	_ = json.Unmarshal(after, &b)
	out := []string{}
	for k, v := range b {
		if was, ok := a[k]; !ok || !reflect.DeepEqual(was, v) {
			out = append(out, "policy."+k)
		}
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			out = append(out, "policy."+k)
		}
	}
	slices.Sort(out)
	return out
}

// auditedModelConfigWrite records a change and then makes it, and makes none it
// cannot record: whose provider a tenant's text goes to is what an audit log is
// for. A change that was recorded and not made gets a second record, "_failed"
// where it surely was not, "_unconfirmed" where the store's answer leaves it open.
func (s *Server) auditedModelConfigWrite(ctx context.Context, action string, call modelConfigCall, revision int64, entries []string, write func(context.Context) error) error {
	if !s.recordModelConfigAudit(ctx, action, call, revision, entries) {
		return connector.WithMessage(connector.ErrModelConfigAuditUnavailable, "nothing was changed: the audit record could not be written")
	}
	// Recorded, it is finished though the client went away: a write cut short
	// may or may not have been stored.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), modelConfigWriteTimeout)
	defer cancel()
	err := write(ctx)
	if err != nil {
		outcome := "_unconfirmed"
		var conflict *store.ErrConflict
		if errors.As(err, &conflict) {
			outcome = "_failed"
		}
		s.recordModelConfigAudit(ctx, action+outcome, call, revision, entries)
	}
	return err
}

// recordModelConfigAudit writes the audit record of a change, and reports
// whether it was written. With no audit log configured there is nothing to
// write, and the process log line is the record.
func (s *Server) recordModelConfigAudit(ctx context.Context, action string, call modelConfigCall, revision int64, entries []string) bool {
	if s.tokenAudit == nil {
		return true
	}
	err := s.tokenAudit.Record(audit.Event{
		Action: action, TargetTenant: call.tenant, TargetName: call.scope,
		ActorTenant: tenantFromCtx(ctx), ActorSubject: principalSubject(ctx),
		ModelConfigRevision: revision, ModelConfigEntries: entries,
	})
	if err != nil {
		slog.ErrorContext(ctx, "model configuration: audit write failed", "err", err)
		return false
	}
	return true
}

func modelConfigConflict() error {
	return connector.WithMessage(connector.ErrModelConfigConflict,
		"the model configuration changed since base_revision was read: read it again and repeat the change")
}

// modelConfigErr maps a refusal of the rules or the store to the connector's
// errors; any other passes through.
func modelConfigErr(err error) error {
	var (
		invalid  *modelconfig.InvalidError
		conflict *store.ErrConflict
		missing  *store.ErrNotFound
	)
	switch {
	case errors.As(err, &invalid):
		return &connector.ModelConfigInvalidError{Message: err.Error(), Problems: modelConfigIssues("", invalid.Problems)}
	case errors.Is(err, modelconfig.ErrInvalidLayer):
		return connector.WithMessage(connector.ErrModelConfigInvalid, err.Error())
	case errors.As(err, &conflict):
		return modelConfigConflict()
	case errors.As(err, &missing):
		return connector.WithMessage(connector.ErrModelConfigNotFound, "this revision is not in the history")
	}
	return err
}

func modelConfigIssues(tenant string, ps []modelconfig.Problem) []connector.ModelConfigIssue {
	out := make([]connector.ModelConfigIssue, 0, len(ps))
	for _, p := range ps {
		out = append(out, connector.ModelConfigIssue{Path: p.Path, Message: p.Message, Tenant: tenant})
	}
	return out
}

func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
