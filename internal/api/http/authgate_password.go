package http

// authgate_password.go — RFC FA P2: the password gate (NaiveAuthGate) as a
// gate, and the person-facing endpoints around it: the login form's post, an
// invite's redemption, a reset's completion, and self-service (change the
// password, enrol or remove TOTP) — every one of them a page of loomcycle's own
// Web UI, the only place a password is ever typed (D17).
//
// The unauthenticated endpoints take the invite or reset code in the JSON body,
// never the URL, so a code reaches no access log; the links carry it in the
// fragment for the same reason. All are same-origin only and throttled per
// source, per code and per account, with the counters in the store so every
// replica sees them.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/authgate/password"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Authentication methods a password-gate session records (RFC 8176 has pwd
// and otp; a recovery code is its own method).
const (
	amrPassword     = "pwd"
	amrOTP          = "otp"
	amrRecoveryCode = "rcode"
)

// credKindPassword binds a session to the subject's stored password: the
// binding MAC covers the PHC string, so a reset, a password change or a
// removed credential ends every session made from the old one.
const credKindPassword = "password"

var (
	errOTPRequired  = errors.New("authgate: a second factor is required")
	errOTPInvalid   = errors.New("authgate: invalid second factor")
	errMFAEnrolment = errors.New("authgate: this gate requires a second factor and the account has none")
	// errSecondFactorUnavailable: the account has a passkey, which cannot be
	// used now, and no authenticator app — it never signs in on its
	// password alone (RFC FA P6).
	errSecondFactorUnavailable = errors.New("authgate: the account's second factor cannot be used on this server now")
	errTooManyAttempts         = errors.New("authgate: too many attempts")
	errEnrolmentInvalid        = errors.New("authgate: invalid or expired TOTP enrolment")
	// errHasherBusy is errTooManyAttempts for a sign-in that nothing was
	// checked for because the hasher's queue is full.
	errHasherBusy = fmt.Errorf("%w: %w", errTooManyAttempts, password.ErrBusy)
)

// passwordGate implements authgate.Gate for a kind: password gate.
type passwordGate struct {
	s  *Server
	g  PasswordGateSettings
	pg *PasswordGates
}

// passwordGateNamed returns the configured password gate of that name.
func (s *Server) passwordGateNamed(name string) (*passwordGate, bool) {
	pg := s.pwGates.p.Load()
	if pg == nil {
		return nil, false
	}
	g, ok := pg.byName[name]
	if !ok {
		return nil, false
	}
	return &passwordGate{s: s, g: g, pg: pg}, true
}

func (*passwordGate) Kind() string { return config.AuthGateKindPassword }

// Begin: the form is the Web UI's own login page.
func (*passwordGate) Begin(context.Context, http.ResponseWriter, *http.Request, authgate.LoginState) error {
	return authgate.ErrNotInteractive
}

// Verify: a password is never an API credential (D17, no basic auth).
func (*passwordGate) Verify(context.Context, *http.Request) (authgate.Assertion, error) {
	return authgate.Assertion{}, authgate.ErrNoCredential
}

type passwordLoginRequest struct {
	Login    string `json:"login"`
	Password string `json:"password"`
	// OTP is a TOTP code or a recovery code.
	OTP string `json:"otp"`
	// WebAuthn answers the passkey offer a second_factor_required refusal
	// carried (RFC FA P6).
	WebAuthn *passkeyAnswer `json:"webauthn,omitempty"`
}

// Complete is the login form's post. The identity is authoritative: the login
// maps to exactly one (tenant, subject) through user_identities.
func (pw *passwordGate) Complete(ctx context.Context, r *http.Request, _ authgate.LoginState) (authgate.Assertion, error) {
	var req passwordLoginRequest
	r.Body = http.MaxBytesReader(nil, r.Body, maxWebAuthnBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Login == "" || req.Password == "" {
		return authgate.Assertion{}, authgate.ErrNoCredential
	}
	id, amr, err := pw.s.verifyPassword(ctx, pw, req.Login, req.Password, secondFactor{otp: req.OTP, webauthn: req.WebAuthn}, pw.s.clientSource(r))
	if err != nil {
		return authgate.Assertion{}, err
	}
	return authgate.Assertion{Subject: id.Subject, TenantHint: id.TenantID, AMR: amr, AuthTime: time.Now()}, nil
}

// sourceKey is a throttle key for a client address, MAC'd so the store holds
// no address.
func (pg *PasswordGates) sourceKey(scope, ip string) string {
	return "src:" + scope + ":" + pg.hasher.MAC("throttle-source", throttleSourceKey(ip))
}

// sourceLoginKey counts one source's failures against one login, so a client
// guessing one account is slowed on that account long before its address as a
// whole is, and an address many people share (an office NAT) is not held back
// for everyone by one of them. login is the normalised login the lookup uses
// (or invalidLoginKey), so two spellings of one login share a counter.
func (pg *PasswordGates) sourceLoginKey(gate, ip, login string) string {
	return "srclogin:" + gate + ":" + pg.hasher.MAC("throttle-source-login", throttleSourceKey(ip)+"\x00"+login)
}

// loginTurnKey names the one-at-a-time turn of a gate's login (signInPlaces).
// It is made from the login as written, normalised, whether or not anyone has
// that login, and MAC'd like the throttle keys.
func (pg *PasswordGates) loginTurnKey(gate, login string) string {
	return "login:" + gate + ":" + pg.hasher.MAC("check-login", login)
}

// signInPlaces takes the places a password check runs in, waiting for each
// within one budget (reserveCheck), and returns what gives them back; call
// leave whatever ok is. The source and the source's count against the login
// admit what their failures leave room for. The login itself admits one
// check at a time, from every source, existing or not: a check then sees
// what the one before it did to the account (a failure counted, a lock set),
// so sign-ins for one login sent together are checked in turn, and because
// the turn is the login's and not the account's, a sign-in waits the same
// way for a login nobody has. A request that cannot have its turn in time is
// told to wait, as one held back at its source is, and charged nothing.
func (s *Server) signInPlaces(ctx context.Context, pw *passwordGate, src, srcLogin, turn string) (leave func(), ok bool) {
	var held []*checkPlace
	leave = func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].leave()
		}
	}
	// A panic in the store included.
	defer func() {
		if !ok {
			leave()
		}
	}()
	var patience checkPatience
	th := pw.g.Throttle
	for _, k := range []struct {
		key      string
		blockFor func(int) time.Duration
	}{{src, th.SourceBlockFor}, {srcLogin, th.SourceLoginBlockFor}} {
		place, admitted := s.reserveCheck(ctx, k.key, k.blockFor, &patience)
		if !admitted {
			return leave, false
		}
		held = append(held, place)
	}
	place, admitted := s.checks.turn(ctx, turn, &patience)
	if !admitted {
		return leave, false
	}
	held = append(held, place)
	return leave, true
}

// invalidLoginKey is the login every login that does not normalise is
// throttled under: garbage shares one bucket rather than getting one each.
const invalidLoginKey = "\x00invalid-login"

// sourceBlocked reports whether the source is held back now.
func (s *Server) sourceBlocked(ctx context.Context, key string) bool {
	return s.AuthGuard().Held(ctx, key)
}

// failureRecordTimeout bounds one failure record, which no longer ends with
// its request (recordingContext).
const failureRecordTimeout = 5 * time.Second

// recordingContext is the context a failure is recorded under: the
// request's values, not its cancellation. A client that hangs up while its
// password is being hashed has still had a guess checked; recorded under
// the request's own context the failure would be dropped (the store call
// fails on the cancelled context), and the guess, and the turn it held,
// would have cost nothing. The timeout keeps a store that hangs from
// keeping the request's goroutine.
func recordingContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), failureRecordTimeout)
}

func (s *Server) recordSourceFailure(ctx context.Context, key string, block func(int) time.Duration) {
	_, _ = s.AuthGuard().Count(ctx, key, password.SourceWindow, block)
}

// secondFactor is what a login or a step-up sent beside the password: a TOTP
// or recovery code, or the answer to a passkey offer.
type secondFactor struct {
	otp      string
	webauthn *passkeyAnswer
}

// verifyPassword is checkPassword, with the result reported to the auth guard.
func (s *Server) verifyPassword(ctx context.Context, pw *passwordGate, login, pass string, f secondFactor, ip string) (store.UserIdentityRow, []string, error) {
	id, amr, err := s.checkPassword(ctx, pw, login, pass, f, ip)
	s.sawPassword(pw.g.Name, login, pass, f, ip, err)
	return id, amr, err
}

