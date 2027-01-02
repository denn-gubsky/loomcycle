// Package http — RFC CK runtime config reload.
//
// POST /v1/_config/reload re-loads the layered YAML config at runtime and applies
// the changes that CAN be applied without a restart, reporting the rest. It is
// modeled on the resolve-probe escape hatch (resolver.go): an admin endpoint that
// mutates a long-lived subsystem in place so an operator never has to restart
// (which would drop in-flight runs) to pick up a config edit.
//
// What reloads live: the resolver sections (providers/models/tiers/
// provider_priority) via an in-place provider-set + resolver-policy rebuild, plus
// every section read live off s.cfg() (user_tiers, agents, defaults) via the
// atomic config-holder swap. Everything consumed by a boot-built subsystem
// (memory, scheduler, skills, concurrency, host allowlists, the listen address,
// the store DSN) is reported restart_required until a later phase adds its reloader.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lanegate"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
)

// holderLiveSections take effect on the atomic config-holder swap ALONE — read
// live off s.cfg() at run admission (user_tiers / agents / defaults) or per
// channel op (channels: scope / ACL / period / ttl, via s.cfg().Channels). No
// subsystem rebuild is needed, so a reload applies them for free. (Heartbeat
// CHANNEL timing is boot-fixed and stays restart_required — a niche carve-out.)
var holderLiveSections = map[string]bool{
	// auth (RFC FA): every request reads the mode, gates and session
	// lifetimes from s.cfg().ResolvedAuth.
	"auth":       true,
	"user_tiers": true,
	"agents":     true,
	"defaults":   true,
	"channels":   true,
	// model_config (RFC IU): the tenant policy is read from s.cfg() whenever
	// a tenant's configuration is merged.
	"model_config": true,
}

// SectionReloader rebuilds one or more boot-snapshot subsystems in place from a
// validated candidate config (RFC CK). cmd/loomcycle injects one per subsystem,
// declaring the config sections it owns; ReloadConfig calls its Reload when any
// of those sections changed, and reports the owned sections as applied. Reloaders
// mutate their subsystem in place (a mutex-guarded swap), so the Server's handle
// pointers never change and every reader keeps working without a swap.
//
// Sections consumed by a subsystem with NO reloader (memory — the embedder is
// captured by-value in many consumers and a model/dimension change invalidates
// stored vectors, needing the /v1/_memory/reembed migration; skills — three
// aliased holders plus runtime mutation; the listen address / store DSN) are
// reported restart_required. Host allowlists are ENV-only, so a YAML reload can
// never change them.
type SectionReloader struct {
	Sections []string
	Reload   func(*config.Config) error
}

// ReloadResult is the POST /v1/_config/reload response (and dry-run diff).
type ReloadResult struct {
	// DryRun is true when the caller asked only for the diff (?dry_run=1); no
	// change was applied.
	DryRun bool `json:"dry_run"`
	// Applied lists the changed sections this build reloaded in place (took effect
	// on the next run). Empty when nothing reloadable changed.
	Applied []string `json:"applied"`
	// RestartRequired lists changed sections this build cannot apply live; a
	// restart is needed to pick them up.
	RestartRequired []string `json:"restart_required"`
	// Warnings surfaces the candidate config's load-time warnings (cross-layer
	// overrides, etc.), the same ones logged at boot.
	Warnings []string `json:"warnings,omitempty"`
}

// errReloadUnavailable is returned when no reloader was wired (a Server built
// without SetConfigReloader — tests / embedded); the handler maps it to 503.
var errReloadUnavailable = errors.New("config reload not wired on this server")

