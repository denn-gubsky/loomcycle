package authwatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// fixture is a Detector over a real store with a clock the test moves.
type fixture struct {
	*Detector
	st     store.Store
	now    time.Time
	on     bool
	events []audit.Event
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := teststore.Open(t, t.TempDir()+"/watch.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &fixture{st: st, now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC), on: true}
	f.Detector = f.replica()
	return f
}

// replica is another process over the same store.
func (f *fixture) replica() *Detector {
	return New(Options{
		Store:     func() store.AuthGuardStore { return f.st },
		Enabled:   func() bool { return f.on },
		SourceKey: func(a string) string { return "k:" + a },
		// Hex, as the server's hash is: a store takes no zero byte in text.
		Fingerprint: func(target, c string) string { return fmt.Sprintf("f:%x", target+c) },
		Audit:       func(ev audit.Event) { f.events = append(f.events, ev) },
		Now:         func() time.Time { f.now = f.now.Add(time.Microsecond); return f.now },
	})
}

func addr(i int) string { return fmt.Sprintf("203.0.%d.%d", i/250, i%250+1) }

func bearer(source, cred string, r authguard.Result) authguard.Sighting {
	return authguard.Sighting{Surface: authguard.SurfaceHTTP, Target: authguard.TargetBearer, Source: source, Credential: cred, Result: r}
}

func (f *fixture) guess(source, cred string) { f.Saw(bearer(source, cred, authguard.Wrong)) }

func (f *fixture) count(action string) int {
	n := 0
	for _, ev := range f.events {
		if ev.Action == action {
			n++
		}
	}
	return n
}

// attack sends each different wrong credentials from each of sources addresses.
func (f *fixture) attack(sources, each int) {
	for s := range sources {
		for c := range each {
			f.guess(addr(s), fmt.Sprint("wrong-", s, "-", c))
		}
	}
	f.Flush(context.Background())
}

func (f *fixture) alarms(t *testing.T) []store.AuthAlarmRow {
	t.Helper()
	out, err := f.st.AuthAlarmList(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDetector_AttackFromManyAddressesRaisesOneAlarm(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	other := f.replica()
	f.attack(200, 2) // no address comes near the limit on one address
	for i := range 50 {
		other.Saw(bearer(addr(i), fmt.Sprint("more-", i), authguard.Wrong))
	}
	other.Flush(ctx)
	f.attack(200, 3)
	if n := f.count("auth_attack_started"); n != 1 {
		t.Fatalf("%d attacks announced, want 1", n)
	}
	if got := f.alarms(t); len(got) != 1 || got[0].Kind != store.AuthAlarmAttackStarted {
		t.Fatalf("alarms = %+v", got)
	}
	a, running, err := f.st.AuthAttackRunning(ctx, authguard.TargetBearer)
	if !running || err != nil || a.Sources != 200 || a.Guesses < 1000 || !slices.Equal(a.Surfaces, []string{"http"}) {
		t.Fatalf("attack = %+v, %v", a, err)
	}
	// 300 of the unknown addresses' guesses would have been checked.
	if a.WouldRefuse == 0 || a.WouldRefuse > a.Guesses {
		t.Fatalf("would refuse %d of %d", a.WouldRefuse, a.Guesses)
	}
}

func TestDetector_FewAddressesOrFewCredentialsAreNoAttack(t *testing.T) {
	f := newFixture(t)
	f.attack(9, 19) // 171 credentials, 9 addresses
	for s := range 60 {
		for c := range 9 {
			f.guess(addr(100+s), fmt.Sprint("shared-", c)) // 60 addresses, 9 credentials
		}
	}
	f.Flush(context.Background())
	// Together they are over both counts.
	if n := f.count("auth_attack_started"); n != 1 {
		t.Fatalf("the two together: %d attacks, want 1", n)
	}
	for _, only := range []func(*fixture){
		func(f *fixture) { f.attack(9, 19) },
		func(f *fixture) {
			for s := range 60 {
				f.guess(addr(s), "shared")
			}
			f.Flush(context.Background())
		},
	} {
		g := newFixture(t)
		only(g)
		if n := g.count("auth_attack_started"); n != 0 {
			t.Fatal("one of them alone was called an attack")
		}
	}
}

func TestDetector_RepeatedStaleCredentialIsNeverCaught(t *testing.T) {
	f := newFixture(t)
	for range 1000 {
		f.guess("198.51.100.7", "expired")
	}
	for i := range 1000 { // retired minted tokens, all different
		s := bearer("198.51.100.8", fmt.Sprint("lct_", i), authguard.Wrong)
		s.Unguessable = true
		f.Saw(s)
	}
	f.Flush(context.Background())
	if len(f.events) != 0 {
		t.Fatalf("events = %+v", f.events)
	}
}

func TestDetector_AddressIsCaughtAtTenAndAtThreeInAnAttack(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	tries := func(src string, n int) bool {
		for i := range n {
			f.guess(src, fmt.Sprint(src, i))
		}
		f.Flush(ctx)
		row, err := f.st.AuthSourceGet(ctx, "k:"+src)
		if err != nil {
			t.Fatal(err)
		}
		return row.CaughtUntil.After(f.now)
	}
	if tries("198.51.100.1", 9) || !tries("198.51.100.2", 10) {
		t.Fatal("want a catch at 10 different credentials")
	}
	f.attack(50, 2)
	if tries("198.51.100.3", 2) || !tries("198.51.100.4", 3) {
		t.Fatal("want a catch at 3 during an attack")
	}
	// An address somebody signed in from.
	f.Saw(bearer("198.51.100.5", "right", authguard.Accepted))
	if tries("198.51.100.5", 15) {
		t.Fatal("a known address was caught")
	}
	if got := f.Address("k:198.51.100.2"); got != "198.51.100.2" {
		t.Fatalf("address = %q", got)
	}
}

func TestDetector_RightSecretFromACaughtAddress(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	const src = "198.51.100.9"
	f.Saw(bearer(src, "right", authguard.RightSecret)) // before it is caught
	f.Flush(ctx)
	for i := range 10 {
		f.guess(src, fmt.Sprint("w", i))
	}
	// A minted token cannot have been found by guessing.
	minted := bearer(src, "lct_x", authguard.Accepted)
	minted.Unguessable = true
	f.Saw(minted)
	f.Flush(ctx)
	if n := f.count("auth_caught_source_real_credential"); n != 0 {
		t.Fatal("a minted token raised the alarm")
	}
	f.Saw(bearer(src, "right", authguard.RightSecret)) // its second factor is still owed
	f.Flush(ctx)
	if n := f.count("auth_caught_source_real_credential"); n != 1 {
		t.Fatalf("a right password from a caught address: %d alarms, want 1", n)
	}
	f.now = f.now.Add(2 * acceptedEvery)
	f.Saw(bearer(src, "right", authguard.Accepted))
	f.Flush(ctx)
	if n := f.count("auth_caught_source_real_credential"); n != 1 {
		t.Fatalf("%d alarms, want 1", n)
	}
	// Finding the secret does not make the address a known one.
	if row, _ := f.st.AuthSourceGet(ctx, "k:"+src); !row.KnownUntil.IsZero() || row.RealAt.IsZero() {
		t.Fatalf("source = %+v", row)
	}
}

func TestDetector_AttackEndsAndItsGuessesDoNotStartAnother(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	f.attack(100, 15) // enough for the slow rule as well
	f.now = f.now.Add(quiet - time.Minute)
	f.EndQuiet(ctx)
	if f.count("auth_attack_ended") != 0 {
		t.Fatal("ended early")
	}
	// A person's typo does not keep it going.
	f.guess("198.51.100.20", "typo")
	f.Flush(ctx)
	f.now = f.now.Add(quiet)
	f.EndQuiet(ctx)
	f.EndQuiet(ctx)
	if n := f.count("auth_attack_ended"); n != 1 {
		t.Fatalf("%d ends, want 1", n)
	}
	f.guess("198.51.100.20", "typo again")
	f.Flush(ctx)
	if n := f.count("auth_attack_started"); n != 1 {
		t.Fatalf("%d attacks: the ended one's guesses started another", n)
	}
	f.attack(50, 4)
	if n := f.count("auth_attack_started"); n != 2 {
		t.Fatalf("%d attacks: a new one was not seen", n)
	}
}

func TestDetector_PatientAttackIsSeen(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	for hour := range 20 { // 60 credentials an hour from 60 addresses
		for s := range 60 {
			f.guess(addr(s), fmt.Sprint("h", hour, "-", s))
		}
		f.Flush(ctx)
		f.now = f.now.Add(time.Hour)
	}
	if n := f.count("auth_attack_started"); n != 1 {
		t.Fatalf("%d attacks, want 1", n)
	}
}

func TestDetector_OffWhenNotEnabled(t *testing.T) {
	f := newFixture(t)
	f.on = false
	f.attack(200, 3)
	if len(f.events) != 0 || len(f.queue) != 0 {
		t.Fatal("limits mode looked for attacks")
	}
}

type brokenStore struct{ store.AuthGuardStore }

func (brokenStore) AuthGuessRecord(context.Context, []store.AuthGuess, store.AuthGuessLimits) error {
	return errors.New("down")
}

func TestDetector_FullQueueAndBrokenStoreNeverBlockASignIn(t *testing.T) {
	f := newFixture(t)
	f.opt.Store = func() store.AuthGuardStore { return brokenStore{} }
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range queueMax + 500 { // nothing empties the queue
			f.guess(addr(i), "x")
		}
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Saw waited")
	}
	if n := f.Counts().Dropped; n != 500 {
		t.Fatalf("dropped %d, want 500", n)
	}
	f.Flush(context.Background())
	if len(f.queue) != 0 {
		t.Fatal("a failing store left the queue full")
	}
}

func TestDetector_CountsTheRightSignInsBlockWouldRefuse(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	f.Saw(bearer("192.0.2.1", "right", authguard.Accepted)) // known before the attack
	f.attack(200, 3)                                        // starts it
	f.attack(200, 3)                                        // uses the budget up
	f.now = f.now.Add(2 * time.Minute)
	for i := range 50 {
		f.Saw(bearer(addr(1000+i), "right", authguard.Accepted))
	}
	f.Flush(ctx) // no wrong credential in this batch
	a, _, err := f.st.AuthAttackRunning(ctx, authguard.TargetBearer)
	if err != nil || a.WouldRefuseRight != 50 {
		t.Fatalf("would refuse %d right sign-ins, %v; want 50", a.WouldRefuseRight, err)
	}
	f.now = f.now.Add(2 * acceptedEvery)
	f.Saw(bearer("192.0.2.1", "right", authguard.Accepted))
	f.Flush(ctx)
	if a, _, _ = f.st.AuthAttackRunning(ctx, authguard.TargetBearer); a.WouldRefuseRight != 50 {
		t.Fatal("a known address was counted")
	}
}

func TestDetector_OneAddressDoesNotKeepAnAttackGoing(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	f.attack(50, 4)
	for i := range 120 { // two hours, one guess a minute
		f.now = f.now.Add(time.Minute)
		f.guess("198.51.100.30", fmt.Sprint("slow", i))
		f.Flush(ctx)
		f.EndQuiet(ctx)
	}
	if n := f.count("auth_attack_ended"); n != 1 {
		t.Fatalf("%d ends, want 1", n)
	}
}

func TestDetector_AnotherAccountsPasswordRaisesItsOwnAlarm(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	const src = "198.51.100.31"
	for i := range 10 {
		f.guess(src, fmt.Sprint("w", i))
	}
	f.Flush(ctx)
	for _, account := range []string{"own", "own", "victim"} {
		s := bearer(src, "pass-of-"+account, authguard.Accepted)
		s.Target, s.Account = authguard.PasswordTarget("web"), account
		f.Saw(s)
		f.Flush(ctx)
	}
	if n := f.count("auth_caught_source_real_credential"); n != 2 {
		t.Fatalf("%d alarms, want one for each account", n)
	}
}

func TestDetector_ASignInLostToAFailingStoreIsLookedAtAgain(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	f.opt.Store = func() store.AuthGuardStore { return brokenStore{} }
	f.Saw(bearer("198.51.100.32", "right", authguard.Accepted))
	f.Flush(ctx)
	f.opt.Store = func() store.AuthGuardStore { return f.st }
	f.Saw(bearer("198.51.100.32", "right", authguard.Accepted))
	f.Flush(ctx)
	if row, err := f.st.AuthSourceGet(ctx, "k:198.51.100.32"); err != nil || row.KnownUntil.IsZero() {
		t.Fatalf("source = %+v, %v", row, err)
	}
}

func TestDetector_CatchesAreLoggedUpToABound(t *testing.T) {
	f := newFixture(t)
	f.attack(200, 10)
	if logged, all := f.count("auth_source_caught"), f.Counts().Caught; logged != catchLogsPerMinute || all != 200 {
		t.Fatalf("logged %d of %d catches, want %d of 200", logged, all, catchLogsPerMinute)
	}
}