// checkPassword checks a login. An unknown login, a wrong password, a
// locked account and a disabled user all answer ErrInvalidCredential after
// one Argon2id verify's worth of work, so neither the answer nor its time says
// which. Only once the password is right does it say a second factor is
// needed (a *secondFactorChallenge when the account has a passkey) or wrong.
//
// Two refusals come without that work, because neither depends on whether the
// login exists. errTooManyAttempts is decided before the login is looked up,
// from the address and the login as written. errHasherBusy is what each of the
// cases above answers when the hasher's queue is full; it charges no failure,
// since no password was checked.
func (s *Server) checkPassword(ctx context.Context, pw *passwordGate, login, pass string, f secondFactor, ip string) (store.UserIdentityRow, []string, error) {
	loginN, lerr := password.NormalizeLogin(login)
	loginKey := loginN
	if lerr != nil {
		loginKey = invalidLoginKey
	}
	src := pw.pg.sourceKey(pw.g.Name, ip)
	srcLogin := pw.pg.sourceLoginKey(pw.g.Name, ip, loginKey)
	th := pw.g.Throttle
	leave, ok := s.signInPlaces(ctx, pw, src, srcLogin, pw.pg.loginTurnKey(pw.g.Name, loginKey))
	defer leave()
	if !ok {
		return store.UserIdentityRow{}, nil, errTooManyAttempts
	}
	// Read once the request has its places: a lock that ran out while it
	// waited for them is not held against it.
	now := time.Now()
	refuse := func() (store.UserIdentityRow, []string, error) {
		s.recordSourceFailure(ctx, src, th.SourceBlockFor)
		s.recordSourceFailure(ctx, srcLogin, th.SourceLoginBlockFor)
		return store.UserIdentityRow{}, nil, authgate.ErrInvalidCredential
	}
	busy := func(err error) bool { return errors.Is(err, password.ErrBusy) }
	norm, nerr := password.Normalize(pass)
	if nerr != nil || lerr != nil {
		if busy(pw.pg.hasher.Dummy(ctx, pass)) {
			return store.UserIdentityRow{}, nil, errHasherBusy
		}
		return refuse()
	}
	id, err := s.store.UserIdentityGet(ctx, pw.g.Name, "", loginN)
	if err != nil {
		if busy(pw.pg.hasher.Dummy(ctx, norm)) {
			return store.UserIdentityRow{}, nil, errHasherBusy
		}
		if !isNotFound(err) {
			return store.UserIdentityRow{}, nil, err
		}
		return refuse()
	}
	// An account with more than one login could still be checked through
	// each at once, so the checks in progress on the account are counted
	// too, before its row is read. One over what its failures leave room
	// for is answered as a locked account is, source failures and all:
	// nothing in the answer, its time or what it charged says the login
	// exists. Neither refusal keeps the account's place through its hash.
	acct := s.checks.take("account:" + id.TenantID + "\x00" + id.Subject)
	defer acct.leave()
	cred, err := s.store.UserCredentialGet(ctx, id.TenantID, id.Subject, store.CredentialKindPassword)
	if err != nil {
		acct.leave()
		if busy(pw.pg.hasher.Dummy(ctx, norm)) {
			return store.UserIdentityRow{}, nil, errHasherBusy
		}
		if !isNotFound(err) {
			return store.UserIdentityRow{}, nil, err
		}
		return refuse()
	}
	if cred.LockedUntil.After(now) || acct.n > checksAtOnce(cred.FailedCount, th.AccountLockFor) {
		acct.leave()
		if busy(pw.pg.hasher.Dummy(ctx, norm)) {
			return store.UserIdentityRow{}, nil, errHasherBusy
		}
		return refuse()
	}
	ok, rehash, err := pw.pg.hasher.Verify(ctx, norm, cred.PHC, cred.PepperKID)
	if busy(err) {
		return store.UserIdentityRow{}, nil, errHasherBusy
	}
	if err != nil {
		return store.UserIdentityRow{}, nil, err
	}
	if !ok {
		s.recordAccountFailure(ctx, pw, id)
		return refuse()
	}
	// A pending user signs in too: its session reaches only the
	// awaiting-approval page (passwordSessionPrincipal). Any other status
	// (disabled) is refused like a wrong password.
	user, err := s.store.UserGet(ctx, id.TenantID, id.Subject)
	if err != nil || (user.Status != "active" && user.Status != store.UserStatusPending) {
		if err != nil && !isNotFound(err) {
			return store.UserIdentityRow{}, nil, err
		}
		return refuse()
	}
	amr := []string{amrPassword}
	totp, terr := s.store.UserTOTPGet(ctx, id.TenantID, id.Subject)
	if terr != nil && !isNotFound(terr) {
		return store.UserIdentityRow{}, nil, terr
	}
	hasTOTP := terr == nil && !totp.ConfirmedAt.IsZero()
	// RFC FA P6: a passkey is a second factor too. Whether the account HAS
	// one is read from the stored rows, flagged ones included, whatever the
	// deployment's relying party is now: an account that enrolled a passkey
	// never signs in on its password alone (a config change, or a flagged
	// key, must not downgrade it). keys are the ones usable now.
	all, err := s.store.UserPasskeyList(ctx, id.TenantID, id.Subject)
	if err != nil {
		return store.UserIdentityRow{}, nil, err
	}
	var keys []store.UserPasskeyRow
	if s.cfg().ResolvedAuth.Passkeys != nil {
		for _, k := range all {
			if k.FlaggedAt.IsZero() {
				keys = append(keys, k)
			}
		}
	}
	secondFailed := func() (store.UserIdentityRow, []string, error) {
		s.recordAccountFailure(ctx, pw, id)
		s.recordSourceFailure(ctx, src, th.SourceBlockFor)
		s.recordSourceFailure(ctx, srcLogin, th.SourceLoginBlockFor)
		return store.UserIdentityRow{}, nil, errOTPInvalid
	}
	switch {
	case f.webauthn != nil && len(keys) > 0:
		_, ok, err := s.passkeySecondFactor(ctx, pw.g.Name, id.TenantID, id.Subject, keys, f.webauthn)
		if err != nil {
			return store.UserIdentityRow{}, nil, err
		}
		if !ok {
			return secondFailed()
		}
		amr = append(amr, amrWebAuthn)
	case hasTOTP && strings.TrimSpace(f.otp) != "":
		method, ok, err := s.checkSecondFactor(ctx, pw.pg, id.TenantID, id.Subject, totp, f.otp)
		if err != nil {
			return store.UserIdentityRow{}, nil, err
		}
		if !ok {
			return secondFailed()
		}
		amr = append(amr, method)
	case len(keys) > 0:
		offer, _, err := s.passkeySecondFactor(ctx, pw.g.Name, id.TenantID, id.Subject, keys, nil)
		if err != nil {
			return store.UserIdentityRow{}, nil, err
		}
		return store.UserIdentityRow{}, nil, &secondFactorChallenge{offer: offer, otp: hasTOTP}
	case hasTOTP:
		return store.UserIdentityRow{}, nil, errOTPRequired
	case len(all) > 0:
		// A passkey account whose passkeys cannot be used now (no relying
		// party, or every key flagged) and that has no authenticator app:
		// fail closed rather than fall back to the password alone.
		return store.UserIdentityRow{}, nil, errSecondFactorUnavailable
	case pw.g.RequireMFA:
		return store.UserIdentityRow{}, nil, errMFAEnrolment
	}
	if err := s.store.UserCredentialRecordSuccess(ctx, id.TenantID, id.Subject, store.CredentialKindPassword); err != nil {
		slog.Warn("authgate: clearing the failure count failed", "err", err)
	}
	if rehash {
		if phc, kid, err := pw.pg.hasher.Hash(ctx, norm); err == nil {
			if _, err := s.store.UserCredentialRehash(ctx, id.TenantID, id.Subject, store.CredentialKindPassword, cred.PHC, phc, kid); err != nil {
				slog.Warn("authgate: re-hashing a password failed", "err", err)
			}
		}
	}
	if err := s.store.UserIdentityTouchLogin(ctx, pw.g.Name, "", loginN, now); err != nil {
		slog.Warn("authgate: recording the login time failed", "err", err)
	}
	return id, amr, nil
}

// recordAccountFailure counts a failure on the account and audits the lockout
// the failure caused.
func (s *Server) recordAccountFailure(ctx context.Context, pw *passwordGate, id store.UserIdentityRow) {
	ctx, cancel := recordingContext(ctx)
	defer cancel()
	n, _, err := s.store.UserCredentialRecordFailure(ctx, id.TenantID, id.Subject, store.CredentialKindPassword, time.Now(), pw.g.Throttle.AccountLockFor)
	if err != nil {
		slog.Warn("authgate: recording a failed login failed", "err", err)
		return
	}
	if n == pw.g.Throttle.MaxFailures {
		s.recordAuthAudit(audit.Event{Action: "auth_login_locked", AuthGate: pw.g.Name,
			TargetTenant: id.TenantID, TargetSubject: id.Subject})
	}
}

// checkSecondFactor accepts a TOTP code (once per step) or an unused
// recovery code (once). It returns the method used.
func (s *Server) checkSecondFactor(ctx context.Context, pg *PasswordGates, tenant, subject string, row store.UserTOTPRow, otp string) (string, bool, error) {
	if password.LooksLikeRecoveryCode(otp) {
		for _, h := range pg.hasher.RecoveryHashes(otp) {
			ok, err := s.store.UserRecoveryCodeConsume(ctx, tenant, subject, h, time.Now())
			if err != nil || ok {
				return amrRecoveryCode, ok, err
			}
		}
		return amrRecoveryCode, false, nil
	}
	secret, err := password.OpenTOTP(pg.sealer, tenant, subject, row.Sealed)
	if err != nil {
		return amrOTP, false, err
	}
	step, ok := password.VerifyTOTP(secret, otp, time.Now())
	if !ok {
		return amrOTP, false, nil
	}
	accepted, err := s.store.UserTOTPUseStep(ctx, tenant, subject, step, time.Now())
	return amrOTP, accepted, err
}