// SetConfigReloader injects the reload hooks. load re-loads the layered config
// (config.LoadLayers, which validates — a bad candidate returns an error and the
// running config is kept); reloaders is the set of per-subsystem in-place
// rebuilders (provider/resolver, concurrency, scheduled_runs, …), each owning the
// config sections it applies. The diff baseline is the holder's current config
// (set in New) — no separate baseline pointer to seed. Called once by
// cmd/loomcycle after the Server + subsystems are wired.
func (s *Server) SetConfigReloader(load func() (*config.Config, error), reloaders ...SectionReloader) {
	s.reloadLoad = load
	s.reloaders = reloaders
	// The applied set = the free holder-live sections ∪ every reloader's owned
	// sections. Everything else is restart_required.
	set := make(map[string]bool, len(holderLiveSections))
	for sec := range holderLiveSections {
		set[sec] = true
	}
	for _, r := range reloaders {
		for _, sec := range r.Sections {
			set[sec] = true
		}
	}
	s.reloadableSet = set
}

// ReloadConfig re-loads the layered config and, unless dryRun, applies the
// reloadable subset. It is the canonical implementation behind
// POST /v1/_config/reload. Validate-before-apply: a candidate that fails to load
// or validate is rejected whole (error returned, running config untouched). The
// applied/restart-required split is computed by diffing the candidate against the
// running config; each reloader whose owned section changed runs in place.
// Concurrent calls are serialized so two reloads can't interleave a diff and an apply.
func (s *Server) ReloadConfig(ctx context.Context, dryRun bool) (ReloadResult, error) {
	if s.reloadLoad == nil {
		return ReloadResult{}, errReloadUnavailable
	}
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	// (1) Load + validate the candidate. LoadLayers IS the validation gate; a bad
	// edit returns an error here and nothing is touched.
	candidate, err := s.reloadLoad()
	if err != nil {
		return ReloadResult{}, fmt.Errorf("%w: %v", config.ErrReloadInvalid, err)
	}

	// Validation too, so a dry run reports it: no reload turns auth off or
	// takes the last admin credential.
	if err := s.refuseReloadLosingAuth(candidate); err != nil {
		p, _ := auth.PrincipalFromContext(ctx)
		s.recordAuthEvent(audit.Event{
			Action: "auth_downgrade_refused", ActorTenant: p.TenantID, ActorSubject: p.Subject, AuthReason: err.Error(),
		})
		return ReloadResult{}, fmt.Errorf("%w: %v", config.ErrReloadInvalid, err)
	}

	// A reload puts principals live at once, so a short secret is refused here
	// as at boot.
	if err := candidate.ShortSecretRefusal(); err != nil {
		return ReloadResult{}, fmt.Errorf("%w: %v", config.ErrReloadInvalid, err)
	}

	// A sign-in gate needs a credential, as at boot (gatesWithoutAuthRefusal):
	// a reload must not put a login page in front of open mode.
	if gates := candidate.ResolvedAuth.SignInGateNames(); len(gates) > 0 {
		on, err := s.authConfiguredUnder(ctx, candidate)
		if err != nil {
			return ReloadResult{}, fmt.Errorf("%w: cannot tell whether the new config authenticates anyone: %v",
				config.ErrReloadInvalid, err)
		}
		if !on {
			return ReloadResult{}, fmt.Errorf("%w: the new config declares sign-in gate(s) %s but no credential "+
				"(no LOOMCYCLE_AUTH_TOKEN, no principal and no admin operator token), so the server would serve "+
				"every route in open mode behind a login page; set LOOMCYCLE_AUTH_TOKEN or declare a principal",
				config.ErrReloadInvalid, strings.Join(gates, ", "))
		}
	}

	// The store-backed audit stream opens only at boot. A candidate whose
	// posture requires it (a gate, strict mode, more than one principal) on a
	// server that booted without it would run that posture unrecorded until
	// a restart, so it is refused; a dry run reports the same.
	if r := candidate.AuditRequiredReason(0); r != "" && !s.auditStream {
		return ReloadResult{}, fmt.Errorf("%w: the new config requires the store-backed audit stream (%s), which "+
			"this server did not open at boot; set LOOMCYCLE_AUDIT_STORE=1 and LOOMCYCLE_SECRET_KEY and restart instead of reloading",
			config.ErrReloadInvalid, r)
	}

	// workspace.app.allow_host_engine is for one person (RFC IO §4.5). Config
	// load checked the candidate with no stored tokens; while the setting
	// stays on, a candidate adding a config credential beside a live stored
	// token would let two people sign in, so the live count decides here.
	if candidate.Workspace.App.AllowHostEngine && s.appHostEngine.Load() {
		// Held through the swap, so a concurrent mint (AuditStreamMintGuard)
		// cannot count one person beside this check: it waits, and then
		// reads the swapped config. Order: reloadMu, then mintPostureMu; the
		// mint path never takes reloadMu.
		s.mintPostureMu.Lock()
		defer s.mintPostureMu.Unlock()
		n, err := s.liveStoredTokens(ctx)
		if err != nil {
			return ReloadResult{}, fmt.Errorf("%w: cannot count the operator tokens that decide workspace.app.allow_host_engine: %v",
				config.ErrReloadInvalid, err)
		}
		if err := candidate.CheckWorkspaceAppHostEngine(n); err != nil {
			return ReloadResult{}, fmt.Errorf("%w: %v", config.ErrReloadInvalid, err)
		}
	}

	// The candidate was loaded from disk; the runtime-wired fields of the
	// running config carry over (an auth provider rebuilt below must still
	// hand its secrets to the redactor).
	candidate.SecretSink = s.cfg().SecretSink

	// (2) Diff against the running config (the holder's current value) and classify
	// each changed section into applied vs restart-required.
	changed, err := config.ChangedSections(s.cfg(), candidate)
	if err != nil {
		return ReloadResult{}, fmt.Errorf("%w: diffing config: %v", config.ErrReloadInvalid, err)
	}
	changedSet := make(map[string]bool, len(changed))
	res := ReloadResult{DryRun: dryRun, Applied: []string{}, RestartRequired: []string{}, Warnings: candidate.Warnings}
	s.warnTenantModels(ctx, candidate, &res)
	for _, sec := range changed {
		changedSet[sec] = true
		if s.reloadableSet[sec] {
			res.Applied = append(res.Applied, sec)
		} else {
			res.RestartRequired = append(res.RestartRequired, sec)
		}
	}

	// workspace.app.allow_host_engine is turned on only at boot, the one
	// place it is checked against the live stored tokens (RFC IO §4.5): a
	// reload's config load counts none. Turning it off applies at once
	// (AppAllowsHostEngine).
	if candidate.Workspace.App.AllowHostEngine && !s.appHostEngine.Load() {
		res.Warnings = append(res.Warnings, "workspace.app.allow_host_engine is turned on only at a restart, where it is checked against the operator tokens the store holds; it stays off until then")
	}

	// (3) Dry run stops here — report the diff, apply nothing.
	if dryRun {
		return res, nil
	}

	// Before anything is swapped: a store that cannot record it leaves the old
	// config in force (RFC JF).
	if err := s.closeCodeAuthoringFor(ctx, s.cfg(), candidate); err != nil {
		return ReloadResult{}, fmt.Errorf("%w: recording that there is more than one principal: %v", config.ErrReloadApply, err)
	}

	// (4) Run each reloader whose owned section changed (each rebuilds its subsystem
	// in place). On a reloader error NOTHING further is swapped and the holder is
	// NOT advanced, so s.cfg() keeps the old config — a consistent rollback (the
	// candidate is already validated, so runtime reloader failures are rare).
	for _, r := range s.reloaders {
		if intersectsChanged(r.Sections, changedSet) {
			if err := r.Reload(candidate); err != nil {
				return ReloadResult{}, fmt.Errorf("%w: %v", config.ErrReloadApply, err)
			}
		}
	}
	// (5) Swap the holder so every live-read section (user_tiers, agents, defaults,
	// channels defs) reflects the candidate on the next read, and the baseline
	// advances for the next diff. Restart-required sections are reflected here for
	// display/intent, but their boot-built subsystems run the old values until a
	// restart — exactly what restart_required says.
	prev := s.cfg()
	s.cfgHolder.Store(candidate)
	// The config's principals are part of bearer resolution, so a cached
	// resolution may name one this reload removed or changed. Local only: a
	// reload changes this replica's config, not its peers'.
	s.tokenCache.flush()
	s.codeAuthors.PrincipalsChanged(ctx)
	if n := s.endRemovedGatesAppSignIns(ctx, prev, candidate); n > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("the app sign-ins of %d removed sign-in gate(s) could not all be ended (they stay refused at refresh while the gate is absent); the log names each gate", n))
	}
	// A reload can declare a list a stored one already shadows; name each
	// shadow in the log, as boot does, and count them for the operator who reloaded
	// (the resolver reads the new lists on its next compile).
	if changedSet["acls"] {
		if n := s.ReportACLShadows(ctx, slog.Default()); n > 0 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%d stored access-control list(s) share a name with a config-declared or shared list (a config-declared list resolves first, a tenant's list before a shared one); the log names each tenant and list", n))
		}
	}
	return res, nil
}

