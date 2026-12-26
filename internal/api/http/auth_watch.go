package http

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/alertmail"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/authgate/password"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authwatch"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The search for guessing spread over many addresses (internal/authwatch) and
// what an admin sees of it at /v1/_authguard (RFC JB §8). An attack crosses
// tenants, so a tenant operator has no view of it.

// authGuardListMax caps each list of GET /v1/_authguard.
const authGuardListMax = 200

func (s *Server) authWatch() *authwatch.Detector {
	s.authWatchOnce.Do(func() {
		s.authWatchMailer = authwatch.NewMailer(authwatch.MailOptions{
			Store: func() store.AuthGuardStore { return s.store },
			Server: func() (alertmail.Server, bool) {
				e := s.cfg().ResolvedAuth.GuardEmail
				if e == nil {
					return alertmail.Server{}, false
				}
				return e.Server, true
			},
			Address: func(source string) string { return s.authWatchDetector.Address(source) },
		})
		s.authWatchDetector = authwatch.New(authwatch.Options{
			Store:       func() store.AuthGuardStore { return s.store },
			Enabled:     func() bool { return s.cfg().ResolvedAuth.AuthGuardMode() != config.AuthGuardLimits },
			SourceKey:   s.watchedSourceKey,
			Fingerprint: s.guessFingerprint(),
			Audit:       s.recordAuthAudit,
			Mailer:      s.authWatchMailer,
		})
	})
	return s.authWatchDetector
}

// StartAuthWatch begins looking for attacks, until ctx ends. Without a store
// there is nothing to compare addresses in.
func (s *Server) StartAuthWatch(ctx context.Context) {
	if s.store == nil {
		return
	}
	d := s.authWatch()
	s.AuthGuard().SetWatcher(d)
	safego.Go(ctx, "auth.watch", func() { d.Run(ctx) })
	// On its own: a mail server that does not answer must not hold up the
	// search.
	safego.Go(ctx, "auth.watch.mail", func() { s.authWatchMailer.Run(ctx) })
}

// authGuardRoutes registers the guard's admin routes.
func (s *Server) authGuardRoutes(mux *http.ServeMux) {
	mux.Handle("GET /v1/_authguard", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthGuardGet))))
	mux.Handle("POST /v1/_authguard/release", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthGuardRelease))))
	mux.Handle("POST /v1/_authguard/email/test", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthGuardEmailTest))))
	mux.Handle("POST /v1/_authguard/alarms/{id}/seen", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthGuardAlarmSeen))))
}

// watchedSourceKey names a client address in the guard's records: keyed as the
// limits' own keys are, for a purpose of its own.
func (s *Server) watchedSourceKey(addr string) string {
	addr = throttleSourceKey(addr)
	h, err := s.hasher()
	if err != nil {
		h = auth.TokenHasher{}
	}
	sum := sha256.Sum256([]byte(h.Hash("auth-watch-source\x00" + addr)))
	return hex.EncodeToString(sum[:16])
}

// guessFingerprint returns the keyed hash of a wrong credential. It is often
// somebody's right password for something else, so where the server has no
// pepper the key is made at random for this process: two replicas then count
// the same guess twice, and nobody can look one up.
func (s *Server) guessFingerprint() func(target, credential string) string {
	var random [32]byte
	_, _ = rand.Read(random[:])
	return func(target, credential string) string {
		key := random[:]
		if h, err := s.hasher(); err == nil && h.Source() != auth.PepperNone {
			key = []byte(h.Hash("auth-watch-credential-key"))
		}
		m := hmac.New(sha256.New, key)
		_, _ = io.WriteString(m, target+"\x00"+credential)
		return hex.EncodeToString(m.Sum(nil)[:16])
	}
}