// handlePasswordLogin serves POST /v1/_auth/complete/{gate}: the password
// form's post. It runs without the auth middleware; the same-origin check is
// the login-CSRF guard.
func (s *Server) handlePasswordLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(uiRequestHeader) != "1" || !sameOrigin(r) {
		writeJSONError(w, http.StatusForbidden, "cross_site_login_refused", "session login must be same-origin")
		return
	}
	name := r.PathValue("gate")
	if !s.authConfigured(r.Context()) {
		writeJSONError(w, http.StatusConflict, "open_mode", "authentication is off on this server; no session is needed")
		return
	}
	if msg := s.sessionRefusal(r); msg != "" {
		writeJSONError(w, http.StatusForbidden, "insecure_transport", msg)
		return
	}
	cfgGate, ok := s.configuredGate(name)
	if !ok || cfgGate.Kind != config.AuthGateKindPassword {
		writeJSONError(w, http.StatusNotFound, "gate_not_found", "no password gate of that name")
		return
	}
	gate, err := s.gateFor(cfgGate)
	if err != nil {
		slog.Error("auth: login gate unavailable", "gate", name, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "gate_unavailable", "sign-in is unavailable")
		return
	}
	a, err := gate.Complete(r.Context(), r, authgate.LoginState{})
	var challenge *secondFactorChallenge
	switch {
	case err == nil:
	case errors.Is(err, authgate.ErrNoCredential):
		writeJSONError(w, http.StatusBadRequest, "missing_credentials", "login and password are required")
		return
	case errors.Is(err, authgate.ErrInvalidCredential):
		s.recordAuthEvent(audit.Event{Action: "auth_login_failed", AuthGate: name, SourceAddr: s.clientSource(r)})
		writeJSONError(w, http.StatusUnauthorized, "invalid_credentials", "invalid credentials")
		return
	case errors.Is(err, errTooManyAttempts):
		s.recordAuthEvent(audit.Event{Action: "auth_login_failed", AuthGate: name, AuthReason: "throttled", SourceAddr: s.clientSource(r)})
		writeTooManyAttempts(w, err)
		return
	case errors.As(err, &challenge):
		writeSecondFactorRequired(w, challenge)
		return
	case errors.Is(err, errOTPRequired):
		writeJSONError(w, http.StatusUnauthorized, "otp_required", "enter the code from your authenticator app or a recovery code")
		return
	case errors.Is(err, errOTPInvalid):
		s.recordAuthEvent(audit.Event{Action: "auth_login_failed", AuthGate: name, AuthReason: "invalid_otp", SourceAddr: s.clientSource(r)})
		writeJSONError(w, http.StatusUnauthorized, "invalid_otp", "that code was not accepted")
		return
	case errors.Is(err, errMFAEnrolment):
		writeJSONError(w, http.StatusForbidden, "mfa_enrolment_required",
			"this sign-in requires an authenticator app and your account has none; ask an operator for a reset link")
		return
	case errors.Is(err, errSecondFactorUnavailable):
		s.recordAuthEvent(audit.Event{Action: "auth_login_failed", AuthGate: name, AuthReason: "second_factor_unavailable", SourceAddr: s.clientSource(r)})
		writeJSONError(w, http.StatusForbidden, "second_factor_unavailable",
			"your account signs in with a passkey, which this server cannot use right now, and has no authenticator app; ask an operator for help")
		return
	default:
		slog.Error("auth: password login failed", "gate", name, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "session_failed", "sign-in failed")
		return
	}
	if !s.startPasswordSession(w, r, name, a.TenantHint, a.Subject, a.AMR) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// configuredGate is the configured gate of that name.
func (s *Server) configuredGate(name string) (config.AuthGate, bool) {
	for _, g := range s.cfg().ResolvedAuth.Gates {
		if g.Name == name {
			return g, true
		}
	}
	return config.AuthGate{}, false
}

// startPasswordSession establishes the session a password-gate login,
// redemption or reset ends in, writing the refusal when it cannot.
func (s *Server) startPasswordSession(w http.ResponseWriter, r *http.Request, gate, tenant, subject string, amr []string) bool {
	err := s.establishSession(w, r, sessionIdentity{TenantID: tenant, Subject: subject, Gate: gate, AMR: amr})
	if err == nil {
		return true
	}
	if writeTenantPolicyRefusal(w, err) {
		return false
	}
	if errors.Is(err, errSessionsUnavailable) {
		writeJSONError(w, http.StatusServiceUnavailable, "sessions_unavailable", "this server cannot keep Web UI sessions")
		return false
	}
	slog.Error("auth: creating a Web UI session failed", "gate", gate, "err", err)
	writeJSONError(w, http.StatusInternalServerError, "session_failed", "sign-in failed")
	return false
}

// passwordSessionBinding is a password-gate session's binding: the subject's
// stored password, by its PHC string (so any change of password ends it).
func (s *Server) passwordSessionBinding(ctx context.Context, ident sessionIdentity) (kind, ref, credHash string, err error) {
	if _, ok := s.passwordGateNamed(ident.Gate); !ok {
		return "", "", "", errNoSessionBinding
	}
	cred, err := s.store.UserCredentialGet(ctx, ident.TenantID, ident.Subject, store.CredentialKindPassword)
	if err != nil {
		return "", "", "", err
	}
	return credKindPassword, "", cred.PHC, nil
}

// passwordSessionPrincipal re-resolves a password-gate session: the gate is
// still configured, the password is the one the session was made from, and the
// user is active or pending. The principal is the user's own — the scopes its
// access_mode grants a delegated token, its ACL set — never more; a pending
// user's holds nothing and sets *pending (pendingSessionPrincipal).
func (s *Server) passwordSessionPrincipal(ctx context.Context, row store.UISessionRow, bound func(string) bool, pending *bool) (auth.Principal, bool, bool) {
	if _, ok := s.passwordGateNamed(row.Gate); !ok {
		return auth.Principal{}, false, true
	}
	cred, err := s.store.UserCredentialGet(ctx, row.TenantID, row.Subject, store.CredentialKindPassword)
	if err != nil {
		return auth.Principal{}, false, isNotFound(err)
	}
	if !bound(cred.PHC) {
		return auth.Principal{}, false, true
	}
	u, err := s.store.UserGet(ctx, row.TenantID, row.Subject)
	if err != nil {
		return auth.Principal{}, false, isNotFound(err)
	}
	switch u.Status {
	case "active":
		return s.userSessionPrincipal(ctx, u)
	case store.UserStatusPending:
		return pendingSessionPrincipal(u, pending)
	}
	return auth.Principal{}, false, true
}

// activeUserSessionPrincipal is the principal of a session a person gate made
// for the user (tenant, subject): the user must exist and be active. ok is
// false when the session no longer authenticates; definitive is false when
// that could not be decided (a store error), so the session is kept.
func (s *Server) activeUserSessionPrincipal(ctx context.Context, tenant, subject string) (auth.Principal, bool, bool) {
	u, err := s.store.UserGet(ctx, tenant, subject)
	if err != nil {
		return auth.Principal{}, false, isNotFound(err)
	}
	if u.Status != "active" {
		return auth.Principal{}, false, true
	}
	return s.userSessionPrincipal(ctx, u)
}

// userSessionPrincipal is an active user's session principal, for every gate
// whose session stands for the user itself (password, identity and passkey
// gates): the
// scopes its access_mode grants a delegated token, plus the tenant-operator
// scope an owner binding gives an access_mode tenant user — never more.
func (s *Server) userSessionPrincipal(ctx context.Context, u store.UserRow) (auth.Principal, bool, bool) {
	// A guest signs in at home (RFC IP): a login attached to the guest's own
	// user would be a second way in that its home could not end.
	if _, guest, err := s.guestMembership(ctx, u.TenantID, u.Subject); err != nil || guest {
		return auth.Principal{}, false, err == nil
	}
	scopes, err := auth.GrantableUserScopes(u.AccessMode)
	if err != nil {
		return auth.Principal{}, false, true
	}
	if u.AccessMode == "tenant" {
		owner, err := s.hasOwnerBinding(ctx, u)
		if err != nil {
			return auth.Principal{}, false, false
		}
		if owner {
			scopes = []string{auth.ScopeTenant}
		}
	}
	return s.enrichPrincipal(ctx, auth.Principal{TenantID: u.TenantID, Subject: u.Subject, Scopes: scopes}), true, true
}

// ownerBinding is the user-kind binding to the built-in tenant-operator list
// that makes a bootstrapped owner its tenant's operator.
func ownerBinding(tenant, subject, by string) store.AclBindingRow {
	return store.AclBindingRow{TenantID: tenant, ACLName: authz.BaselineTenantOperator,
		SubjectKind: string(authz.SubjectUser), SubjectID: subject, CreatedBy: by}
}

// hasOwnerBinding reports whether the user holds a live owner binding. The
// ACL engine never applies a built-in list through a binding (the class
// baselines come from a session's scopes), and a password session's scopes are
// capped by its access_mode, so the binding is read here as the grant: with it
// an access_mode tenant user's session gets substrate:tenant — confined to its
// own tenant like every tenant operator — and retiring it in the Access console
// takes that away on the next request. Nothing else derives operator scopes
// for a session; a member's session is unchanged. A binding created before the
// user row it names never counts: deleting a user retires its bindings, and
// this keeps a stale one from passing to a later user of the same subject even
// if a binding somehow survived.
func (s *Server) hasOwnerBinding(ctx context.Context, u store.UserRow) (bool, error) {
	rows, err := s.store.AclBindingsFor(ctx, u.TenantID, u.Subject, nil, "")
	if err != nil {
		return false, err
	}
	now := time.Now()
	for _, r := range rows {
		if r.SubjectKind == string(authz.SubjectUser) && r.SubjectID == u.Subject && r.ACLName == authz.BaselineTenantOperator &&
			r.RetiredAt.IsZero() && (r.ExpiresAt.IsZero() || now.Before(r.ExpiresAt)) && !r.CreatedAt.Before(u.CreatedAt) {
			return true, nil
		}
	}
	return false, nil
}

// --- TOTP enrolment tokens ---

// enrolmentTTL bounds how long a page may sit between showing a QR code and
// the person confirming it.
const enrolmentTTL = 15 * time.Minute

type enrolmentBody struct {
	Secret  []byte `json:"s"`
	Expires int64  `json:"e"`
}

// enrolmentIdentity binds an enrolment token to what it was issued for (an
// invite or reset code's hash, or a signed-in subject), so one cannot be
// replayed into another flow.
func enrolmentIdentity(tenant, bindTo string) credential.Identity {
	return credential.Identity{TenantID: tenant, Scope: "authgate/totp-enrol", ScopeID: bindTo, Name: "enrol"}
}