// warnTenantModels adds a warning when candidate takes away something a stored
// model configuration names, the deployment's or a tenant's: the runs that need
// it fail until someone acts. A dry run says so too, which is when it can still be avoided.
func (s *Server) warnTenantModels(ctx context.Context, candidate *config.Config, res *ReloadResult) {
	if s.modelConfig == nil {
		return
	}
	own, err := s.modelConfig.DeploymentProblems(ctx, candidate)
	var broken map[string][]modelconfig.Problem
	if err == nil {
		broken, err = s.modelConfig.TenantProblems(ctx, candidate, nil)
	}
	if err != nil {
		slog.WarnContext(ctx, "config reload: the stored model configurations could not be checked", "err", err)
		res.Warnings = append(slices.Clone(res.Warnings), "the stored model configurations could not be checked against this config")
		return
	}
	for _, p := range own {
		res.Warnings = append(slices.Clone(res.Warnings), fmt.Sprintf("the deployment's stored model configuration does not work on this config, and every tenant's runs that need the entry are refused: %v", p))
	}
	if len(broken) == 0 {
		return
	}
	for _, t := range slices.Sorted(maps.Keys(broken)) {
		for _, p := range broken[t] {
			slog.WarnContext(ctx, "config reload: a tenant's model configuration does not work on this config; its runs that need the entry are refused",
				"dry_run", res.DryRun, "tenant", t, "entry", p.Path, "err", p.Message)
		}
	}
	res.Warnings = append(slices.Clone(res.Warnings), fmt.Sprintf("the stored model configuration of %d tenant(s) names something that does not work on this config, and their runs that need it are refused; the log names each tenant and entry", len(broken)))
}

