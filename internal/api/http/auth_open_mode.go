package http

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// errNoConfig: the server holds no config to decide authentication from.
var errNoConfig = errors.New("no configuration loaded")

// observeAuth asks the open-mode decision for what it remembers (authSeen), not
// for its answer: a token change calls it, so a mint is noticed before the next
// request. A server with no config has no decision to remember.
func (s *Server) observeAuth(ctx context.Context) {
	if s.cfg() != nil {
		s.authConfigured(ctx)
	}
}

// authConfiguredUnder is authConfiguredErr against a given config, so a config
// reload can ask what the candidate would decide before it is swapped in.
//
// Principals count whether or not their secret resolved: an inert declaration
// still says the operator meant auth to be on, and reading it as open mode
// would serve every route to anyone because one env var was unset.
//
// A nil config is an error, not "off": what it would have said is unknown, so
// the request path fails closed and the boot check refuses.
func (s *Server) authConfiguredUnder(ctx context.Context, cfg *config.Config) (bool, error) {
	if cfg == nil {
		return false, errNoConfig
	}
	if cfg.Env.AuthToken != "" || cfg.DeclaresPrincipals() {
		return true, nil
	}
	if s.store == nil {
		return false, nil
	}
	n, err := s.store.OperatorTokenDefCountActiveAdmin(ctx)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// AdminPrincipalResolved reports whether the CURRENT config declares a
// substrate:admin principal that can log in. The token tool's last-admin retire
// guard reads it at retire time, so a reload that dropped the principal is seen.
func (s *Server) AdminPrincipalResolved() bool {
	return s.cfg().AdminPrincipalResolved()
}

// LegacyTokenSet reports whether the CURRENT config sets LOOMCYCLE_AUTH_TOKEN.
// The token tool's last-admin retire guard reads it at retire time, as the
// bearer check does, so a reload that set or cleared the secret is seen.
func (s *Server) LegacyTokenSet() bool {
	return s.cfg().Env.AuthToken != ""
}

// PersonalWorkersOn reports whether the CURRENT config turns
// workspace.personal_workers on. The token tool reads it at each
// worker_personal create, so a reload that turns it off stops new mints.
func (s *Server) PersonalWorkersOn() bool {
	c := s.cfg()
	return c != nil && c.Workspace.PersonalWorkers
}

// refuseReloadLosingAuth refuses a config reload that would take away what the
// running server authenticates with:
//
//   - authentication. Declared principals are part of the open-mode decision
//     (RFC ES F2). When the running config turns auth on by itself (a legacy
//     secret or principals), the new one must too. Admin tokens in the store
//     do not count here: one can be retired right after the reload — by
//     another replica whose config still has an admin principal, or inside
//     this reload's own check-to-swap window — and this replica would then
//     refuse everyone without a non-admin token (authConfiguredErr never goes
//     back to open), with nobody able to administer it, and a restart could
//     come up in open mode. The cost: a reload cannot drop every principal of a
//     server that relies on admin tokens alone; that takes a restart.
//   - the admin credential (RFC ES C1). When the running config holds one (the
//     legacy secret or an admin principal that can log in), the new one must
//     too. Admin tokens in the store do not count, for the same reason: another
//     replica, whose config still has an admin principal and so lifts its
//     last-admin-token retire guard, can retire the last one right after the
//     reload, and nobody could administer this replica. Dropping the admin
//     principal of a server that relies on admin tokens takes a restart.
func (s *Server) refuseReloadLosingAuth(candidate *config.Config) error {
	cur := s.cfg()
	if configAuthenticates(cur) && !configAuthenticates(candidate) {
		return errors.New("the new config declares no principals and sets no LOOMCYCLE_AUTH_TOKEN, so as soon " +
			"as no admin operator token is left nobody could administer the server, and a restart could bring it " +
			"up in open mode (tokens do not count here: one can be retired at any moment). Keep a principal, set " +
			"LOOMCYCLE_AUTH_TOKEN, or restart to change how the server authenticates")
	}
	if configAdmin(cur) && !configAdmin(candidate) {
		return errors.New("the new config would leave no admin credential in config: it drops the last " +
			"substrate:admin principal that can log in and sets no LOOMCYCLE_AUTH_TOKEN (admin operator tokens " +
			"do not count here: one can be retired at any moment). Keep the admin principal, set " +
			"LOOMCYCLE_AUTH_TOKEN, or restart to drop it")
	}
	// RFC FA §4: strict mode is a promise that a person signs in only through
	// a configured gate. A reload must not quietly take it back; lowering the
	// mode is a restart. (Dropping strict mode's last interactive gate already
	// fails the candidate's load.)
	if config.AuthModeLowered(cur.ResolvedAuth, candidate.ResolvedAuth) {
		return fmt.Errorf("the new config lowers auth.mode from %s to %s; a reload cannot lower the sign-in "+
			"mode. Keep auth.mode: %s, or restart to change it", cur.ResolvedAuth.ModeName(),
			candidate.ResolvedAuth.ModeName(), cur.ResolvedAuth.ModeName())
	}
	return nil
}

// configAuthenticates reports whether the config by itself turns
// authentication on, without asking the store.
func configAuthenticates(c *config.Config) bool {
	return c.Env.AuthToken != "" || c.DeclaresPrincipals()
}

// configAdmin reports whether the config itself gives the server an admin
// credential: the legacy secret, or an admin principal that can log in.
func configAdmin(c *config.Config) bool {
	return c.Env.AuthToken != "" || c.AdminPrincipalResolved()
}

// AuthPostureWarnings names, for the boot log, a server whose config turns
// authentication on with principals but where no request can get in, or
// nobody can administer it. Both are legal configs and both fail closed, so
// boot carries on; the operator just has to be told, because the symptom is
// "every request is 401" or "no one can mint a token", far from the cause.
// "Can get in" counts any non-retired token row; an expired one would still
// read as a way in, which only errs towards saying less.
func (s *Server) AuthPostureWarnings(ctx context.Context) []string {
	cfg := s.cfg()
	if cfg.Env.AuthToken != "" || !cfg.DeclaresPrincipals() {
		// The legacy secret is a login and an admin; with no principals the
		// server is open or rests on admin tokens, both handled elsewhere.
		return nil
	}
	if s.store == nil {
		return nil
	}
	var out []string
	if len(cfg.ResolvedPrincipals) == 0 {
		names, err := s.store.OperatorTokenDefListNames(ctx)
		if err != nil {
			return []string{fmt.Sprintf("could not list operator tokens to check that anyone can log in: %v", err)}
		}
		anyToken := false
		for _, n := range names {
			anyToken = anyToken || n.HasCurrent
		}
		if !anyToken {
			out = append(out, "no credential can authenticate: every declared principal is inert (its token_env "+
				"is empty), LOOMCYCLE_AUTH_TOKEN is not set and the store holds no operator token, so every "+
				"request will get 401. Set a principal's token_env, or set LOOMCYCLE_AUTH_TOKEN")
		}
	}
	if !cfg.AdminPrincipalResolved() {
		n, err := s.store.OperatorTokenDefCountActiveAdmin(ctx)
		if err != nil {
			return append(out, fmt.Sprintf("could not count admin operator tokens: %v", err))
		}
		if n == 0 {
			out = append(out, "no admin credential: no principal that can log in holds substrate:admin, "+
				"LOOMCYCLE_AUTH_TOKEN is not set and the store holds no admin operator token, so nobody can "+
				"mint tokens or use the admin routes. Add a substrate:admin principal or set LOOMCYCLE_AUTH_TOKEN")
		}
	}
	return out
}