// newEnrolment returns a fresh TOTP secret, the otpauth URI to show and the
// sealed token the page posts back with the first code. The server keeps no
// state: the token carries the secret, encrypted and bound.
func newEnrolment(pg *PasswordGates, gate, tenant, bindTo, account string) (map[string]any, error) {
	secret, err := password.NewTOTPSecret()
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(enrolmentBody{Secret: secret, Expires: time.Now().Add(enrolmentTTL).Unix()})
	if err != nil {
		return nil, err
	}
	sealed, err := pg.sealer.Seal(body, enrolmentIdentity(tenant, bindTo))
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(sealed)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"secret":      password.TOTPSecretText(secret),
		"otpauth_uri": password.TOTPURI("loomcycle "+gate, account, secret),
		"enrolment":   base64.RawURLEncoding.EncodeToString(raw),
	}, nil
}

// openEnrolment checks the first code against an enrolment token and returns
// the secret and the step the code was for.
func openEnrolment(pg *PasswordGates, tenant, bindTo, token, code string) ([]byte, int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) > 4096 {
		return nil, 0, errEnrolmentInvalid
	}
	var sealed credential.Sealed
	if json.Unmarshal(raw, &sealed) != nil {
		return nil, 0, errEnrolmentInvalid
	}
	plain, err := pg.sealer.Open(sealed, enrolmentIdentity(tenant, bindTo))
	if err != nil {
		return nil, 0, errEnrolmentInvalid
	}
	var body enrolmentBody
	if json.Unmarshal(plain, &body) != nil || time.Now().Unix() > body.Expires {
		return nil, 0, errEnrolmentInvalid
	}
	step, ok := password.VerifyTOTP(body.Secret, code, time.Now())
	if !ok {
		return nil, 0, errOTPInvalid
	}
	return body.Secret, step, nil
}

// secondFactorRows seals a confirmed TOTP secret for the subject and mints
// ten recovery codes, returning the store rows and the codes to show once.
func secondFactorRows(pg *PasswordGates, tenant, subject string, secret []byte, step int64, now time.Time) (*store.AuthSecondFactor, []string, error) {
	sealed, err := password.SealTOTP(pg.sealer, tenant, subject, secret)
	if err != nil {
		return nil, nil, err
	}
	codes, err := password.NewRecoveryCodes(password.RecoveryCodeCount)
	if err != nil {
		return nil, nil, err
	}
	hashes := make([]string, len(codes))
	for i, c := range codes {
		hashes[i] = pg.hasher.RecoveryHash(c)
	}
	return &store.AuthSecondFactor{
		TOTP:           store.UserTOTPRow{TenantID: tenant, Subject: subject, Sealed: sealed, CreatedAt: now, ConfirmedAt: now, LastStep: step},
		RecoveryHashes: hashes,
	}, codes, nil
}

// policyError answers a password the policy refuses.
func writePolicyError(w http.ResponseWriter, err error) {
	var pe *password.PolicyError
	code := "password_refused"
	switch {
	case errors.Is(err, password.ErrTooShort):
		code = "password_too_short"
	case errors.Is(err, password.ErrTooLong):
		code = "password_too_long"
	case errors.Is(err, password.ErrBreached):
		code = "password_breached"
	case errors.Is(err, password.ErrContextual):
		code = "password_is_login"
	}
	body := map[string]any{"code": code, "error": err.Error()}
	if errors.As(err, &pe) && pe.MinLength > 0 {
		body["min_length"] = pe.MinLength
	}
	writeJSONErrorBody(w, http.StatusBadRequest, body)
}

// writeTooManyAttempts answers a sign-in that was not checked. A full hasher
// queue empties in under a second, so that refusal says when to come back; a
// held address or login is not told how long it is held.
func writeTooManyAttempts(w http.ResponseWriter, err error) {
	if errors.Is(err, password.ErrBusy) {
		w.Header().Set("Retry-After", "1")
	}
	writeJSONError(w, http.StatusTooManyRequests, "too_many_attempts", "too many attempts; wait and try again")
}

// unauthenticatedPost is the common front of the invite and reset endpoints:
// same-origin, a store, a transport that may carry a session, and the source
// not held back. It decodes the body into req.
func (s *Server) unauthenticatedPost(w http.ResponseWriter, r *http.Request, pg *PasswordGates, scope string, req any) (string, bool) {
	if r.Header.Get(uiRequestHeader) != "1" || !sameOrigin(r) {
		writeJSONError(w, http.StatusForbidden, "cross_site_refused", "this request must come from this server's own pages")
		return "", false
	}
	if pg == nil || !s.requireStore(w) {
		if pg == nil {
			writeJSONError(w, http.StatusNotFound, "link_invalid", "this link is not valid")
		}
		return "", false
	}
	src := pg.sourceKey(scope, s.clientSource(r))
	if s.sourceBlocked(r.Context(), src) {
		writeJSONError(w, http.StatusTooManyRequests, "too_many_attempts", "too many attempts; wait and try again")
		return "", false
	}
	if !decodeStrict(w, r, req) {
		return "", false
	}
	return src, true
}

// linkInvalid answers a code that is unknown, used, revoked or expired — one
// answer for all, and the source is charged a failure.
func (s *Server) linkInvalid(w http.ResponseWriter, ctx context.Context, pg *PasswordGates, src string) {
	// The code names no gate yet, so the default lockout paces the source.
	th := password.Throttle{MaxFailures: password.DefaultMaxFailures, Lockout: password.DefaultLockout}
	s.recordSourceFailure(ctx, src, th.SourceBlockFor)
	writeJSONError(w, http.StatusNotFound, "link_invalid", "this link is not valid; it may have been used or have expired")
}

// reserveCode admits one submission against an invite or reset code, or
// writes the refusal (ok=false): the code has been hammered with bad
// submissions, or as many are in progress as its failures leave room for. The
// caller keeps the place until it returns: the second factor is checked, and
// a wrong one recorded (codeFailure), inside it, so wrong codes posted
// together are checked no faster than posted in turn.
func (s *Server) reserveCode(w http.ResponseWriter, ctx context.Context, g PasswordGateSettings, codeHash string) (*checkPlace, bool) {
	var patience checkPatience
	place, ok := s.reserveCheck(ctx, "code:"+codeHash, g.Throttle.CodeBlockFor, &patience)
	if !ok {
		writeJSONError(w, http.StatusTooManyRequests, "too_many_attempts", "too many attempts on this link; wait and try again")
		return nil, false
	}
	return place, true
}

func (s *Server) codeFailure(ctx context.Context, g PasswordGateSettings, codeHash string) {
	s.recordSourceFailure(ctx, "code:"+codeHash, g.Throttle.CodeBlockFor)
}

// --- invites ---

type inviteCodeRequest struct {
	Code string `json:"code"`
	// App is the ?app= of the link the page was opened from: the info
	// answer then carries that app's public branding.
	App string `json:"app,omitempty"`
}

type redeemInviteRequest struct {
	Code          string `json:"code"`
	Login         string `json:"login"`
	Password      string `json:"password"`
	TOTPEnrolment string `json:"totp_enrolment"`
	TOTPCode      string `json:"totp_code"`
	// OTP and WebAuthn confirm the existing second factor of the account an
	// attach invite names (linkSecondFactor).
	OTP      string         `json:"otp,omitempty"`
	WebAuthn *passkeyAnswer `json:"webauthn,omitempty"`
}

// liveInvite resolves an invite code to a live invite on a configured gate.
func (s *Server) liveInvite(ctx context.Context, pg *PasswordGates, code string) (store.AuthInviteRow, PasswordGateSettings, bool) {
	if !password.WellFormedCode(password.InvitePrefix, code) {
		return store.AuthInviteRow{}, PasswordGateSettings{}, false
	}
	inv, err := s.store.AuthInviteGetByCode(ctx, password.HashCode(code))
	if err != nil || !inv.Live(time.Now()) {
		return store.AuthInviteRow{}, PasswordGateSettings{}, false
	}
	g, ok := pg.byName[inv.Gate]
	return inv, g, ok
}

// handleInviteInfo serves POST /v1/_auth/invite/info: what the invite page
// needs to render — the gate, a fixed login if any, whether a second factor
// is required (with a fresh enrolment), the minimum password length. Nothing
// about the tenant.
func (s *Server) handleInviteInfo(w http.ResponseWriter, r *http.Request) {
	pg := s.pwGates.p.Load()
	var req inviteCodeRequest
	src, ok := s.unauthenticatedPost(w, r, pg, "invite", &req)
	if !ok {
		return
	}
	inv, g, ok := s.liveInvite(r.Context(), pg, req.Code)
	if !ok {
		s.linkInvalid(w, r.Context(), pg, src)
		return
	}
	out := map[string]any{"gate": g.Name, "login": inv.Login, "email": inv.Email, "require_mfa": g.RequireMFA,
		"min_length": password.MinLengthSoleFactor, "min_length_with_mfa": password.MinLengthWithMFA, "expires_at": inv.ExpiresAt}
	if app := s.linkApp(r.Context(), req.App, inv.TenantID); app != nil {
		out["app"] = app
	}
	account := inv.Login
	if account == "" {
		account = inv.Email
	}
	if inv.Subject != "" {
		_, hasTOTP, hasPasskey, err := s.accountSecondFactors(r.Context(), inv.TenantID, inv.Subject)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not read the account")
			return
		}
		if hasTOTP || hasPasskey {
			// The account confirms the factor it has; it is offered no new one.
			out["has_totp"], out["has_passkey"] = hasTOTP, hasPasskey
			writeJSON(w, http.StatusOK, out)
			return
		}
	}
	enrol, err := newEnrolment(pg, g.Name, inv.TenantID, "invite:"+inv.CodeHash, account)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "could not prepare the authenticator enrolment")
		return
	}
	out["totp"] = enrol
	writeJSON(w, http.StatusOK, out)
}