// writeAuthGuardMetrics writes the guard's counters. No label is ever an
// address, a login or a tenant.
func (s *Server) writeAuthGuardMetrics(w io.Writer, replicaLabels string) {
	fmt.Fprintln(w, "# HELP loomcycle_auth_attempts_total Sign-in attempts on this replica, by interface and outcome (refused: the address was paused and nothing was checked).")
	fmt.Fprintln(w, "# TYPE loomcycle_auth_attempts_total counter")
	var lines []string
	s.AuthGuard().Outcomes(func(surface, outcome string, n uint64) {
		lines = append(lines, fmt.Sprintf("loomcycle_auth_attempts_total%s %d",
			mergeLabels(replicaLabels, map[string]string{"surface": surface, "outcome": outcome}), n))
	})
	slices.Sort(lines)
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
	c := s.authWatch().Counts()
	fmt.Fprintln(w, "# HELP loomcycle_auth_guard_events_total What the auth guard found on this replica: attacks started and ended, addresses caught, right secrets from a caught address.")
	fmt.Fprintln(w, "# TYPE loomcycle_auth_guard_events_total counter")
	for _, e := range []struct {
		name string
		n    uint64
	}{{"attack_started", c.Started}, {"attack_ended", c.Ended}, {"source_caught", c.Caught}, {"caught_source_real_credential", c.RealCredential}} {
		fmt.Fprintf(w, "loomcycle_auth_guard_events_total%s %d\n", mergeLabels(replicaLabels, map[string]string{"event": e.name}), e.n)
	}
	fmt.Fprintln(w, "# HELP loomcycle_auth_guard_dropped_total Sign-in attempts the search for attacks did not look at because its queue was full; the limit on one address still counted them.")
	fmt.Fprintln(w, "# TYPE loomcycle_auth_guard_dropped_total counter")
	fmt.Fprintf(w, "loomcycle_auth_guard_dropped_total%s %d\n", replicaLabels, c.Dropped)
	sent, failed := s.authWatchMailer.Counts()
	fmt.Fprintln(w, "# HELP loomcycle_auth_guard_emails_total Alarm emails this replica sent, and those it gave up on after three tries.")
	fmt.Fprintln(w, "# TYPE loomcycle_auth_guard_emails_total counter")
	fmt.Fprintf(w, "loomcycle_auth_guard_emails_total%s %d\n", mergeLabels(replicaLabels, map[string]string{"result": "sent"}), sent)
	fmt.Fprintf(w, "loomcycle_auth_guard_emails_total%s %d\n", mergeLabels(replicaLabels, map[string]string{"result": "failed"}), failed)
}

type authGuardAttack struct {
	ID               string     `json:"id"`
	Target           string     `json:"target"`
	Running          bool       `json:"running"`
	StartedAt        time.Time  `json:"started_at"`
	ActiveAt         time.Time  `json:"active_at"`
	EndedAt          *time.Time `json:"ended_at,omitempty"`
	Surfaces         []string   `json:"surfaces"`
	Credentials      int        `json:"credentials"`
	Sources          int        `json:"sources"`
	Guesses          int64      `json:"guesses"`
	WouldRefuse      int64      `json:"would_refuse"`
	WouldRefuseRight int64      `json:"would_refuse_right"`
}

type authGuardSource struct {
	ID string `json:"id"`
	// Address is given while the answering replica remembers it; the store
	// holds only a keyed hash. The audit record of the catch always has it.
	Address     string     `json:"address,omitempty"`
	CaughtAt    time.Time  `json:"caught_at"`
	CaughtUntil time.Time  `json:"caught_until"`
	Target      string     `json:"target"`
	Credentials int        `json:"credentials"`
	RealAt      *time.Time `json:"real_credential_at,omitempty"`
}

