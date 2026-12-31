package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

func TestOpenModeRefusal_OnlyOpenModeOnAPublicListenerWithoutOptIn(t *testing.T) {
	cases := []struct {
		name           string
		authConfigured bool
		env            config.Env
		wantRefused    bool
	}{
		{"open on loopback", false, config.Env{ListenAddr: "127.0.0.1:8787"}, false},
		{"open on all interfaces", false, config.Env{ListenAddr: "0.0.0.0:8787"}, true},
		{"open, gRPC on all interfaces", false, config.Env{ListenAddr: "127.0.0.1:8787", GrpcAddr: ":8788"}, true},
		{"open, opted in", false, config.Env{ListenAddr: "0.0.0.0:8787", AllowOpenMode: true}, false},
		{"auth configured on all interfaces", true, config.Env{ListenAddr: "0.0.0.0:8787", GrpcAddr: ":8788"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := openModeRefusal(tc.authConfigured, nil, &tc.env)
			if (err != nil) != tc.wantRefused {
				t.Fatalf("openModeRefusal = %v, want refused=%v", err, tc.wantRefused)
			}
			if err != nil && !strings.Contains(err.Error(), "LOOMCYCLE_ALLOW_OPEN_MODE=1") {
				t.Errorf("refusal should name the opt-in: %v", err)
			}
		})
	}
}

// A store that cannot be read at boot leaves the answer unknown; the boot is
// refused rather than guessed in either direction, on loopback too.
func TestOpenModeRefusal_StoreErrorRefuses(t *testing.T) {
	env := config.Env{ListenAddr: "127.0.0.1:8787"}
	err := openModeRefusal(false, errors.New("store unavailable"), &env)
	if err == nil || !strings.Contains(err.Error(), "cannot tell whether auth is configured") {
		t.Fatalf("openModeRefusal with a store error = %v, want a refusal saying why", err)
	}
}

// adminHistory answers OperatorTokenDefAdminEverStored and counts the asking.
type adminHistory struct {
	used  bool
	err   error
	asked int
}

func (h *adminHistory) OperatorTokenDefAdminEverStored(context.Context) (bool, error) {
	h.asked++
	return h.used, h.err
}

// Only a boot that would open a deployment that has had an admin token is
// refused, on loopback too; the opt-in lifts it and the caller is told, and a
// store that cannot say refuses even then.
func TestLostTokensRefusal_OnlyAnOpenBootOfADeploymentThatUsedTokens(t *testing.T) {
	storeErr := errors.New("store unavailable")
	for _, tc := range []struct {
		name        string
		openMode    bool
		history     adminHistory
		optIn       bool
		wantLost    bool
		wantRefused bool
	}{
		{"never used tokens", true, adminHistory{}, false, false, false},
		{"used tokens, none live", true, adminHistory{used: true}, false, true, true},
		{"used tokens, none live, opted in", true, adminHistory{used: true}, true, true, false},
		{"auth configured another way", false, adminHistory{used: true}, false, false, false},
		{"store cannot say", true, adminHistory{err: storeErr}, false, false, true},
		{"store cannot say, opted in", true, adminHistory{err: storeErr}, true, false, true},
		{"auth configured, store cannot say", false, adminHistory{err: storeErr}, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := config.Env{ListenAddr: "127.0.0.1:8787", AllowOpenMode: tc.optIn}
			lost, err := lostTokensRefusal(context.Background(), tc.openMode, &tc.history, &env)
			if lost != tc.wantLost || (err != nil) != tc.wantRefused {
				t.Fatalf("lost = %v, err = %v; want lost %v, refused %v", lost, err, tc.wantLost, tc.wantRefused)
			}
			if tc.history.err != nil && err != nil && !errors.Is(err, storeErr) {
				t.Errorf("refusal = %v, want it to carry the store's error", err)
			}
			if tc.history.used && err != nil {
				for _, way := range []string{"LOOMCYCLE_AUTH_TOKEN", "principal", "LOOMCYCLE_ALLOW_OPEN_MODE=1 (not with strict mode or a sign-in gate"} {
					if !strings.Contains(err.Error(), way) {
						t.Errorf("refusal should name %s: %v", way, err)
					}
				}
			}
			if !tc.openMode && tc.history.asked != 0 {
				t.Error("asked the store though the server is not in open mode")
			}
		})
	}
	if lost, err := lostTokensRefusal(context.Background(), true, nil, &config.Env{}); lost || err != nil {
		t.Errorf("no store: lost = %v, err = %v; want neither", lost, err)
	}
}

