package storetest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC JB P3 contract: the auth guard's detection records.

func authGuardTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"AuthGuessCountsDifferentCredentialsWithinItsCaps", testAuthGuessCountsDifferentCredentialsWithinItsCaps},
		{"AuthSourceKnownIsNeverCaught", testAuthSourceKnownIsNeverCaught},
		{"AuthSourceRealCredentialRaisesOneAlarm", testAuthSourceRealCredentialRaisesOneAlarm},
		{"AuthAttackOneRunsPerTarget", testAuthAttackOneRunsPerTarget},
		{"AuthAttackEndsWhenIdleOnce", testAuthAttackEndsWhenIdleOnce},
		{"AuthAlarmMailGoesToOneEmail", testAuthAlarmMail},
		{"AuthAlarmRaisedAloneLeavesRoomForAttacks", testAuthAlarmRaise},
		{"AuthGuardDeleteExpiredKeepsWhatIsLive", testAuthGuardDeleteExpiredKeepsWhatIsLive},
	}
}

func guessAt(target, source, cred string, at time.Time) store.AuthGuess {
	return store.AuthGuess{Target: target, Source: source, Fingerprint: cred, At: at}
}

func must0(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testAuthGuessCountsDifferentCredentialsWithinItsCaps(t *testing.T, s store.Store) {
	ctx := context.Background()
	lim := store.AuthGuessLimits{PerSource: 3, SourceSince: pwgT0.Add(-time.Hour), PerTarget: 5}
	at := func(i int) time.Time { return pwgT0.Add(time.Duration(i) * time.Second) }
	// One credential from two sources and a repeat of it: one credential.
	must0(t, s.AuthGuessRecord(ctx, []store.AuthGuess{guessAt("t1", "a", "x", at(1)), guessAt("t1", "b", "x", at(2)), guessAt("t1", "a", "x", at(9)),
		guessAt("t1", "a", "y", at(3)), guessAt("t2", "a", "z", at(4))}, lim))
	if c, n, err := s.AuthGuessTally(ctx, "t1", pwgT0); c != 2 || n != 2 || err != nil {
		t.Fatalf("t1 = %d credentials, %d sources, %v", c, n, err)
	}
	if n, err := s.AuthGuessSourceTally(ctx, "a", "", pwgT0); n != 3 || err != nil {
		t.Fatalf("source a = %d, %v; want 3 over both targets", n, err)
	}
	if n, err := s.AuthGuessSourceTally(ctx, "a", "t1", pwgT0); n != 2 || err != nil {
		t.Fatalf("source a at t1 = %d, %v; want 2", n, err)
	}
	// The repeat moved the time forward.
	if c, n, _ := s.AuthGuessTally(ctx, "t1", at(5)); c != 1 || n != 1 {
		t.Fatalf("after 5s = %d, %d; want the repeated guess only", c, n)
	}
	// A source is full at one target after three credentials, and what it
	// sent there does not hide what it sends to another.
	must0(t, s.AuthGuessRecord(ctx, []store.AuthGuess{guessAt("t1", "a", "v", at(10)), guessAt("t1", "a", "w", at(10)), guessAt("t2", "a", "w2", at(10))}, lim))
	if n, _ := s.AuthGuessSourceTally(ctx, "a", "", pwgT0); n != 5 {
		t.Fatalf("source a = %d; want 3 at t1 and 2 at t2", n)
	}
	// Past the target's cap the oldest rows go.
	var many []store.AuthGuess
	for i := range 8 {
		many = append(many, guessAt("t1", fmt.Sprint("s", i), fmt.Sprint("c", i), at(20+i)))
	}
	must0(t, s.AuthGuessRecord(ctx, many, lim))
	if c, n, _ := s.AuthGuessTally(ctx, "t1", pwgT0); c != 5 || n != 5 {
		t.Fatalf("t1 over its cap = %d, %d; want 5, 5", c, n)
	}
	if c, _, _ := s.AuthGuessTally(ctx, "t2", pwgT0); c != 2 {
		t.Fatalf("t2 lost a guess to t1's cap: %d", c)
	}
}

func testAuthSourceKnownIsNeverCaught(t *testing.T, s store.Store) {
	ctx := context.Background()
	hour := pwgT0.Add(time.Hour)
	catch := func(src string, at time.Time) bool {
		t.Helper()
		ok, err := s.AuthSourceCatch(ctx, store.AuthSourceRow{Source: src, CaughtAt: at, CaughtUntil: at.Add(time.Hour), Target: "bearer", Credentials: 12}, 2)
		must0(t, err)
		return ok
	}
	if row, err := s.AuthSourceGet(ctx, "nobody"); err != nil || !row.KnownUntil.IsZero() || !row.CaughtUntil.IsZero() {
		t.Fatalf("unknown source = %+v, %v", row, err)
	}
	must0(t, s.AuthSourceKnow(ctx, "home", hour))
	if catch("home", pwgT0) {
		t.Fatal("a known source was caught")
	}
	if !catch("home", hour) {
		t.Fatal("a source whose sign-in is old was not caught")
	}
	if !catch("bad", pwgT0) || catch("bad", pwgT0.Add(time.Minute)) {
		t.Fatal("a source is caught once")
	}
	row, err := s.AuthSourceGet(ctx, "bad")
	if err != nil || row.Target != "bearer" || row.Credentials != 12 || !row.CaughtAt.Equal(pwgT0) || !row.RealAt.IsZero() {
		t.Fatalf("bad = %+v, %v", row, err)
	}
	// Released, it is known.
	if ok, err := s.AuthSourceRelease(ctx, "bad", pwgT0.Add(time.Minute), hour); !ok || err != nil {
		t.Fatalf("release = %v, %v", ok, err)
	}
	if ok, _ := s.AuthSourceRelease(ctx, "bad", pwgT0.Add(time.Minute), hour); ok {
		t.Fatal("released twice")
	}
	if catch("bad", pwgT0.Add(2*time.Minute)) {
		t.Fatal("a released source was caught again at once")
	}
	// Past the cap (2) the oldest catch goes.
	for i := range 4 {
		catch(fmt.Sprint("n", i), pwgT0.Add(2*time.Hour+time.Duration(i)*time.Second))
	}
	got, err := s.AuthSourceListCaught(ctx, pwgT0.Add(2*time.Hour+10*time.Second), 10)
	if err != nil || len(got) != 2 || got[0].Source != "n3" || got[1].Source != "n2" {
		t.Fatalf("caught = %+v, %v; want n3, n2", got, err)
	}
}

func testAuthSourceRealCredentialRaisesOneAlarm(t *testing.T, s store.Store) {
	ctx := context.Background()
	alarm := func(id string, at time.Time) store.AuthAlarmRow {
		return store.AuthAlarmRow{ID: id, Kind: store.AuthAlarmRealCredential, Source: "bad", Target: "bearer", CreatedAt: at}
	}
	if ok, err := s.AuthSourceReal(ctx, alarm("alm_0", pwgT0)); ok || err != nil {
		t.Fatalf("a source nobody caught = %v, %v", ok, err)
	}
	if _, err := s.AuthSourceCatch(ctx, store.AuthSourceRow{Source: "bad", CaughtAt: pwgT0, CaughtUntil: pwgT0.Add(time.Hour), Target: "bearer"}, 10); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AuthSourceReal(ctx, alarm("alm_1", pwgT0.Add(time.Minute))); !ok || err != nil {
		t.Fatalf("first = %v, %v", ok, err)
	}
	if ok, _ := s.AuthSourceReal(ctx, alarm("alm_2", pwgT0.Add(2*time.Minute))); ok {
		t.Fatal("a second right credential raised a second alarm")
	}
	// Another account's password is another alarm.
	theirs := alarm("alm_3", pwgT0.Add(3*time.Minute))
	theirs.Account = "victim"
	if ok, err := s.AuthSourceReal(ctx, theirs); !ok || err != nil {
		t.Fatalf("a second account = %v, %v", ok, err)
	}
	if ok, err := s.AuthAlarmSeen(ctx, "alm_3", "ann", pwgT0.Add(time.Hour)); !ok || err != nil {
		t.Fatalf("seen = %v, %v", ok, err)
	}
	list, err := s.AuthAlarmList(ctx, 10)
	if err != nil || len(list) != 2 || list[1].Account != "victim" || list[0].ID != "alm_1" || list[0].Source != "bad" || !list[0].SeenAt.IsZero() {
		t.Fatalf("alarms = %+v, %v", list, err)
	}
	if ok, err := s.AuthAlarmSeen(ctx, "alm_1", "ann", pwgT0.Add(time.Hour)); !ok || err != nil {
		t.Fatalf("seen = %v, %v", ok, err)
	}
	if ok, _ := s.AuthAlarmSeen(ctx, "alm_1", "bob", pwgT0.Add(2*time.Hour)); ok {
		t.Fatal("seen twice")
	}
	if list, _ = s.AuthAlarmList(ctx, 10); list[0].SeenBy != "ann" {
		t.Fatalf("seen by %q, want the first", list[0].SeenBy)
	}
}

func openAttack(t *testing.T, s store.Store, id, target string, at time.Time) bool {
	t.Helper()
	ok, err := s.AuthAttackOpen(context.Background(), store.AuthAttackRow{ID: id, Target: target, StartedAt: at, ActiveAt: at,
		Surfaces: []string{"http"}, Credentials: 100, Sources: 10, Guesses: 100},
		store.AuthAlarmRow{ID: "alm_" + id, Kind: store.AuthAlarmAttackStarted, AttackID: id, Target: target, CreatedAt: at})
	must0(t, err)
	return ok
}

func testAuthAttackOneRunsPerTarget(t *testing.T, s store.Store) {
	ctx := context.Background()
	var opened atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			ok, err := s.AuthAttackOpen(ctx, store.AuthAttackRow{ID: fmt.Sprint("a", i), Target: "bearer", StartedAt: pwgT0, ActiveAt: pwgT0, Credentials: 100, Sources: 10},
				store.AuthAlarmRow{ID: fmt.Sprint("alm", i), Kind: store.AuthAlarmAttackStarted, AttackID: fmt.Sprint("a", i), CreatedAt: pwgT0})
			if err != nil {
				t.Error(err)
			}
			if ok {
				opened.Add(1)
			}
		})
	}
	wg.Wait()
	if n := opened.Load(); n != 1 {
		t.Fatalf("%d of 8 replicas started the attack", n)
	}
	if list, _ := s.AuthAlarmList(ctx, 10); len(list) != 1 {
		t.Fatalf("%d alarms for one attack", len(list))
	}
	if !openAttack(t, s, "other", "password:web", pwgT0) {
		t.Fatal("an attack on another target did not start")
	}
	a, ok, err := s.AuthAttackRunning(ctx, "bearer")
	if !ok || err != nil {
		t.Fatalf("running = %v, %v", ok, err)
	}
	must0(t, s.AuthAttackAdvance(ctx, a.ID, store.AuthAttackProgress{ActiveAt: pwgT0.Add(time.Minute), Surfaces: []string{"grpc", "http"}, Credentials: 90, Sources: 40, Guesses: 7, WouldRefuse: 5, WouldRefuseRight: 1}))
	must0(t, s.AuthAttackAdvance(ctx, a.ID, store.AuthAttackProgress{Surfaces: []string{"grpc", "http"}, Guesses: 3}))
	a, _, _ = s.AuthAttackRunning(ctx, "bearer")
	if a.Credentials != 100 || a.Sources != 40 || a.Guesses != 10 || a.WouldRefuse != 5 || a.WouldRefuseRight != 1 ||
		!a.ActiveAt.Equal(pwgT0.Add(time.Minute)) || fmt.Sprint(a.Surfaces) != "[grpc http]" {
		t.Fatalf("after two advances: %+v", a)
	}
}

func testAuthAttackEndsWhenIdleOnce(t *testing.T, s store.Store) {
	ctx := context.Background()
	openAttack(t, s, "old", "bearer", pwgT0)
	openAttack(t, s, "new", "password:web", pwgT0.Add(time.Hour))
	now, n := pwgT0.Add(80*time.Minute), 0
	end := func() []store.AuthAttackRow {
		t.Helper()
		out, err := s.AuthAttackEndIdle(ctx, now.Add(-30*time.Minute), now, func(a store.AuthAttackRow) store.AuthAlarmRow {
			n++
			return store.AuthAlarmRow{ID: fmt.Sprint("end", n), Kind: store.AuthAlarmAttackEnded, AttackID: a.ID, Target: a.Target, CreatedAt: now}
		})
		must0(t, err)
		return out
	}
	if got := end(); len(got) != 1 || got[0].ID != "old" || got[0].Running || !got[0].EndedAt.Equal(now) {
		t.Fatalf("ended = %+v", got)
	}
	if got := end(); len(got) != 0 || n != 1 {
		t.Fatalf("ended again: %+v (%d alarms)", got, n)
	}
	if at, err := s.AuthAttackLastEnd(ctx, "bearer"); err != nil || !at.Equal(now) {
		t.Fatalf("last end = %v, %v", at, err)
	}
	if at, err := s.AuthAttackLastEnd(ctx, "password:web"); err != nil || !at.IsZero() {
		t.Fatalf("last end of a running attack's target = %v, %v", at, err)
	}
	if !openAttack(t, s, "again", "bearer", now) {
		t.Fatal("no new attack after the old one ended")
	}
	if list, err := s.AuthAttackList(ctx, 10); err != nil || len(list) != 3 || !list[0].Running || !list[1].Running || list[2].ID != "old" {
		t.Fatalf("list = %+v, %v; want the ended one last", list, err)
	}
}

func testAuthGuardDeleteExpiredKeepsWhatIsLive(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := pwgT0.Add(40 * 24 * time.Hour)
	must0(t, s.AuthGuessRecord(ctx, []store.AuthGuess{guessAt("t", "a", "old", pwgT0), guessAt("t", "a", "new", now)},
		store.AuthGuessLimits{PerSource: 9, SourceSince: pwgT0, PerTarget: 9}))
	must0(t, s.AuthSourceKnow(ctx, "gone", pwgT0))
	must0(t, s.AuthSourceKnow(ctx, "live", now.Add(time.Hour)))
	openAttack(t, s, "ended", "bearer", pwgT0)
	if _, err := s.AuthAttackEndIdle(ctx, pwgT0.Add(time.Hour), pwgT0.Add(time.Hour), func(a store.AuthAttackRow) store.AuthAlarmRow {
		return store.AuthAlarmRow{ID: "alm_end", Kind: store.AuthAlarmAttackEnded, AttackID: a.ID, Target: a.Target, CreatedAt: pwgT0.Add(time.Hour)}
	}); err != nil {
		t.Fatal(err)
	}
	openAttack(t, s, "long", "password:web", pwgT0)
	// A guess, a source, an attack, and that attack's two alarms.
	n, err := s.AuthGuardDeleteExpired(ctx, now, now.Add(-24*time.Hour), now.Add(-30*24*time.Hour))
	if err != nil || n != 5 {
		t.Fatalf("deleted %d, %v; want 5", n, err)
	}
	if row, _ := s.AuthSourceGet(ctx, "live"); row.KnownUntil.IsZero() {
		t.Fatal("a known source was deleted")
	}
	if list, _ := s.AuthAlarmList(ctx, 10); len(list) != 1 || list[0].AttackID != "long" {
		t.Fatalf("alarms = %+v; want the running attack's", list)
	}
}

// An alarm of no attack is listed and emailed, but not out of the emails kept
// for attacks.
func testAuthAlarmRaise(t *testing.T, s store.Store) {
	ctx := context.Background()
	must0(t, s.AuthAlarmRaise(ctx, store.AuthAlarmRow{ID: "alm_1", Kind: store.AuthAlarmTeamWalkStopped, Target: "team acme/wave",
		CreatedAt: pwgT0, MailState: store.AuthAlarmMailPending}))
	if list, err := s.AuthAlarmList(ctx, 10); err != nil || len(list) != 1 || list[0].Kind != store.AuthAlarmTeamWalkStopped || list[0].Target != "team acme/wave" {
		t.Fatalf("alarms = %+v, %v", list, err)
	}
	claim := store.AuthAlarmMailClaim{Now: pwgT0, CreatedUntil: pwgT0, CreatedAfter: pwgT0.Add(-time.Hour), StaleBefore: pwgT0.Add(-time.Minute),
		CountAfter: pwgT0.Add(-time.Hour), Max: 2, ForAttacks: 2}
	if rows, err := s.AuthAlarmMailClaim(ctx, "m1", claim); len(rows) != 0 || err != nil {
		t.Fatalf("claimed %+v, %v out of the emails kept for attacks", rows, err)
	}
	claim.Max = 3
	if rows, err := s.AuthAlarmMailClaim(ctx, "m2", claim); len(rows) != 1 || err != nil {
		t.Fatalf("claimed %+v, %v; want the alarm", rows, err)
	}
}

func testAuthAlarmMail(t *testing.T, s store.Store) {
	ctx := context.Background()
	at := func(m int) time.Time { return pwgT0.Add(time.Duration(m) * time.Minute) }
	add := func(id, state string, created time.Time) {
		t.Helper()
		// One attack at its own target for each alarm.
		ok, err := s.AuthAttackOpen(ctx, store.AuthAttackRow{ID: "atk_" + id, Target: id, StartedAt: created, ActiveAt: created},
			store.AuthAlarmRow{ID: id, Kind: store.AuthAlarmAttackStarted, AttackID: "atk_" + id, Target: id, CreatedAt: created, MailState: state})
		if !ok || err != nil {
			t.Fatalf("add %s = %v, %v", id, ok, err)
		}
	}
	claim := func(mail string, now time.Time, max int) []string {
		t.Helper()
		rows, err := s.AuthAlarmMailClaim(ctx, mail, store.AuthAlarmMailClaim{Now: now, CreatedUntil: now, CreatedAfter: now.Add(-24 * time.Hour),
			StaleBefore: now.Add(-10 * time.Minute), CountAfter: now.Add(-time.Hour), Max: max})
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, r := range rows {
			if r.MailState != store.AuthAlarmMailSending {
				t.Fatalf("claimed %+v", r)
			}
			ids = append(ids, r.ID)
		}
		slices.Sort(ids)
		return ids
	}
	add("unwanted", "", at(0))
	add("old", store.AuthAlarmMailPending, at(-25*60))
	add("a", store.AuthAlarmMailPending, at(0))
	add("b", store.AuthAlarmMailPending, at(0))
	add("later", store.AuthAlarmMailPending, at(5))

	var wg sync.WaitGroup
	var got atomic.Int32
	for i := range 6 {
		wg.Go(func() {
			rows, err := s.AuthAlarmMailClaim(ctx, fmt.Sprint("m", i), store.AuthAlarmMailClaim{Now: at(1), CreatedUntil: at(1), CreatedAfter: at(-60),
				StaleBefore: at(-9), CountAfter: at(-59), Max: 6})
			if err != nil {
				t.Error(err)
			}
			got.Add(int32(len(rows)))
		})
	}
	wg.Wait()
	if got.Load() != 2 {
		t.Fatalf("%d alarms went to an email, want a and b once each", got.Load())
	}
	// At most max emails an hour, whichever alarm they are for.
	if ids := claim("n1", at(6), 1); len(ids) != 0 {
		t.Fatalf("over the limit: %v", ids)
	}
	if ids := claim("n2", at(6), 6); !slices.Equal(ids, []string{"later"}) {
		t.Fatalf("claimed %v, want later", ids)
	}
	must0(t, s.AuthAlarmMailDone(ctx, "n2", store.AuthAlarmMailFailed, "connect: refused", at(7)))
	// a and b were taken and never finished; the failed one is not tried again.
	if ids := claim("n3", at(12), 6); !slices.Equal(ids, []string{"a", "b"}) {
		t.Fatalf("claimed %v, want the two nobody finished", ids)
	}
	must0(t, s.AuthAlarmMailDone(ctx, "n3", store.AuthAlarmMailSent, "", at(13)))
	list, err := s.AuthAlarmList(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		want := map[string]string{"unwanted": "", "old": store.AuthAlarmMailPending, "a": store.AuthAlarmMailSent, "b": store.AuthAlarmMailSent, "later": store.AuthAlarmMailFailed}[a.ID]
		if a.MailState != want || (a.ID == "later") != (a.MailError == "connect: refused") || (a.ID == "unwanted" || a.ID == "old") != a.MailAt.IsZero() {
			t.Errorf("alarm %+v, want state %q", a, want)
		}
	}
}