// endRemovedGatesAppSignIns revokes the app sign-ins made through each gate
// the running config issues tokens for and the new one does not. While a gate
// is absent its families cannot refresh (issuingGate refuses), but they stayed
// live, so the gate coming back — or a new gate under the old name — revived
// them. It reports how many gates failed; the reload itself has already
// applied, and a later reload naming the same removal does not repeat it, so
// the log is where a failure shows.
//
// Only a reload sees a gate leave. A gate dropped from the config across a
// restart keeps its families revoked-in-effect (refused at refresh) until it
// returns: boot has no record of the gates it ran with before.
func (s *Server) endRemovedGatesAppSignIns(ctx context.Context, prev, next *config.Config) int {
	if s.store == nil || prev == nil {
		return 0
	}
	kept := issuingGateNames(next)
	failed := 0
	for name := range issuingGateNames(prev) {
		if kept[name] {
			continue
		}
		ids, err := s.store.OAuthFamilyRevokeGate(ctx, name, oauthRevokeGateRemoved, time.Now().UTC())
		if err != nil {
			failed++
			slog.ErrorContext(ctx, "config reload: ending a removed gate's app sign-ins failed", "gate", name, "err", err)
			continue
		}
		if len(ids) > 0 {
			// Their access tokens are retired with them; the replicas may
			// still hold one as good.
			s.invalidateTokenCache(ctx)
			slog.InfoContext(ctx, "config reload: ended a removed gate's app sign-ins", "gate", name, "count", len(ids))
		}
	}
	return failed
}