// logRecorder is a slog.Handler that records each line's level and message
// and signals each one.
type logRecorder struct {
	mu     sync.Mutex
	lines  []string
	levels []slog.Level
	ch     chan struct{}
}

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	r.lines = append(r.lines, rec.Message)
	r.levels = append(r.levels, rec.Level)
	r.mu.Unlock()
	// Never block the loop under test: a full channel only drops a wake-up.
	select {
	case r.ch <- struct{}{}:
	default:
	}
	return nil
}

func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *logRecorder) WithGroup(string) slog.Handler      { return r }

func (r *logRecorder) logger() *slog.Logger { return slog.New(r) }

func waitForLine(t *testing.T, r *logRecorder) {
	t.Helper()
	select {
	case <-r.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("no warning logged within 5s")
	}
}

// The first warning is logged before startOpenModeWarning returns: boot calls
// it before the listeners start, so the warning is in the log ahead of
// "listening on". A goroutine for it raced a quick shutdown (a flaky
// TestBoot_OpenModeOnLoopbackAllowed on CI's race job).
func TestStartOpenModeWarning_FirstWarningBeforeItReturns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := &logRecorder{ch: make(chan struct{}, 8)}
	startOpenModeWarning(ctx, time.Hour, func(context.Context) (bool, error) { return false, nil }, rec.logger())
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.lines) != 1 || !strings.Contains(rec.lines[0], "open mode") {
		t.Fatalf("lines when startOpenModeWarning returned = %q, want the open-mode warning", rec.lines)
	}
}

func TestRepeatOpenModeWarning_RepeatsUntilAuthConfigured(t *testing.T) {
	var configured atomic.Bool
	rec := &logRecorder{ch: make(chan struct{}, 8)}
	done := make(chan struct{})
	go func() {
		repeatOpenModeWarning(context.Background(), 5*time.Millisecond,
			func(context.Context) (bool, error) { return configured.Load(), nil }, rec.logger())
		close(done)
	}()
	waitForLine(t, rec) // on a tick
	waitForLine(t, rec) // and again
	configured.Store(true)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("repeatOpenModeWarning kept running after auth was configured")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if !strings.Contains(rec.lines[0], "open mode") {
		t.Errorf("warning = %q, want it to say open mode", rec.lines[0])
	}
	if rec.levels[0] != slog.LevelWarn {
		t.Errorf("warning level = %v, want WARN", rec.levels[0])
	}
}

func TestRepeatOpenModeWarning_ReturnsOnContextDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rec := &logRecorder{ch: make(chan struct{}, 8)}
	done := make(chan struct{})
	go func() {
		repeatOpenModeWarning(ctx, time.Hour, func(context.Context) (bool, error) { return false, nil }, rec.logger())
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("repeatOpenModeWarning did not return when its context ended")
	}
}

func TestStartOpenModeWarning_SilentWhenAuthConfigured(t *testing.T) {
	rec := &logRecorder{ch: make(chan struct{}, 8)}
	startOpenModeWarning(context.Background(), time.Millisecond, func(context.Context) (bool, error) { return true, nil }, rec.logger())
	time.Sleep(20 * time.Millisecond)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.lines) != 0 {
		t.Errorf("logged %v with auth configured", rec.lines)
	}
}

// A tick whose store read fails says nothing — it does not know the server is
// open — and does not stop the loop, which warns again once the read works.
func TestRepeatOpenModeWarning_StoreErrorTickNeitherWarnsNorStops(t *testing.T) {
	var calls atomic.Int64
	rec := &logRecorder{ch: make(chan struct{}, 8)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		repeatOpenModeWarning(ctx, 5*time.Millisecond, func(context.Context) (bool, error) {
			if calls.Add(1) <= 3 {
				return false, errors.New("store unavailable")
			}
			return false, nil
		}, rec.logger())
		close(done)
	}()
	waitForLine(t, rec)
	cancel()
	<-done
	if n := calls.Load(); n < 4 {
		t.Errorf("warned after %d reads, want the first warning only after the 3 failed reads", n)
	}
}