// handleRedeemInvite serves POST /v1/_auth/invite: the invitee takes a
// login, sets a password (and a second factor when the gate requires one),
// and is signed in. One transaction writes the user, the login, the password
// and the factor and consumes the invite; nothing is written if any of it
// fails, and the invite stays usable.
func (s *Server) handleRedeemInvite(w http.ResponseWriter, r *http.Request) {
	pg := s.pwGates.p.Load()
	var req redeemInviteRequest
	src, ok := s.unauthenticatedPost(w, r, pg, "invite", &req)
	if !ok {
		return
	}
	ctx := r.Context()
	if msg := s.sessionRefusal(r); msg != "" {
		writeJSONError(w, http.StatusForbidden, "insecure_transport", msg)
		return
	}
	inv, g, ok := s.liveInvite(ctx, pg, req.Code)
	if !ok {
		s.linkInvalid(w, ctx, pg, src)
		return
	}
	place, ok := s.reserveCode(w, ctx, g, inv.CodeHash)
	if !ok {
		return
	}
	defer place.leave()
	login := inv.Login
	if login == "" {
		raw := req.Login
		if strings.TrimSpace(raw) == "" {
			raw = inv.Email
		}
		var err error
		if login, err = password.NormalizeLogin(raw); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_login", err.Error())
			return
		}
	} else if strings.TrimSpace(req.Login) != "" {
		if n, err := password.NormalizeLogin(req.Login); err != nil || n != login {
			writeJSONError(w, http.StatusBadRequest, "login_fixed", "this invitation is for the login "+login)
			return
		}
	}
	// An invite that attaches a password to an existing account with a
	// second factor (a passkey account) must confirm that factor: the link
	// alone must not add a password and a TOTP of the holder's choosing.
	// The password policy is checked before the factor is: answering the
	// factor spends it (a TOTP step, a recovery code, a passkey ceremony),
	// and a policy refusal must leave it to answer again.
	hasFactor := false
	if inv.Subject != "" {
		_, hasTOTP, hasPasskey, err := s.accountSecondFactors(ctx, inv.TenantID, inv.Subject)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not read the account")
			return
		}
		hasFactor = hasTOTP || hasPasskey
	}
	withMFA := g.RequireMFA || req.TOTPEnrolment != "" || hasFactor
	pass, err := password.Normalize(req.Password)
	if err == nil {
		err = pg.policy.Check(pass, withMFA, login, inv.Email)
	}
	if err != nil {
		writePolicyError(w, err)
		return
	}
	existingFactor, existingRequired := "", false
	if inv.Subject != "" {
		var ok bool
		existingFactor, _, existingRequired, ok = s.linkSecondFactor(w, ctx, pg, g, inv.TenantID, inv.Subject, "invite:"+inv.CodeHash,
			req.OTP, req.WebAuthn, req.TOTPEnrolment)
		if !ok {
			return
		}
	}
	now := time.Now().UTC()
	subject := inv.Subject
	if subject == "" {
		if subject, err = password.NewSubject(g.Name); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not create the account")
			return
		}
	}
	var factor *store.AuthSecondFactor
	var recovery []string
	amr := []string{amrPassword}
	if existingRequired {
		amr = append(amr, existingFactor)
	} else if req.TOTPEnrolment != "" {
		secret, step, err := openEnrolment(pg, inv.TenantID, "invite:"+inv.CodeHash, req.TOTPEnrolment, req.TOTPCode)
		if err != nil {
			s.codeFailure(ctx, g, inv.CodeHash)
			writeJSONError(w, http.StatusBadRequest, "invalid_totp", "the authenticator code was not accepted; scan the code again")
			return
		}
		if factor, recovery, err = secondFactorRows(pg, inv.TenantID, subject, secret, step, now); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not store the authenticator")
			return
		}
		amr = append(amr, amrOTP)
	} else if g.RequireMFA {
		writeJSONError(w, http.StatusBadRequest, "totp_required", "this sign-in requires an authenticator app")
		return
	}
	// A website's link to an existing user is held to the floor again now:
	// the user may have been promoted since the link was issued. Its manager
	// groups too (RFC HT D8): still listed, and still inert.
	if inv.IssuedByManager && !s.managerInviteStillAllowed(ctx, &g, inv) {
		if _, err := s.store.AuthInviteRevoke(ctx, inv.InviteID, now); err != nil {
			slog.Warn("authgate: revoking a refused invite failed", "err", err)
		}
		s.linkInvalid(w, ctx, pg, src)
		return
	}
	phc, kid, err := pg.hasher.Hash(ctx, pass)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "could not store the password")
		return
	}
	red := store.AuthInviteRedemption{
		CodeHash: inv.CodeHash, Now: now, SecondFactor: factor,
		Identity:   store.UserIdentityRow{TenantID: inv.TenantID, Subject: subject, Gate: g.Name, ExternalSubject: login, Email: inv.Email, CreatedAt: now},
		Credential: store.UserCredentialRow{TenantID: inv.TenantID, Subject: subject, Kind: store.CredentialKindPassword, PHC: phc, PepperKID: kid, UpdatedAt: now},
	}
	if inv.Subject == "" {
		red.User = &store.UserRow{TenantID: inv.TenantID, Subject: subject, AccessMode: inv.AccessMode,
			Status: redeemedUserStatus(g, inv), CreatedAt: now, CreatedBy: "invite:" + inv.InviteID}
	}
	if b := s.floorNewUserBudget(); b != nil && red.User != nil {
		// The deployment's new_user budget goes in with the user, in the
		// redemption's transaction: the user never runs uncapped, and a
		// redemption the store refuses leaves no budget row behind.
		red.Budget = &store.TokenLimitRow{TenantID: inv.TenantID, Scope: "user", ScopeID: subject,
			SoftLimit: b.SoftLimit, HardLimit: b.HardLimit, UpdatedAt: now, UpdatedBy: "gate:" + g.Name}
	}
	if inv.Bootstrap && red.User != nil {
		// A tenant's first owner is its operator (owner decision, Q6): the
		// binding goes in with the user, in the same transaction.
		b := ownerBinding(inv.TenantID, subject, "invite:"+inv.InviteID)
		red.OwnerBinding = &b
	}
	if err := s.store.AuthInviteRedeem(ctx, red); err != nil {
		var conflict *store.ErrConflict
		switch {
		case errors.As(err, &conflict) && conflict.Kind == "user_identity":
			writeJSONError(w, http.StatusConflict, "login_taken", "that login is taken; choose another")
		case errors.As(err, &conflict) && conflict.Kind == "tenant_not_empty":
			writeJSONError(w, http.StatusConflict, "link_invalid", "this invitation can no longer be used")
		case isNotFound(err):
			s.linkInvalid(w, ctx, pg, src)
		default:
			slog.Error("authgate: redeeming an invite failed", "err", err)
			writeJSONError(w, http.StatusInternalServerError, "internal", "the invitation could not be redeemed")
		}
		return
	}
	if red.User != nil {
		s.joinInviteGroups(ctx, g, inv, subject)
	}
	if red.Budget != nil {
		s.loadUserLimit(ctx, inv.TenantID, subject)
	}
	if red.OwnerBinding != nil {
		s.aclChanged(ctx, inv.TenantID, "auth_owner_bound", subject)
	}
	s.recordGateAudit(ctx, "auth_invite_redeemed", g.Name, inv.InviteID, inv.TenantID, subject, floorTarget{})
	s.recordGateAudit(ctx, "auth_password_set", g.Name, inv.InviteID, inv.TenantID, subject, floorTarget{})
	if !s.startPasswordSession(w, r, g.Name, inv.TenantID, subject, amr) {
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"redirect": redirectAfter(g, inv.ReturnTo), "login": login, "recovery_codes": recovery})
}

// redeemedUserStatus is the status a NEW user an invite creates starts with.
// Only a website's (auth:manage) invite on a gate with new_user.status:
// pending makes it pending: an operator's or an admin's own invite is the
// approval, and a tenant's bootstrap owner is the one who approves the rest.
func redeemedUserStatus(g PasswordGateSettings, inv store.AuthInviteRow) string {
	if g.NewUserStatus == store.UserStatusPending && inv.IssuedByManager && !inv.Bootstrap {
		return store.UserStatusPending
	}
	return "active"
}

// joinInviteGroups adds a new user to the gate's floor groups that exist in
// its tenant (RFC FA §3.7a) and to the invite's groups. A failure leaves the
// user with less than the invite named, never more.
func (s *Server) joinInviteGroups(ctx context.Context, g PasswordGateSettings, inv store.AuthInviteRow, subject string) {
	names := append(append([]string(nil), floorOf(&g).groups...), inv.Groups...)
	added := false
	for _, n := range names {
		if s.inviteJoinKeptOut(ctx, g, inv, subject, n) {
			continue
		}
		err := s.store.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: inv.TenantID, GroupName: n,
			MemberKind: store.GroupMemberUser, MemberID: subject, AddedBy: "invite:" + inv.InviteID})
		var conflict *store.ErrConflict
		switch {
		case err == nil:
			added = true
		case isNotFound(err), errors.As(err, &conflict):
			// A floor group the tenant does not have, or already a member.
		default:
			slog.Warn("authgate: adding an invited user to a group failed", "group", n, "err", err)
		}
	}
	if added {
		s.aclChanged(ctx, inv.TenantID, "group_member_added", "invite:"+inv.InviteID)
	}
}

// redirectAfter is where the browser goes after a redemption: the invite's
// return_to when it is still allowed, else the Web UI.
func redirectAfter(g PasswordGateSettings, returnTo string) string {
	if returnTo != "" && validReturnTo(g, returnTo) {
		return returnTo
	}
	return "/ui/"
}