type authGuardAlarm struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`
	AttackID  string     `json:"attack_id,omitempty"`
	SourceID  string     `json:"source_id,omitempty"`
	Address   string     `json:"address,omitempty"`
	Target    string     `json:"target"`
	CreatedAt time.Time  `json:"created_at"`
	SeenAt    *time.Time `json:"seen_at,omitempty"`
	SeenBy    string     `json:"seen_by,omitempty"`
	// Email is what became of its email, absent when none was wanted.
	Email *authGuardEmailState `json:"email,omitempty"`
}

type authGuardEmailState struct {
	// State is pending, sending, sent or failed.
	State string     `json:"state"`
	At    *time.Time `json:"at,omitempty"`
	Error string     `json:"error,omitempty"`
}

// authGuardEmailView is auth.guard.alarm.email as an admin sees it. The
// password is never in it.
type authGuardEmailView struct {
	Host        string   `json:"host"`
	Port        int      `json:"port"`
	TLS         string   `json:"tls"`
	Username    string   `json:"username,omitempty"`
	PasswordEnv string   `json:"password_env,omitempty"`
	PasswordSet bool     `json:"password_set"`
	From        string   `json:"from"`
	To          []string `json:"to"`
	// Last is how the latest email went, on any replica.
	Last *authGuardEmailState `json:"last,omitempty"`
}

func (s *Server) authGuardEmail(alarms []store.AuthAlarmRow) *authGuardEmailView {
	e := s.cfg().ResolvedAuth.GuardEmail
	if e == nil {
		return nil
	}
	out := &authGuardEmailView{Host: e.Host, Port: e.Port, TLS: e.TLS, Username: e.Username, PasswordEnv: e.PasswordEnv,
		PasswordSet: e.Password != "", From: e.From, To: e.To}
	var last store.AuthAlarmRow
	for _, a := range alarms {
		if (a.MailState == store.AuthAlarmMailSent || a.MailState == store.AuthAlarmMailFailed) && a.MailAt.After(last.MailAt) {
			last = a
		}
	}
	out.Last = emailState(last)
	return out
}

func emailState(a store.AuthAlarmRow) *authGuardEmailState {
	if a.MailState == "" {
		return nil
	}
	return &authGuardEmailState{State: a.MailState, At: timeOrNil(a.MailAt), Error: a.MailError}
}

// handleAuthGuardEmailTest serves POST /v1/_authguard/email/test: it sends a
// test email to the configured recipients and says how it went.
func (s *Server) handleAuthGuardEmailTest(w http.ResponseWriter, r *http.Request) {
	e := s.cfg().ResolvedAuth.GuardEmail
	if e == nil {
		writeJSONError(w, http.StatusConflict, "email_not_configured", "set auth.guard.alarm.email first")
		return
	}
	s.authWatch()
	refused, err := s.authWatchMailer.Test(r.Context(), e.Server)
	if errors.Is(err, authwatch.ErrTestRunning) {
		writeJSONError(w, http.StatusTooManyRequests, "test_running", err.Error())
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "email_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"sent_to": len(e.To) - refused, "refused": refused})
}

// passwordResult is how a password check that ended in err went; false when
// the password was not judged.
func passwordResult(err error) (authguard.Result, bool) {
	var challenge *secondFactorChallenge
	switch {
	case err == nil:
		return authguard.Accepted, true
	case errors.Is(err, authgate.ErrInvalidCredential), errors.Is(err, errOTPInvalid):
		return authguard.Wrong, true
	case errors.As(err, &challenge), errors.Is(err, errOTPRequired), errors.Is(err, errMFAEnrolment), errors.Is(err, errSecondFactorUnavailable):
		return authguard.RightSecret, true
	}
	return 0, false
}

func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// handleAuthGuardGet serves GET /v1/_authguard: the mode, the attacks, the
// caught addresses and the alarms, each list newest first and capped.
func (s *Server) handleAuthGuardGet(w http.ResponseWriter, r *http.Request) {
	if !s.authGuardStoreReady(w) {
		return
	}
	ctx, d := r.Context(), s.authWatch()
	attacks, err := s.store.AuthAttackList(ctx, authGuardListMax)
	if err != nil {
		writeAuthGuardFailed(w, r, err)
		return
	}
	caught, err := s.store.AuthSourceListCaught(ctx, time.Now(), authGuardListMax)
	if err != nil {
		writeAuthGuardFailed(w, r, err)
		return
	}
	alarms, err := s.store.AuthAlarmList(ctx, authGuardListMax)
	if err != nil {
		writeAuthGuardFailed(w, r, err)
		return
	}
	out := struct {
		Mode string `json:"mode"`
		// Blocking is whether a detected attack is refused, not only shown.
		Blocking bool              `json:"blocking"`
		Attacks  []authGuardAttack `json:"attacks"`
		Caught   []authGuardSource `json:"caught"`
		Alarms   []authGuardAlarm  `json:"alarms"`
		// Email is absent when alarms are not emailed.
		Email *authGuardEmailView `json:"email,omitempty"`
	}{Mode: s.cfg().ResolvedAuth.AuthGuardMode(), Email: s.authGuardEmail(alarms), Attacks: []authGuardAttack{}, Caught: []authGuardSource{}, Alarms: []authGuardAlarm{}}
	for _, a := range attacks {
		out.Attacks = append(out.Attacks, authGuardAttack{ID: a.ID, Target: a.Target, Running: a.Running, StartedAt: a.StartedAt,
			ActiveAt: a.ActiveAt, EndedAt: timeOrNil(a.EndedAt), Surfaces: append([]string{}, a.Surfaces...), Credentials: a.Credentials,
			Sources: a.Sources, Guesses: a.Guesses, WouldRefuse: a.WouldRefuse, WouldRefuseRight: a.WouldRefuseRight})
	}
	for _, c := range caught {
		out.Caught = append(out.Caught, authGuardSource{ID: c.Source, Address: d.Address(c.Source), CaughtAt: c.CaughtAt,
			CaughtUntil: c.CaughtUntil, Target: c.Target, Credentials: c.Credentials, RealAt: timeOrNil(c.RealAt)})
	}
	for _, a := range alarms {
		out.Alarms = append(out.Alarms, authGuardAlarm{ID: a.ID, Kind: a.Kind, AttackID: a.AttackID, SourceID: a.Source,
			Address: d.Address(a.Source), Target: a.Target, CreatedAt: a.CreatedAt, SeenAt: timeOrNil(a.SeenAt), SeenBy: a.SeenBy, Email: emailState(a)})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAuthGuardRelease serves POST /v1/_authguard/release: it ends the catch
// of one address, named by its id or by the address, and keeps it from being
// caught for a week.
func (s *Server) handleAuthGuardRelease(w http.ResponseWriter, r *http.Request) {
	if !s.authGuardStoreReady(w) {
		return
	}
	var req struct {
		ID      string `json:"id"`
		Address string `json:"address"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || (req.ID == "") == (req.Address == "") {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", `give either "id" or "address"`)
		return
	}
	source, addr := req.ID, s.authWatch().Address(req.ID)
	if req.Address != "" {
		a, err := netip.ParseAddr(strings.TrimSpace(req.Address))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", `"address" is not an IP address`)
			return
		}
		addr = a.String()
		source = s.watchedSourceKey(addr)
	}
	now := time.Now()
	released, err := s.store.AuthSourceRelease(r.Context(), source, now, now.Add(authwatch.KnownFor))
	if err != nil {
		writeAuthGuardFailed(w, r, err)
		return
	}
	if !released {
		writeJSONError(w, http.StatusNotFound, "not_caught", "that address is not caught")
		return
	}
	p, _ := auth.PrincipalFromContext(r.Context())
	// No actor tenant: the record belongs to the operator's chain, not to that
	// of the tenant the admin's token happens to be in, whose operator may not
	// see these addresses.
	s.recordAuthAudit(audit.Event{Action: "auth_source_released", ActorSubject: p.Subject,
		ActorTokenSuffix: p.TokenSuffix, AuthRecordID: source, SourceAddr: addr})
	w.WriteHeader(http.StatusNoContent)
}