// Strict mode with no credential would be open mode under a strict label.
func TestStrictModeRefusal_OnlyStrictWithoutCredential(t *testing.T) {
	strict := &config.Config{ResolvedAuth: config.AuthPolicy{Mode: config.AuthModeStrict}}
	if err := strictModeRefusal(false, strict); err == nil || !strings.Contains(err.Error(), "open mode") {
		t.Errorf("strict without credential: err = %v, want a refusal naming open mode", err)
	}
	if err := strictModeRefusal(true, strict); err != nil {
		t.Errorf("strict with a credential: %v", err)
	}
	if err := strictModeRefusal(false, &config.Config{}); err != nil {
		t.Errorf("token-mode open server: %v (open mode has its own check)", err)
	}
}

func TestInsecureCookiesWarning_OnlyWhenSet(t *testing.T) {
	if w := insecureCookiesWarning(&config.Env{}); w != "" {
		t.Errorf("unset: %q", w)
	}
	if w := insecureCookiesWarning(&config.Env{UIInsecureCookies: true}); !strings.Contains(w, "LOOMCYCLE_UI_INSECURE_COOKIES") {
		t.Errorf("set: %q", w)
	}
}

// The refusal names the plane that made the mode strict, and the way out
// that plane offers.
func TestStrictModeRefusal_NamesThePlaneThatAskedForStrict(t *testing.T) {
	fromYAML := &config.Config{ResolvedAuth: config.AuthPolicy{Mode: config.AuthModeStrict, ModeSource: "auth.mode"}}
	if err := strictModeRefusal(false, fromYAML); err == nil || !strings.Contains(err.Error(), "auth.mode is strict") || strings.Contains(err.Error(), "LOOMCYCLE_AUTH_MODE") {
		t.Errorf("strict from the yaml: err = %v, want it to blame auth.mode only", err)
	}
	fromEnv := &config.Config{ResolvedAuth: config.AuthPolicy{Mode: config.AuthModeStrict, ModeSource: "LOOMCYCLE_AUTH_MODE"}}
	err := strictModeRefusal(false, fromEnv)
	if err == nil || !strings.Contains(err.Error(), "LOOMCYCLE_AUTH_MODE is strict") || strings.Contains(err.Error(), "auth.mode is strict") {
		t.Errorf("strict from the environment: err = %v, want it to blame LOOMCYCLE_AUTH_MODE", err)
	}
}

// A sign-in gate needs a credential: without one the server would serve
// every route in open mode behind a login page offering the gate. A listed
// token gate alone is no sign-in gate (it pastes a credential), and a
// configured credential lifts the refusal.
func TestGatesWithoutAuthRefusal_ASignInGateNeedsACredential(t *testing.T) {
	gated := &config.Config{ResolvedAuth: config.AuthPolicy{Gates: []config.AuthGate{
		{Name: "paste", Kind: config.AuthGateKindToken}, {Name: "people", Kind: config.AuthGateKindPassword}}}}
	err := gatesWithoutAuthRefusal(false, gated)
	if err == nil || !strings.Contains(err.Error(), "people") || !strings.Contains(err.Error(), "open mode") {
		t.Errorf("a gate with no credential: err = %v, want a refusal naming the gate and open mode", err)
	}
	if err := gatesWithoutAuthRefusal(true, gated); err != nil {
		t.Errorf("a gate with a credential: %v", err)
	}
	tokenOnly := &config.Config{ResolvedAuth: config.AuthPolicy{Gates: []config.AuthGate{{Name: "paste", Kind: config.AuthGateKindToken}}}}
	if err := gatesWithoutAuthRefusal(false, tokenOnly); err != nil {
		t.Errorf("a token gate only: %v", err)
	}
	if err := gatesWithoutAuthRefusal(false, &config.Config{}); err != nil {
		t.Errorf("no gates: %v (open mode has its own check)", err)
	}
}