// managerLinkStillAllowed re-applies the floor to an auth:manage link's
// target at redemption (closing the window between issue and use), auditing
// a refusal or a recovery.
func (s *Server) managerLinkStillAllowed(ctx context.Context, g *PasswordGateSettings, tenant, subject, op string) bool {
	above, u, err := s.aboveFloor(ctx, tenant, subject, g)
	if isNotFound(err) || !above {
		return err == nil || isNotFound(err)
	}
	if err == nil && g.ManagerMayRecoverOwners {
		s.recordAuthAudit(audit.Event{Action: "auth_manage_recovery", AuthGate: g.Name, AuthReason: op, AuthRecovery: true,
			AuthTargetAccessMode: u.AccessMode, TargetTenant: tenant, TargetSubject: subject})
		return true
	}
	s.recordAuthAudit(audit.Event{Action: "auth_manage_refused", AuthGate: g.Name, AuthReason: op,
		AuthTargetAccessMode: u.AccessMode, TargetTenant: tenant, TargetSubject: subject})
	return false
}

// --- resets ---

type completeResetRequest struct {
	Code          string         `json:"code"`
	Password      string         `json:"password"`
	OTP           string         `json:"otp"`
	WebAuthn      *passkeyAnswer `json:"webauthn,omitempty"`
	TOTPEnrolment string         `json:"totp_enrolment"`
	TOTPCode      string         `json:"totp_code"`
}

// accountSecondFactors reports what second factor an account already has: a
// confirmed TOTP, and any passkey at all (a flagged one included — the
// account chose a passkey, so a link must not replace it with a factor of
// the link holder's choosing).
func (s *Server) accountSecondFactors(ctx context.Context, tenant, subject string) (totp store.UserTOTPRow, hasTOTP, hasPasskey bool, err error) {
	if totp, hasTOTP, err = s.confirmedTOTP(ctx, tenant, subject); err != nil {
		return
	}
	keys, err := s.store.UserPasskeyList(ctx, tenant, subject)
	return totp, hasTOTP, len(keys) > 0, err
}

// linkSecondFactor is what a reset link (or an invite that attaches a
// password to an existing user) must present when the account already has a
// second factor: a code from its TOTP, or an answer from one of its
// passkeys, in a ceremony bound to the link's code. The link alone never
// passes it, and a new TOTP enrolment is refused for such an account (a link
// holder must not install a factor of their own). required is false when
// the account has none, and the caller applies its enrolment rules; ok is
// false when the refusal was written. answeredKey is the credential id of
// the passkey that answered, when one did.
func (s *Server) linkSecondFactor(w http.ResponseWriter, ctx context.Context, pg *PasswordGates, g PasswordGateSettings,
	tenant, subject, binding, otp string, wa *passkeyAnswer, enrolment string) (method string, answeredKey []byte, required, ok bool) {
	totp, hasTOTP, hasPasskey, err := s.accountSecondFactors(ctx, tenant, subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "could not read the account")
		return "", nil, true, false
	}
	if !hasTOTP && !hasPasskey {
		return "", nil, false, true
	}
	if enrolment != "" {
		writeJSONError(w, http.StatusBadRequest, "second_factor_exists",
			"this account already has a second factor; confirm with it instead of adding a new one")
		return "", nil, true, false
	}
	var keys []store.UserPasskeyRow
	if hasPasskey && s.cfg().ResolvedAuth.Passkeys != nil {
		if keys, err = s.livePasskeys(ctx, tenant, subject); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not read the account")
			return "", nil, true, false
		}
	}
	failed := func() (string, []byte, bool, bool) {
		s.codeFailure(ctx, g, strings.TrimPrefix(strings.TrimPrefix(binding, "reset:"), "invite:"))
		writeJSONError(w, http.StatusUnauthorized, "invalid_otp", "that code was not accepted")
		return "", nil, true, false
	}
	switch {
	case wa != nil && len(keys) > 0:
		_, answered, err := s.passkeyAssertionKey(ctx, ceremonyLinkFactor, g.Name, tenant, subject, binding,
			protocol.VerificationPreferred, keys, wa)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not check the passkey")
			return "", nil, true, false
		}
		if answered == nil {
			return failed()
		}
		return amrWebAuthn, answered, true, true
	case hasTOTP && strings.TrimSpace(otp) != "":
		m, verified, err := s.checkSecondFactor(ctx, pg, tenant, subject, totp, otp)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not check the code")
			return "", nil, true, false
		}
		if !verified {
			return failed()
		}
		return m, nil, true, true
	case len(keys) > 0:
		offer, _, err := s.passkeyAssertion(ctx, ceremonyLinkFactor, g.Name, tenant, subject, binding,
			protocol.VerificationPreferred, keys, nil)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not begin the passkey check")
			return "", nil, true, false
		}
		writeSecondFactorRequired(w, &secondFactorChallenge{offer: offer, otp: hasTOTP})
		return "", nil, true, false
	case hasTOTP:
		writeJSONError(w, http.StatusUnauthorized, "otp_required", "enter the code from your authenticator app or a recovery code")
		return "", nil, true, false
	}
	writeJSONError(w, http.StatusForbidden, "second_factor_unavailable",
		"this account's passkey cannot be used on this server right now; ask an operator to remove its credentials, then use a new link")
	return "", nil, true, false
}

func (s *Server) liveReset(ctx context.Context, pg *PasswordGates, code string) (store.AuthResetRow, PasswordGateSettings, bool) {
	if !password.WellFormedCode(password.ResetPrefix, code) {
		return store.AuthResetRow{}, PasswordGateSettings{}, false
	}
	rs, err := s.store.AuthResetGetByCode(ctx, password.HashCode(code))
	if err != nil || !rs.Live(time.Now()) {
		return store.AuthResetRow{}, PasswordGateSettings{}, false
	}
	g, ok := pg.byName[rs.Gate]
	return rs, g, ok
}

// confirmedTOTP returns the subject's confirmed TOTP row, if any.
func (s *Server) confirmedTOTP(ctx context.Context, tenant, subject string) (store.UserTOTPRow, bool, error) {
	row, err := s.store.UserTOTPGet(ctx, tenant, subject)
	if isNotFound(err) {
		return store.UserTOTPRow{}, false, nil
	}
	if err != nil {
		return store.UserTOTPRow{}, false, err
	}
	return row, !row.ConfirmedAt.IsZero(), nil
}

