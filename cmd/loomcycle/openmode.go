package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// openModeWarnInterval is how often a server in open mode repeats its warning,
// so it is still in the log an operator reads days after boot.
const openModeWarnInterval = 10 * time.Minute

// openModeRefusal returns the error that stops a boot in open mode on a
// listener beyond loopback (RFC ES #8), or nil.
//
// Open mode — no legacy LOOMCYCLE_AUTH_TOKEN, no config `principals:` and no
// admin operator token — serves every route, token minting included, to
// whoever reaches the port. That is a convenience on 127.0.0.1 and an open door
// on 0.0.0.0, so the second needs the operator to say so with
// LOOMCYCLE_ALLOW_OPEN_MODE=1.
//
// authConfigured and authErr must be the server's own predicate, evaluated
// after the store opens: an admin token in the store turns auth on with no
// legacy secret. When the store could not be asked (authErr), the boot is
// refused outright — guessing "configured" would skip this check, and guessing
// "open" would refuse for the wrong reason.
func openModeRefusal(authConfigured bool, authErr error, env *config.Env) error {
	if authErr != nil {
		return fmt.Errorf("refusing to start: cannot tell whether auth is configured, "+
			"because reading the admin operator tokens failed: %w", authErr)
	}
	if authConfigured || env.AllowOpenMode {
		return nil
	}
	public := env.NonLoopbackListeners()
	if len(public) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to start in open mode on %s: with no LOOMCYCLE_AUTH_TOKEN, "+
		"no config `principals:` and no admin operator token every route is unauthenticated, "+
		"and this address is reachable beyond this machine. "+
		"Set LOOMCYCLE_AUTH_TOKEN (e.g. `openssl rand -hex 32`) or declare a principal, "+
		"bind to 127.0.0.1, or set LOOMCYCLE_ALLOW_OPEN_MODE=1 to serve unauthenticated anyway",
		strings.Join(public, ", "))
}

// adminTokenHistory is what lostTokensRefusal asks the store.
type adminTokenHistory interface {
	OperatorTokenDefAdminEverStored(ctx context.Context) (bool, error)
}

// lostTokensRefusal returns the error that stops a boot into open mode of a
// deployment that has had an admin operator token, or nil, and reports whether
// it is such a deployment. Without the check a replica started after the last
// admin token ended would open on loopback, where a proxy can publish it, and
// whoever reached it could mint an admin token for every replica on the store.
//
// It asks only when the server's own decision is open mode: a legacy secret or
// a config principal is the way back in, and must not be refused. A store that
// cannot answer refuses the boot, opted in or not, as openModeRefusal does.
func lostTokensRefusal(ctx context.Context, openMode bool, st adminTokenHistory, env *config.Env) (lost bool, err error) {
	if !openMode || st == nil {
		return false, nil
	}
	lost, err = st.OperatorTokenDefAdminEverStored(ctx)
	if err != nil {
		return false, fmt.Errorf("refusing to start: cannot tell whether this deployment has used "+
			"operator tokens: %w", err)
	}
	if !lost || env.AllowOpenMode {
		return lost, nil
	}
	return true, fmt.Errorf("refusing to start in open mode: this deployment has used admin operator tokens and " +
		"none is live now (each was retired or has expired), so every route would be unauthenticated. " +
		"To get back in, set LOOMCYCLE_AUTH_TOKEN (e.g. `openssl rand -hex 32`) or declare a substrate:admin " +
		"principal in the config `principals:`, then mint a new admin token. To run this deployment with no " +
		"authentication on purpose, set LOOMCYCLE_ALLOW_OPEN_MODE=1 (not with strict mode or a sign-in gate, which refuse " +
		"open mode either way)")
}

