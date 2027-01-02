package authwatch

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/alertmail"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The limits on alarm emails (RFC JB §8.1).
const (
	// mailsPerHour is over all replicas. Alarms above it wait for the next
	// email.
	mailsPerHour = 6
	// mailsForAttacks of them are only for the start or end of an attack.
	// Anyone with one account can raise the other alarm at will, and must not
	// use up the hour with it.
	mailsForAttacks = 2
	// mailOthersAfter is when a replica takes an alarm another one recorded:
	// that one stopped, or the hour was full.
	mailOthersAfter = 2 * time.Minute
	// mailStaleAfter is when an email that was being sent counts as lost. It
	// is longer than every try together.
	mailStaleAfter = 10 * time.Minute
	// mailMaxAge is how old an alarm may be and still be sent.
	mailMaxAge       = 24 * time.Hour
	mailMaxAlarms    = 20
	mailMaxAddresses = 10
)

// mailWaits are the pauses before each try.
var mailWaits = []time.Duration{0, 30 * time.Second, 2 * time.Minute}

// ErrTestRunning is returned while another test email is being sent.
var ErrTestRunning = errors.New("a test email is already being sent")

// MailOptions are what a Mailer needs from the server.
type MailOptions struct {
	Store func() store.AuthGuardStore
	// Server is the mail server as configured now; false when there is none.
	Server func() (alertmail.Server, bool)
	// Address turns a source back into its address, "" when unknown.
	Address func(source string) string
	// Send is alertmail.Send, Wait a sleep and Now time.Now when nil.
	Send func(ctx context.Context, s alertmail.Server, m alertmail.Message) (int, error)
	Wait func(ctx context.Context, d time.Duration)
	Now  func() time.Time
}

// Mailer emails the alarms the detectors recorded.
type Mailer struct {
	opt          MailOptions
	kick         chan struct{}
	testing      sync.Mutex
	sent, failed atomic.Uint64
}

// NewMailer builds a Mailer; Run makes it work.
func NewMailer(opt MailOptions) *Mailer {
	if opt.Send == nil {
		opt.Send = alertmail.Send
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Wait == nil {
		opt.Wait = func(ctx context.Context, d time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		}
	}
	return &Mailer{opt: opt, kick: make(chan struct{}, 1)}
}

// Kick asks for this replica's new alarms to be sent. It never waits.
func (m *Mailer) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Counts are the emails this replica sent and gave up on.
func (m *Mailer) Counts() (sent, failed uint64) { return m.sent.Load(), m.failed.Load() }

// Run sends alarms until ctx ends.
func (m *Mailer) Run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.kick:
			m.SendDue(ctx, 0)
		case <-tick.C:
			m.SendDue(ctx, mailOthersAfter)
		}
	}
}

// SendDue sends the alarms at least minAge old that nobody sent, in one email.
func (m *Mailer) SendDue(ctx context.Context, minAge time.Duration) {
	srv, ok := m.opt.Server()
	if !ok {
		return
	}
	st, now, id := m.opt.Store(), m.opt.Now(), "mail_"+rand.Text()
	claimCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	alarms, err := st.AuthAlarmMailClaim(claimCtx, id, store.AuthAlarmMailClaim{Now: now, CreatedUntil: now.Add(-minAge),
		CreatedAfter: now.Add(-mailMaxAge), StaleBefore: now.Add(-mailStaleAfter), CountAfter: now.Add(-time.Hour), Max: mailsPerHour, ForAttacks: mailsForAttacks})
	if err != nil {
		slog.WarnContext(ctx, "auth guard: reading the alarms to email failed", "err", err)
		return
	}
	if len(alarms) == 0 {
		return
	}
	subject, body := m.compose(claimCtx, st, alarms)
	var refused int
	for _, wait := range mailWaits {
		m.opt.Wait(ctx, wait)
		if ctx.Err() != nil {
			return // another replica, or this one started again, takes them
		}
		if refused, err = m.opt.Send(ctx, srv, alertmail.Message{ID: id, Subject: subject, Body: body, Date: now}); err == nil {
			break
		}
		slog.WarnContext(ctx, "auth guard: an alarm email was not sent", "err", err)
		if errors.Is(err, alertmail.ErrUnconfirmed) {
			break
		}
	}
	state, detail := store.AuthAlarmMailSent, ""
	switch {
	case err != nil:
		state, detail = store.AuthAlarmMailFailed, err.Error()
		m.failed.Add(1)
	case refused > 0:
		detail = fmt.Sprintf("the mail server refused %d of %d recipients", refused, len(srv.To))
		fallthrough
	default:
		m.sent.Add(1)
	}
	// Also when the server is stopping: an email that was sent must not be
	// sent again.
	doneCtx, cancelDone := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancelDone()
	if err := st.AuthAlarmMailDone(doneCtx, id, state, detail, m.opt.Now()); err != nil {
		slog.WarnContext(ctx, "auth guard: recording an alarm email failed", "err", err)
	}
}