// handleAuthGuardAlarmSeen serves POST /v1/_authguard/alarms/{id}/seen. The
// first admin to say so is recorded; saying it again changes nothing.
func (s *Server) handleAuthGuardAlarmSeen(w http.ResponseWriter, r *http.Request) {
	if !s.authGuardStoreReady(w) {
		return
	}
	p, _ := auth.PrincipalFromContext(r.Context())
	by := cmp.Or(p.Subject, "admin") // the legacy token may name nobody
	if _, err := s.store.AuthAlarmSeen(r.Context(), r.PathValue("id"), by, time.Now()); err != nil {
		writeAuthGuardFailed(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) authGuardStoreReady(w http.ResponseWriter) bool {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable", "store not configured")
		return false
	}
	return true
}

func writeAuthGuardFailed(w http.ResponseWriter, r *http.Request, err error) {
	slog.ErrorContext(r.Context(), "auth guard: the store failed", "err", err)
	writeJSONError(w, http.StatusInternalServerError, "store_error", "the auth guard's records could not be read or written")
}

// sawPassword reports a password check to the guard. A request held back
// before its password was looked at says nothing about the password.
func (s *Server) sawPassword(gate, login, pass string, f secondFactor, ip string, err error) {
	if norm, nerr := password.NormalizeLogin(login); nerr == nil {
		login = norm
	}
	sight := authguard.Sighting{Surface: authguard.SurfacePassword, Target: authguard.PasswordTarget(gate), Source: ip,
		Credential: login + "\x00" + pass, Account: login}
	result, ok := passwordResult(err)
	if !ok {
		return
	}
	// The password was right: what was guessed at is the code.
	if errors.Is(err, errOTPInvalid) {
		sight.Credential += "\x00" + f.otp
	}
	sight.Result = result
	s.AuthGuard().Saw(sight)
}