// handleResetInfo serves POST /v1/_auth/reset/info.
func (s *Server) handleResetInfo(w http.ResponseWriter, r *http.Request) {
	pg := s.pwGates.p.Load()
	var req inviteCodeRequest
	src, ok := s.unauthenticatedPost(w, r, pg, "reset", &req)
	if !ok {
		return
	}
	ctx := r.Context()
	rs, g, ok := s.liveReset(ctx, pg, req.Code)
	if !ok {
		s.linkInvalid(w, ctx, pg, src)
		return
	}
	login := ""
	if ids, err := s.store.UserIdentityListSubject(ctx, rs.TenantID, rs.Subject); err == nil {
		for _, id := range ids {
			if id.Gate == g.Name {
				login = id.ExternalSubject
			}
		}
	}
	_, hasTOTP, hasPasskey, err := s.accountSecondFactors(ctx, rs.TenantID, rs.Subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := map[string]any{"gate": g.Name, "login": login, "has_totp": hasTOTP, "has_passkey": hasPasskey, "require_mfa": g.RequireMFA,
		"min_length": password.MinLengthSoleFactor, "min_length_with_mfa": password.MinLengthWithMFA, "expires_at": rs.ExpiresAt}
	if app := s.linkApp(ctx, req.App, rs.TenantID); app != nil {
		out["app"] = app
	}
	// An account with a second factor confirms it; it is never offered a new
	// one through the link.
	if !hasTOTP && !hasPasskey {
		enrol, err := newEnrolment(pg, g.Name, rs.TenantID, "reset:"+rs.CodeHash, login)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not prepare the authenticator enrolment")
			return
		}
		out["totp"] = enrol
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCompleteReset serves POST /v1/_auth/reset: a new password for the
// link's user. A user with an authenticator must also give a code from it (or
// a recovery code): the link alone does not bypass the second factor. It ends
// every session made from the old password (the binding is the PHC string)
// and retires the user's delegated API tokens, since a reset is how a
// compromised account is recovered.
func (s *Server) handleCompleteReset(w http.ResponseWriter, r *http.Request) {
	pg := s.pwGates.p.Load()
	var req completeResetRequest
	src, ok := s.unauthenticatedPost(w, r, pg, "reset", &req)
	if !ok {
		return
	}
	ctx := r.Context()
	if msg := s.sessionRefusal(r); msg != "" {
		writeJSONError(w, http.StatusForbidden, "insecure_transport", msg)
		return
	}
	rs, g, ok := s.liveReset(ctx, pg, req.Code)
	if !ok {
		s.linkInvalid(w, ctx, pg, src)
		return
	}
	place, ok := s.reserveCode(w, ctx, g, rs.CodeHash)
	if !ok {
		return
	}
	defer place.leave()
	now := time.Now().UTC()
	login := ""
	if ids, err := s.store.UserIdentityListSubject(ctx, rs.TenantID, rs.Subject); err == nil {
		for _, id := range ids {
			if id.Gate == g.Name {
				login = id.ExternalSubject
			}
		}
	}
	// The password policy is checked before the factor is: answering the
	// factor spends it (a TOTP step, a recovery code, a passkey ceremony),
	// and a policy refusal must leave it to answer again.
	_, hasTOTP, hasPasskey, err := s.accountSecondFactors(ctx, rs.TenantID, rs.Subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "could not read the account")
		return
	}
	// When the password being replaced was set: the passkeys added after it
	// go with it (below). Read now, before the write moves it and before the
	// factor is spent, so a fault refuses the reset with nothing changed.
	setAt, err := s.passwordSetAt(ctx, rs.TenantID, rs.Subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "could not read the account")
		return
	}
	pass, err := password.Normalize(req.Password)
	if err == nil {
		err = pg.policy.Check(pass, hasTOTP || hasPasskey || req.TOTPEnrolment != "", login)
	}
	if err != nil {
		writePolicyError(w, err)
		return
	}
	amr := []string{amrPassword}
	var factor *store.AuthSecondFactor
	var recovery []string
	method, answeredKey, required, ok := s.linkSecondFactor(w, ctx, pg, g, rs.TenantID, rs.Subject, "reset:"+rs.CodeHash, req.OTP, req.WebAuthn, req.TOTPEnrolment)
	if !ok {
		return
	}
	switch {
	case required:
		amr = append(amr, method)
	case req.TOTPEnrolment != "":
		secret, step, err := openEnrolment(pg, rs.TenantID, "reset:"+rs.CodeHash, req.TOTPEnrolment, req.TOTPCode)
		if err != nil {
			s.codeFailure(ctx, g, rs.CodeHash)
			writeJSONError(w, http.StatusBadRequest, "invalid_totp", "the authenticator code was not accepted; scan the code again")
			return
		}
		if factor, recovery, err = secondFactorRows(pg, rs.TenantID, rs.Subject, secret, step, now); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not store the authenticator")
			return
		}
		amr = append(amr, amrOTP)
	case g.RequireMFA:
		writeJSONError(w, http.StatusBadRequest, "totp_required", "this sign-in requires an authenticator app")
		return
	}
	if rs.IssuedByManager && !s.managerLinkStillAllowed(ctx, &g, rs.TenantID, rs.Subject, "complete_reset") {
		if _, err := s.store.AuthRevokeManagerIssued(ctx, rs.TenantID, rs.Subject, now); err != nil {
			slog.Warn("authgate: revoking a refused reset failed", "err", err)
		}
		s.linkInvalid(w, ctx, pg, src)
		return
	}
	phc, kid, err := pg.hasher.Hash(ctx, pass)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "could not store the password")
		return
	}
	c := store.AuthResetCompletion{CodeHash: rs.CodeHash, Now: now, SecondFactor: factor,
		Credential: store.UserCredentialRow{TenantID: rs.TenantID, Subject: rs.Subject, Kind: store.CredentialKindPassword, PHC: phc, PepperKID: kid, UpdatedAt: now}}
	if err := s.store.AuthResetComplete(ctx, c); err != nil {
		if isNotFound(err) {
			s.linkInvalid(w, ctx, pg, src)
			return
		}
		slog.Error("authgate: completing a reset failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "the reset could not be completed")
		return
	}
	// A reset is what a person does when the password may be known to
	// someone else, and whoever knew it could add a passkey (a passkey
	// step-up asks for the current password): the passkeys added since the
	// password was last set go. Those from before are the person's own and
	// stay; an account that never had a password keeps all of its. So does
	// the passkey that answered this reset's second-factor check: whoever
	// completed the reset holds it and the link, and on a gate that requires
	// a second factor it may be the only one left. The person keeps a way in:
	// the new password. A removal that faults leaves that passkey listed in
	// the answer below for the person to remove.
	removed := []map[string]any{}
	if !setAt.IsZero() {
		keys, err := s.store.UserPasskeyList(ctx, rs.TenantID, rs.Subject)
		if err != nil {
			slog.Error("authgate: listing passkeys to remove after a reset failed", "err", err)
		}
		for _, k := range keys {
			if !k.CreatedAt.After(setAt) {
				continue
			}
			if answeredKey != nil && bytes.Equal(k.CredentialID, answeredKey) {
				s.recordAuthAudit(audit.Event{Action: "auth_passkey_kept", AuthGate: g.Name, AuthRecordID: rs.ResetID,
					AuthReason: "used_for_reset", TargetTenant: rs.TenantID, TargetSubject: rs.Subject})
				continue
			}
			ok, err := s.store.UserPasskeyDelete(ctx, rs.TenantID, rs.Subject, k.CredentialID)
			if err != nil {
				slog.Error("authgate: removing a passkey after a reset failed", "err", err)
				continue
			}
			if ok {
				removed = append(removed, map[string]any{"name": k.Name, "created_at": k.CreatedAt.UTC()})
				s.recordAuthAudit(audit.Event{Action: "auth_passkey_removed", AuthGate: g.Name, AuthRecordID: rs.ResetID,
					AuthReason: "password_reset", TargetTenant: rs.TenantID, TargetSubject: rs.Subject})
			}
		}
	}
	// Every way in made before the reset ends — app sign-ins, delegated and
	// device-login tokens, and every Web UI session, a passkey or identity
	// one included. This browser gets a new session below.
	if _, err := s.endSubjectCredentials(ctx, rs.TenantID, rs.Subject, teardownPasswordReset); err != nil {
		slog.Error("authgate: ending sign-ins after a reset failed", "err", err)
	}
	s.recordGateAudit(ctx, "auth_password_set", g.Name, rs.ResetID, rs.TenantID, rs.Subject, floorTarget{})
	if !s.startPasswordSession(w, r, g.Name, rs.TenantID, rs.Subject, amr) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"redirect": "/ui/", "login": login, "recovery_codes": recovery,
		"passkeys": s.resetPasskeyNotice(ctx, rs.TenantID, rs.Subject, answeredKey), "removed_passkeys": removed})
}

// passwordSetAt is when the subject's password was last set (a rehash does
// not move it), or zero when the subject has none.
func (s *Server) passwordSetAt(ctx context.Context, tenant, subject string) (time.Time, error) {
	cred, err := s.store.UserCredentialGet(ctx, tenant, subject, store.CredentialKindPassword)
	if isNotFound(err) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return cred.UpdatedAt, nil
}

// resetPasskeyNotice names the passkeys a reset kept (name, when added, when
// last used) in its answer: those added before the password was last set,
// and the one that answered the reset (marked used_for_reset). The person is
// shown them to check, and removes one that is not theirs from the account
// page. Never a credential id or key. A read fault names none rather than
// failing the reset that already happened.
func (s *Server) resetPasskeyNotice(ctx context.Context, tenant, subject string, answeredKey []byte) []map[string]any {
	out := []map[string]any{}
	rows, err := s.store.UserPasskeyList(ctx, tenant, subject)
	if err != nil {
		slog.Error("authgate: listing passkeys after a reset failed", "err", err)
		return out
	}
	for _, k := range rows {
		e := map[string]any{"name": k.Name, "created_at": k.CreatedAt.UTC()}
		if !k.LastUsedAt.IsZero() {
			e["last_used_at"] = k.LastUsedAt.UTC()
		}
		if answeredKey != nil && bytes.Equal(k.CredentialID, answeredKey) {
			e["used_for_reset"] = true
		}
		out = append(out, e)
	}
	return out
}

// --- self-service (a signed-in password-gate session) ---

// selfService resolves the caller's password gate and identity from its
// session: only a session of a password gate may use these routes.
func (s *Server) selfService(w http.ResponseWriter, r *http.Request) (*passwordGate, store.UISessionRow, string, bool) {
	if refusedAwayFromHome(w, r) {
		return nil, store.UISessionRow{}, "", false
	}
	a, ok := uiAuthFrom(r.Context())
	if !ok || a.session == nil {
		writeJSONError(w, http.StatusForbidden, "session_required", "sign in through a password gate in the Web UI")
		return nil, store.UISessionRow{}, "", false
	}
	pw, ok := s.passwordGateNamed(a.session.Gate)
	if !ok {
		writeJSONError(w, http.StatusForbidden, "session_required", "sign in through a password gate in the Web UI")
		return nil, store.UISessionRow{}, "", false
	}
	ids, err := s.store.UserIdentityListSubject(r.Context(), a.session.TenantID, a.session.Subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return nil, store.UISessionRow{}, "", false
	}
	for _, id := range ids {
		if id.Gate == pw.g.Name {
			return pw, *a.session, id.ExternalSubject, true
		}
	}
	writeJSONError(w, http.StatusForbidden, "session_required", "this account has no login at its gate")
	return nil, store.UISessionRow{}, "", false
}

// reauthenticate is the step-up a sensitive self-service action takes: the
// current password (and the second factor, when the account has one), through
// the same throttled check as a login.
func (s *Server) reauthenticate(w http.ResponseWriter, r *http.Request, pw *passwordGate, sess store.UISessionRow, login, current string, f secondFactor) bool {
	id, _, err := s.verifyPassword(r.Context(), pw, login, current, f, s.clientSource(r))
	var challenge *secondFactorChallenge
	switch {
	case err == nil && id.TenantID == sess.TenantID && id.Subject == sess.Subject:
		return true
	case errors.As(err, &challenge):
		writeSecondFactorRequired(w, challenge)
	case errors.Is(err, errOTPRequired):
		writeJSONError(w, http.StatusUnauthorized, "otp_required", "enter the code from your authenticator app or a recovery code")
	case errors.Is(err, errTooManyAttempts):
		writeTooManyAttempts(w, err)
	case err == nil, errors.Is(err, authgate.ErrInvalidCredential), errors.Is(err, errOTPInvalid), errors.Is(err, errMFAEnrolment),
		errors.Is(err, errSecondFactorUnavailable):
		logStepUpRefused(r.Context(), sess, reauthRefusal(err))
		writeJSONError(w, http.StatusUnauthorized, "reauth_failed", "the current password or code was not accepted")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
	}
	return false
}

// reauthRefusal says in the log which check refused a step-up: its caller gets
// one answer for all of them. It is given the error, which never holds what
// was typed.
func reauthRefusal(err error) string {
	switch {
	case err == nil:
		return "the login belongs to another account"
	case errors.Is(err, errOTPInvalid):
		return "second factor wrong or already used"
	case errors.Is(err, errMFAEnrolment):
		return "the gate requires a second factor and the account has no second factor"
	case errors.Is(err, errSecondFactorUnavailable):
		return "the account's second factor cannot be used on this server now"
	}
	return "password refused, or the account is locked or disabled"
}

func logStepUpRefused(ctx context.Context, sess store.UISessionRow, reason string) {
	slog.WarnContext(ctx, "auth: step-up refused", "gate", sess.Gate, "tenant", sess.TenantID, "subject", sess.Subject, "reason", reason)
}

type changePasswordRequest struct {
	CurrentPassword string         `json:"current_password"`
	NewPassword     string         `json:"new_password"`
	OTP             string         `json:"otp"`
	WebAuthn        *passkeyAnswer `json:"webauthn,omitempty"`
}

// handleChangePassword serves POST /v1/_auth/password. The new password ends
// every other sign-in of the person — app sign-ins, delegated and device-login
// tokens, and every Web UI session — and this browser gets a new session.
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	pw, sess, login, ok := s.selfService(w, r)
	if !ok {
		return
	}
	var req changePasswordRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if !s.reauthenticate(w, r, pw, sess, login, req.CurrentPassword, secondFactor{otp: req.OTP, webauthn: req.WebAuthn}) {
		return
	}
	ctx := r.Context()
	_, hasTOTP, err := s.confirmedTOTP(ctx, sess.TenantID, sess.Subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	pass, err := password.Normalize(req.NewPassword)
	if err == nil {
		err = pw.pg.policy.Check(pass, hasTOTP, login)
	}
	if err != nil {
		writePolicyError(w, err)
		return
	}
	phc, kid, err := pw.pg.hasher.Hash(ctx, pass)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "could not store the password")
		return
	}
	if err := s.store.UserCredentialSet(ctx, store.UserCredentialRow{TenantID: sess.TenantID, Subject: sess.Subject,
		Kind: store.CredentialKindPassword, PHC: phc, PepperKID: kid, UpdatedAt: time.Now().UTC()}); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	s.recordGateAudit(ctx, "auth_password_set", pw.g.Name, "", sess.TenantID, sess.Subject, floorTarget{})
	s.endOtherSignIns(ctx, sess)
	if !s.startPasswordSession(w, r, pw.g.Name, sess.TenantID, sess.Subject, sess.AMR) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// endOtherSignIns ends every sign-in of a person who just set a new password
// from a signed-in session, the session itself included: its binding is the
// old password, so it could not go on anyway, and the caller starts a new
// one for this browser right after. A fault is logged, not answered: the
// password is already changed, and the person is better served by the new
// session than by an error that reads as if the change failed.
func (s *Server) endOtherSignIns(ctx context.Context, sess store.UISessionRow) {
	if _, err := s.endSubjectCredentials(ctx, sess.TenantID, sess.Subject, teardownPasswordChange); err != nil {
		slog.Error("authgate: ending sign-ins after a password change failed", "err", err)
	}
}

// endFactorSignIns ends what a person's removed second factor (a passkey,
// an authenticator app) may have been used to make: app sign-ins and
// delegated tokens, device-login ones included. Web UI sessions are left to
// their binding: one made with a removed passkey ends on its next request,
// and the browser that removed the factor stays signed in. A fault is
// logged: the factor is already gone.
func (s *Server) endFactorSignIns(ctx context.Context, sess store.UISessionRow) {
	if _, err := s.endSubjectCredentials(ctx, sess.TenantID, sess.Subject, teardownFactorRemoval); err != nil {
		slog.Error("authgate: ending sign-ins after a factor removal failed", "err", err)
	}
}

// handleTOTPBegin serves POST /v1/_auth/totp/begin: a fresh secret to scan.
func (s *Server) handleTOTPBegin(w http.ResponseWriter, r *http.Request) {
	pw, sess, login, ok := s.selfService(w, r)
	if !ok {
		return
	}
	enrol, err := newEnrolment(pw.pg, pw.g.Name, sess.TenantID, "self:"+sess.Subject, login)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "could not prepare the authenticator enrolment")
		return
	}
	writeJSON(w, http.StatusOK, enrol)
}

type confirmTOTPRequest struct {
	CurrentPassword string         `json:"current_password"`
	OTP             string         `json:"otp"`
	WebAuthn        *passkeyAnswer `json:"webauthn,omitempty"`
	Enrolment       string         `json:"enrolment"`
	Code            string         `json:"code"`
}

// handleTOTPConfirm serves POST /v1/_auth/totp/confirm: after re-entering the
// password (and the current factor, if one is being replaced) and a first code
// from the new app, the factor is stored and ten new recovery codes shown
// once.
func (s *Server) handleTOTPConfirm(w http.ResponseWriter, r *http.Request) {
	pw, sess, login, ok := s.selfService(w, r)
	if !ok {
		return
	}
	var req confirmTOTPRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if !s.reauthenticate(w, r, pw, sess, login, req.CurrentPassword, secondFactor{otp: req.OTP, webauthn: req.WebAuthn}) {
		return
	}
	ctx := r.Context()
	secret, step, err := openEnrolment(pw.pg, sess.TenantID, "self:"+sess.Subject, req.Enrolment, req.Code)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_totp", "the authenticator code was not accepted; scan the code again")
		return
	}
	now := time.Now().UTC()
	factor, codes, err := secondFactorRows(pw.pg, sess.TenantID, sess.Subject, secret, step, now)
	if err == nil {
		err = s.store.UserTOTPPut(ctx, factor.TOTP)
	}
	if err == nil {
		err = s.store.UserRecoveryCodesReplace(ctx, sess.TenantID, sess.Subject, factor.RecoveryHashes, now)
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "could not store the authenticator")
		return
	}
	s.recordGateAudit(ctx, "auth_totp_enrolled", pw.g.Name, "", sess.TenantID, sess.Subject, floorTarget{})
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

type removeTOTPRequest struct {
	CurrentPassword string         `json:"current_password"`
	OTP             string         `json:"otp"`
	WebAuthn        *passkeyAnswer `json:"webauthn,omitempty"`
	// NewPassword replaces a password that was long enough only beside the
	// authenticator (8 characters) with one that stands alone (15).
	NewPassword string `json:"new_password"`
}

// handleTOTPRemove serves DELETE /v1/_auth/totp. A gate that requires a
// second factor refuses it. Without the authenticator the password is the
// only factor, so it must meet the sole-factor policy: the current one, or a
// new_password set in the same request (before the authenticator goes, so a
// failure in between leaves the account with both, never with a weak
// password alone).
func (s *Server) handleTOTPRemove(w http.ResponseWriter, r *http.Request) {
	pw, sess, login, ok := s.selfService(w, r)
	if !ok {
		return
	}
	if pw.g.RequireMFA {
		writeJSONError(w, http.StatusForbidden, "mfa_required", "this sign-in requires an authenticator app")
		return
	}
	var req removeTOTPRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if !s.reauthenticate(w, r, pw, sess, login, req.CurrentPassword, secondFactor{otp: req.OTP, webauthn: req.WebAuthn}) {
		return
	}
	ctx := r.Context()
	newPass := req.NewPassword != ""
	candidate := req.CurrentPassword
	if newPass {
		candidate = req.NewPassword
	}
	norm, err := password.Normalize(candidate)
	if err == nil {
		err = pw.pg.policy.Check(norm, false, login)
	}
	if err != nil {
		if !newPass {
			writeJSONErrorBody(w, http.StatusBadRequest, map[string]any{"code": "password_too_weak_alone",
				"error": "without an authenticator your password is the only factor and must meet that policy; " +
					"send a new_password with the removal", "min_length": password.MinLengthSoleFactor})
			return
		}
		writePolicyError(w, err)
		return
	}
	if newPass {
		phc, kid, err := pw.pg.hasher.Hash(ctx, norm)
		if err == nil {
			err = s.store.UserCredentialSet(ctx, store.UserCredentialRow{TenantID: sess.TenantID, Subject: sess.Subject,
				Kind: store.CredentialKindPassword, PHC: phc, PepperKID: kid, UpdatedAt: time.Now().UTC()})
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "could not store the password")
			return
		}
		s.recordGateAudit(ctx, "auth_password_set", pw.g.Name, "", sess.TenantID, sess.Subject, floorTarget{})
		// At once, before any later step that can fail: the password has
		// changed, so nothing made under the old one may outlive an error.
		s.endOtherSignIns(ctx, sess)
	}
	if _, err := s.store.UserTOTPDelete(ctx, sess.TenantID, sess.Subject); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if !newPass {
		// A new password already ended every sign-in above.
		s.endFactorSignIns(ctx, sess)
	}
	s.recordGateAudit(ctx, "auth_totp_removed", pw.g.Name, "", sess.TenantID, sess.Subject, floorTarget{})
	if newPass && !s.startPasswordSession(w, r, pw.g.Name, sess.TenantID, sess.Subject, []string{amrPassword}) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAccountInfo serves GET /v1/_auth/account: the signed-in password
// user's login, whether it has an authenticator and how many recovery codes
// are left, and whether the gate requires one.
func (s *Server) handleAccountInfo(w http.ResponseWriter, r *http.Request) {
	pw, sess, login, ok := s.selfService(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	_, hasTOTP, err := s.confirmedTOTP(ctx, sess.TenantID, sess.Subject)
	var left int
	if err == nil {
		left, err = s.store.UserRecoveryCodesRemaining(ctx, sess.TenantID, sess.Subject)
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"gate": pw.g.Name, "login": login, "has_totp": hasTOTP,
		"recovery_codes_left": left, "require_mfa": pw.g.RequireMFA})
}