// Test sends a test email now, one try, and returns how many recipients were
// refused.
func (m *Mailer) Test(ctx context.Context, srv alertmail.Server) (int, error) {
	if !m.testing.TryLock() {
		return 0, ErrTestRunning
	}
	defer m.testing.Unlock()
	return m.opt.Send(ctx, srv, alertmail.Message{ID: "test_" + rand.Text(), Subject: "[loomcycle] Test email", Date: m.opt.Now(),
		Body: "This is a test. loomcycle will send alarms about attacks on sign-in to this address.\n"})
}

// compose writes one email about alarms. Nothing in it was written by whoever
// attacks: only times, counts, addresses and names of gates, teams and channels.
func (m *Mailer) compose(ctx context.Context, st store.AuthGuardStore, alarms []store.AuthAlarmRow) (subject, body string) {
	// Attacks first: only so many alarms are written out.
	slices.SortFunc(alarms, func(a, b store.AuthAlarmRow) int {
		return cmp.Or(cmp.Compare(alarmRank(a.Kind), alarmRank(b.Kind)), a.CreatedAt.Compare(b.CreatedAt))
	})
	attacks := map[string]store.AuthAttackRow{}
	// An email without the figures is better than none.
	if rows, err := st.AuthAttackList(ctx, 200); err == nil {
		for _, a := range rows {
			attacks[a.ID] = a
		}
	}
	caught, _ := st.AuthSourceListCaught(ctx, m.opt.Now(), 200)

	subject = "[loomcycle] " + alarmTitle(alarms[0].Kind)
	if n := len(alarms) - 1; n > 0 {
		subject += fmt.Sprintf(" (and %d more)", n)
	}
	var b strings.Builder
	addresses := mailMaxAddresses
	for i, a := range alarms {
		if i == mailMaxAlarms {
			more := map[string]int{}
			for _, a := range alarms[i:] {
				more[alarmTitle(a.Kind)]++
			}
			for _, title := range slices.Sorted(maps.Keys(more)) {
				fmt.Fprintf(&b, "And %d more: %s\n", more[title], title)
			}
			b.WriteString("\n")
			break
		}
		fmt.Fprintf(&b, "%s\n%s, target %s\n", alarmTitle(a.Kind), utc(a.CreatedAt), a.Target)
		if at, ok := attacks[a.AttackID]; ok {
			fmt.Fprintf(&b, "Since %s: %d guesses of %d different wrong credentials from %d addresses, on: %s\n",
				utc(at.StartedAt), at.Guesses, at.Credentials, at.Sources, strings.Join(at.Surfaces, ", "))
		}
		if a.Kind == store.AuthAlarmRealCredential {
			b.WriteString("Unless you know that its owner mistyped it a few times first, assume that the secret has leaked and change it.\n")
			if addr := m.opt.Address(a.Source); addr != "" && addresses > 0 {
				addresses--
				fmt.Fprintf(&b, "Address: %s\n", addr)
			} else {
				b.WriteString("Address: see the audit trail, auth_caught_source_real_credential\n")
			}
		}
		if a.Kind == store.AuthAlarmTeamWalkStopped {
			b.WriteString("Its walks over the same messages ran into their 24-hour limit three times, so the messages were acknowledged without a result. " +
				"The audit trail names them: team_message_stopped\n")
		}
		if a.Kind == store.AuthAlarmAttackStarted {
			var list []string
			for _, c := range caught {
				if addr := m.opt.Address(c.Source); addr != "" && c.Target == a.Target && addresses > 0 {
					addresses--
					list = append(list, addr)
				}
			}
			if len(list) > 0 {
				fmt.Fprintf(&b, "Some of the addresses: %s\n", strings.Join(list, ", "))
			}
		}
		b.WriteString("\n")
	}
	if slices.ContainsFunc(alarms, func(a store.AuthAlarmRow) bool { return a.Kind != store.AuthAlarmTeamWalkStopped }) {
		b.WriteString("The server only observes: it blocked nothing beyond its limit on one address.\n")
	}
	b.WriteString("An admin sees everything it recorded at /v1/_authguard.\n")
	return subject, b.String()
}

func alarmRank(kind string) int {
	return slices.Index([]string{store.AuthAlarmAttackStarted, store.AuthAlarmAttackEnded, store.AuthAlarmRealCredential, store.AuthAlarmTeamWalkStopped}, kind)
}

func alarmTitle(kind string) string {
	switch kind {
	case store.AuthAlarmAttackStarted:
		return "Attack on sign-in started"
	case store.AuthAlarmAttackEnded:
		return "Attack on sign-in ended"
	case store.AuthAlarmRealCredential:
		return "A right secret came from a caught address"
	case store.AuthAlarmTeamWalkStopped:
		return "A team's message was stopped"
	}
	return "Sign-in alarm"
}

func utc(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }
