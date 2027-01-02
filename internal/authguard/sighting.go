package authguard

import (
	"sync/atomic"
)

// Result is how a sign-in attempt ended.
type Result int

const (
	// Wrong: the credential was checked and is not right.
	Wrong Result = iota
	// Accepted: the caller is signed in.
	Accepted
	// RightSecret: the password was right and a second factor is still owed.
	RightSecret
	// refused: the address was paused, so nothing was checked.
	refused
)

const (
	// SurfacePassword is a password gate's sign-in and step-up.
	SurfacePassword Surface = "password"
	// SurfaceSession is a browser session begun by any sign-in gate.
	SurfaceSession Surface = "session"
	// SurfaceWebhook is an inbound webhook whose sender presents a bearer. Its
	// attempts are not in the counts below: the receiver counts deliveries.
	SurfaceWebhook Surface = "webhook"
)

// TargetBearer is what every bearer surface guards: one set of tokens and
// hand-set secrets, whichever interface a guess arrives on.
const TargetBearer = "bearer"

// PasswordTarget is a password gate as a whole. An account is not a target of
// its own: its guesses are the gate's too, and the rule for both is the same.
func PasswordTarget(gate string) string { return "password:" + gate }

// WebhookTarget is one inbound webhook, by the receiver's key for it: each has a
// secret of its own.
func WebhookTarget(webhook string) string { return "webhook:" + webhook }

// Sighting is one finished sign-in attempt, for a Watcher.
type Sighting struct {
	Surface Surface
	Target  string
	// Source is the client address.
	Source string
	// Credential is what was presented. A Watcher keeps no more of it than a
	// keyed fingerprint.
	Credential string
	// Account is the login a password was tried for, "" for a bearer.
	Account string
	// Unguessable: the credential is of a kind nobody finds by guessing (a
	// minted token, a passkey, a provider's sign-in). A wrong one is a stale
	// one.
	Unguessable bool
	Result      Result
}

// Watcher looks for attacks across addresses. Saw is called on the sign-in
// path and must not wait.
type Watcher interface{ Saw(Sighting) }

// SetWatcher sends every later sighting to w.
func (g *Guard) SetWatcher(w Watcher) { g.watcher.Store(&w) }

// Saw reports a sign-in attempt that did not come through Before and After: a
// password's, or a session another gate began.
func (g *Guard) Saw(s Sighting) {
	if g == nil {
		return
	}
	g.count(s.Surface, s.Result)
	if w := g.watcher.Load(); w != nil && s.Source != "" {
		(*w).Saw(s)
	}
}

func (g *Guard) saw(a *Attempt, accepted bool) {
	s := Sighting{Surface: a.Surface, Target: TargetBearer, Source: a.Source, Credential: a.Credential,
		Unguessable: a.unguessable(), Result: Wrong}
	if accepted {
		s.Result = Accepted
	}
	g.Saw(s)
}

// outcomes counts one surface's attempts, indexed by Result.
type outcomes [4]atomic.Uint64

var outcomeNames = [4]string{Wrong: "wrong", Accepted: "accepted", RightSecret: "second_factor_owed", refused: "refused"}

func newCounts() map[Surface]*outcomes {
	m := map[Surface]*outcomes{}
	for _, s := range []Surface{SurfaceHTTP, SurfaceGRPC, SurfaceA2A, SurfaceUIToken, SurfaceWorker, SurfaceConversion, SurfacePassword, SurfaceSession} {
		m[s] = &outcomes{}
	}
	return m
}

func (g *Guard) count(s Surface, r Result) {
	if c := g.counts[s]; c != nil {
		c[r].Add(1)
	}
}

// Outcomes calls f with each count of attempts that is not zero.
func (g *Guard) Outcomes(f func(surface, outcome string, n uint64)) {
	for s, c := range g.counts {
		for r := range c {
			if n := c[r].Load(); n > 0 {
				f(string(s), outcomeNames[r], n)
			}
		}
	}
}