// strictModeRefusal returns the error that stops a boot in strict mode with no
// credential configured, or nil. Strict mode (RFC FA §4) means a person signs
// in only through a configured gate, while open mode serves every route with
// no sign-in at all; running both would be open mode under a strict label.
func strictModeRefusal(authConfigured bool, cfg *config.Config) error {
	if !cfg.ResolvedAuth.Strict() || authConfigured {
		return nil
	}
	if cfg.ResolvedAuth.StrictFromEnv() {
		return fmt.Errorf("refusing to start: LOOMCYCLE_AUTH_MODE is strict (the yaml's auth.mode does not say " +
			"strict) but no credential is configured, so the server would run in open mode. Set " +
			"LOOMCYCLE_AUTH_TOKEN or declare a principal, or unset LOOMCYCLE_AUTH_MODE to use token mode")
	}
	return fmt.Errorf("refusing to start: auth.mode is strict but no credential is configured, so the " +
		"server would run in open mode. Set LOOMCYCLE_AUTH_TOKEN or declare a principal, or use token mode")
}

// insecureCookiesWarning is the boot warning for LOOMCYCLE_UI_INSECURE_COOKIES,
// "" when it is not set.
func insecureCookiesWarning(env *config.Env) string {
	if !env.UIInsecureCookies {
		return ""
	}
	return "auth: LOOMCYCLE_UI_INSECURE_COOKIES=1 — Web UI session cookies may be issued over plain HTTP, " +
		"where anyone on the network path can read them. Use it on a private network (a tailnet, a lab) only"
}

// startOpenModeWarning logs the open-mode warning now, on the caller's
// goroutine, and then every interval in the background while the server stays
// in open mode. The first warning is synchronous so that boot logs it before
// the listeners start: a boot log that says "listening on" always carries it,
// which the boot tests rely on. A goroutine for the first warning raced a
// quick shutdown, and the log could miss it.
func startOpenModeWarning(ctx context.Context, interval time.Duration, authConfigured func(context.Context) (bool, error), logger *slog.Logger) {
	if !openModeTick(ctx, authConfigured, logger) {
		return
	}
	safego.Go(ctx, "openmode.warning", func() { repeatOpenModeWarning(ctx, interval, authConfigured, logger) })
}

// repeatOpenModeWarning logs the warning every interval until ctx ends or auth
// is configured (an admin token minted at runtime): a running server does not
// move back into open mode.
func repeatOpenModeWarning(ctx context.Context, interval time.Duration, authConfigured func(context.Context) (bool, error), logger *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// A tick that panics keeps the warnings going, as a failed read does.
		keep := true
		safego.Run(ctx, "openmode.warning", func() { keep = openModeTick(ctx, authConfigured, logger) })
		if !keep {
			return
		}
	}
}

// openModeTick logs the warning if the server is in open mode and reports
// whether to keep warning. A store read that fails neither warns (it does not
// know the server is open) nor stops the warnings.
func openModeTick(ctx context.Context, authConfigured func(context.Context) (bool, error), logger *slog.Logger) bool {
	on, err := authConfigured(ctx)
	if err == nil && on {
		return false
	}
	if err == nil {
		logger.Warn("open mode — no LOOMCYCLE_AUTH_TOKEN, no config principals and no admin " +
			"operator token, so every HTTP and gRPC route is unauthenticated (dev only). Set " +
			"LOOMCYCLE_AUTH_TOKEN, declare a principal, or mint an admin operator token.")
	}
	return true
}

// gatesWithoutAuthRefusal returns the error that stops a boot with a sign-in
// gate and no credential, or nil (review 2026-11-29, A-2). Open mode serves
// every route with no sign-in, so the gates the login page offers would
// protect nothing — behind a same-host TLS terminator, on a loopback listener
// the open-mode check lets through. Refused on every listener, as strict
// mode is; LOOMCYCLE_ALLOW_OPEN_MODE does not lift it, because a gate says
// the operator means people to sign in.
func gatesWithoutAuthRefusal(authConfigured bool, cfg *config.Config) error {
	if authConfigured {
		return nil
	}
	gates := cfg.ResolvedAuth.SignInGateNames()
	if len(gates) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to start: sign-in gate(s) %s are configured but no credential is (no "+
		"LOOMCYCLE_AUTH_TOKEN, no config `principals:` and no admin operator token), so the server would run "+
		"in open mode and serve every route with no sign-in while its login page offers the gates. Set "+
		"LOOMCYCLE_AUTH_TOKEN or declare a principal, or remove the gates", strings.Join(gates, ", "))
}