// issuingGateNames are the gates a config lets issue a token (issuingGate):
// its configured gates and its token gate.
func issuingGateNames(cfg *config.Config) map[string]bool {
	out := map[string]bool{}
	for _, g := range cfg.ResolvedAuth.Gates {
		out[g.Name] = true
	}
	if g, ok := cfg.ResolvedAuth.TokenGate(); ok {
		out[g.Name] = true
	}
	return out
}

// ReloadConcurrency applies a changed `concurrency` (or `providers.max_concurrent`)
// section in place (RFC CK): the global semaphore's concurrency + queue-depth caps
// (SetCaps), the per-user cap (WithPerUserCap), how many runs a user may have
// waiting (WithQueuedPerUserCap), the per-tenant cap (WithTenantCap) and how many may
// be parked with their slot lent (WithParkedCap), the sub-run cap (SetSubRunCap; a
// sub-agent that started while there was none goes on uncounted), and the providers' call lanes
// (providers[*].max_concurrent / lanes / max_models_in_flight). The global queue
// TIMEOUT stays boot-fixed (it is read unlocked on the wait path); a lane has
// none. In-flight runs keep their global slot and calls in flight keep their
// lane slot; the new caps apply to the next admission and the next model call.
// Nil-safe for a bare Server (tests).
func (s *Server) ReloadConcurrency(newCfg *config.Config) {
	if s.sem != nil {
		s.sem.SetCaps(newCfg.Concurrency.MaxConcurrentRuns, newCfg.Concurrency.MaxQueueDepth)
		s.sem.WithPerUserCap(newCfg.Concurrency.MaxConcurrentRunsPerUser)
		s.sem.WithQueuedPerUserCap(newCfg.Concurrency.MaxQueuedRunsPerUser)
		s.sem.WithTenantCap(newCfg.Concurrency.MaxConcurrentRunsPerTenant)
		s.sem.WithParkedCap(newCfg.Concurrency.MaxParkedRuns)
	}
	if s.subRuns != nil {
		s.subRuns.SetSubRunCap(newCfg.Concurrency.MaxConcurrentSubRuns)
	}
	s.callSched.Reload(lanegate.SchedulerConfig(newCfg.Providers, newCfg.Models))
}

// intersectsChanged reports whether any of a reloader's owned sections changed.
func intersectsChanged(owned []string, changed map[string]bool) bool {
	for _, sec := range owned {
		if changed[sec] {
			return true
		}
	}
	return false
}

// handleConfigReload is POST /v1/_config/reload (admin-gated by the /v1/_ route
// prefix). ?dry_run=1 returns the section diff without applying. Mirrors
// handleResolveProbe's shape: delegate to the canonical method, map typed errors
// to status codes, encode the result.
func (s *Server) handleConfigReload(w http.ResponseWriter, r *http.Request) {
	dryRun := r.URL.Query().Get("dry_run") == "1" || r.URL.Query().Get("dry_run") == "true"
	res, err := s.ReloadConfig(r.Context(), dryRun)
	if err != nil {
		switch {
		case errors.Is(err, errReloadUnavailable):
			writeJSONError(w, http.StatusServiceUnavailable, "reload_unavailable",
				"runtime config reload is not enabled on this server")
		case errors.Is(err, config.ErrReloadInvalid):
			// The candidate failed to load/validate — the running config is
			// unchanged. 422 (not 500): the operator's edit is at fault.
			writeJSONError(w, http.StatusUnprocessableEntity, "config_invalid", err.Error())
		case errors.Is(err, config.ErrReloadApply):
			writeJSONError(w, http.StatusInternalServerError, "reload_apply_failed", err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "internal_error", err.Error())
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(res)
}

// liveStoredTokens counts the store's live operator token names, each one
// principal besides the configured credentials, as the boot counts them.
func (s *Server) liveStoredTokens(ctx context.Context) (int, error) {
	if s.store == nil {
		return 0, nil
	}
	names, err := s.store.OperatorTokenDefListNames(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, nm := range names {
		if nm.HasCurrent {
			n++
		}
	}
	return n, nil
}
