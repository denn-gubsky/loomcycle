package authwatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/alertmail"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

type mailFixture struct {
	*fixture
	m      *Mailer
	on     bool
	fail   int // sends that fail with err
	err    error
	tries  int
	mails  []string
	waited time.Duration
}

func newMailFixture(t *testing.T) *mailFixture {
	f := &mailFixture{fixture: newFixture(t), on: true, err: errors.New("connect: refused")}
	f.m = f.mailer(f.Detector)
	f.opt.Mailer = f.m
	return f
}

func (f *mailFixture) mailer(d *Detector) *Mailer {
	return NewMailer(MailOptions{
		Store:   func() store.AuthGuardStore { return f.st },
		Server:  func() (alertmail.Server, bool) { return alertmail.Server{To: []string{"ops@example.com"}}, f.on },
		Address: d.Address,
		Now:     d.opt.Now,
		Wait:    func(_ context.Context, d time.Duration) { f.waited += d },
		Send: func(_ context.Context, _ alertmail.Server, m alertmail.Message) (int, error) {
			f.tries++
			if f.fail > 0 {
				f.fail--
				return 0, f.err
			}
			f.mails = append(f.mails, m.Subject+"\n"+m.Body)
			return 0, nil
		},
	})
}

func (f *mailFixture) kicked() bool {
	select {
	case <-f.m.kick:
		return true
	default:
		return false
	}
}

func TestMailer_OneAttackIsOneStartedEmail(t *testing.T) {
	f, ctx := newMailFixture(t), context.Background()
	f.attack(200, 4)
	if !f.kicked() {
		t.Fatal("the detector did not ask for the email")
	}
	other := f.mailer(f.replica())
	f.m.SendDue(ctx, 0)
	other.SendDue(ctx, 0)
	f.attack(200, 5)
	f.m.SendDue(ctx, 0)
	if len(f.mails) != 1 || f.kicked() {
		t.Fatalf("%d emails, want 1", len(f.mails))
	}
	mail := f.mails[0]
	for _, want := range []string{"[loomcycle] Attack on sign-in started\n", "from 200 addresses", "on: http", "203.0.0.", "blocked nothing"} {
		if !strings.Contains(mail, want) {
			t.Errorf("no %q in:\n%s", want, mail)
		}
	}
	if n := strings.Count(mail, "203.0."); n != mailMaxAddresses {
		t.Errorf("%d addresses, want %d", n, mailMaxAddresses)
	}
	if strings.Contains(mail, "wrong-") {
		t.Errorf("a guess is in the email:\n%s", mail)
	}
	if a := f.alarms(t)[0]; a.MailState != store.AuthAlarmMailSent {
		t.Errorf("alarm = %+v", a)
	}
}

// The alarm anyone with an account can raise neither uses up the hour nor
// pushes an attack out of the email.
func TestMailer_AFloodOfAlarmsDoesNotHideAnAttack(t *testing.T) {
	f, ctx := newMailFixture(t), context.Background()
	flood := func(from, to int) {
		for i := from; i < to; i++ {
			src := addr(i)
			for g := range 10 {
				f.guess(src, fmt.Sprint("same-", g)) // too few different ones for an attack
			}
			f.Flush(ctx)
			f.Saw(bearer(src, "own", authguard.Accepted))
			f.Flush(ctx)
			f.m.SendDue(ctx, 0)
		}
	}
	flood(0, 9)
	if want := mailsPerHour - mailsForAttacks; len(f.mails) != want {
		t.Fatalf("%d emails, want %d", len(f.mails), want)
	}
	flood(9, 34)
	f.attack(200, 4)
	f.m.SendDue(ctx, 0)
	if n := len(f.mails); n != mailsPerHour-mailsForAttacks+1 || !strings.HasPrefix(f.mails[n-1], "[loomcycle] Attack on sign-in started\n") {
		t.Fatalf("the attack was not emailed at once: %d emails, last:\n%s", n, f.mails[n-1])
	}
	f.now = f.now.Add(61 * time.Minute)
	f.EndQuiet(ctx)
	f.m.SendDue(ctx, 0)
	last := f.mails[len(f.mails)-1]
	if !strings.HasPrefix(last, "[loomcycle] Attack on sign-in ended (and 30 more)\nAttack on sign-in ended\n") || !strings.Contains(last, "And 11 more: A right secret") {
		t.Fatalf("last email:\n%s", last)
	}
}

// A stopped team message is emailed in every mode, and its email says nothing
// of sign-in.
func TestMailer_AStoppedTeamMessageIsEmailed(t *testing.T) {
	f, ctx := newMailFixture(t), context.Background()
	f.fixture.on = false
	if err := f.TeamWalkStopped(ctx, "team acme/wave, channel jobs"); err != nil {
		t.Fatal(err)
	}
	if !f.kicked() {
		t.Fatal("the email was not asked for")
	}
	f.m.SendDue(ctx, 0)
	if len(f.mails) != 1 {
		t.Fatalf("%d emails, want 1", len(f.mails))
	}
	for _, want := range []string{"[loomcycle] A team's message was stopped\n", "team acme/wave, channel jobs", "24-hour limit", "team_message_stopped"} {
		if !strings.Contains(f.mails[0], want) {
			t.Errorf("no %q in:\n%s", want, f.mails[0])
		}
	}
	if strings.Contains(f.mails[0], "blocked nothing") {
		t.Errorf("the email speaks of sign-in:\n%s", f.mails[0])
	}
}

func TestMailer_DoesNotRepeatWhatMayHaveArrived(t *testing.T) {
	f, ctx := newMailFixture(t), context.Background()
	f.fail, f.err = 99, alertmail.ErrUnconfirmed
	f.attack(50, 4)
	f.m.SendDue(ctx, 0)
	if a := f.alarms(t)[0]; f.tries != 1 || a.MailState != store.AuthAlarmMailFailed || !strings.Contains(a.MailError, "may have arrived") {
		t.Fatalf("%d tries, alarm %+v", f.tries, a)
	}
}

func TestMailer_TriesThreeTimesThenSaysWhy(t *testing.T) {
	f, ctx := newMailFixture(t), context.Background()
	f.fail = 2
	f.attack(50, 4)
	f.m.SendDue(ctx, 0)
	if sent, failed := f.m.Counts(); sent != 1 || failed != 0 || f.tries != 3 {
		t.Fatalf("sent %d, failed %d in %d tries", sent, failed, f.tries)
	}
	f.fail = 99
	f.now = f.now.Add(2 * time.Hour)
	f.EndQuiet(ctx)
	if !f.kicked() {
		t.Fatal("the end of the attack asked for no email")
	}
	f.m.SendDue(ctx, 0)
	f.m.SendDue(ctx, 0)
	if _, failed := f.m.Counts(); failed != 1 || f.tries != 6 {
		t.Fatalf("failed %d in %d tries", failed, f.tries)
	}
	for _, a := range f.alarms(t) {
		if a.Kind == store.AuthAlarmAttackEnded && (a.MailState != store.AuthAlarmMailFailed || a.MailError != "connect: refused") {
			t.Fatalf("alarm = %+v", a)
		}
	}
	if f.waited >= 2*mailStaleAfter {
		t.Fatalf("the tries take %v, longer than another replica waits", f.waited/2)
	}
}

func TestMailer_AnotherReplicaSendsWhatAStoppedOneLeft(t *testing.T) {
	f, ctx := newMailFixture(t), context.Background()
	f.attack(50, 4)
	other := f.mailer(f.replica())
	other.SendDue(ctx, mailOthersAfter)
	if len(f.mails) != 0 {
		t.Fatal("it did not leave the alarm to the replica that recorded it")
	}
	stopped, cancel := context.WithCancel(ctx)
	f.m.opt.Wait = func(context.Context, time.Duration) { cancel() }
	f.m.SendDue(stopped, 0)
	f.now = f.now.Add(mailStaleAfter + time.Minute)
	other.SendDue(ctx, mailOthersAfter)
	if len(f.mails) != 1 {
		t.Fatalf("%d emails, want 1", len(f.mails))
	}
}

func TestMailer_WithoutAMailServerNothingIsKeptForLater(t *testing.T) {
	f, ctx := newMailFixture(t), context.Background()
	f.on = false
	f.attack(50, 4)
	f.m.SendDue(ctx, 0)
	f.on = true
	f.m.SendDue(ctx, 0)
	if a := f.alarms(t)[0]; len(f.mails) != 0 || a.MailState != "" {
		t.Fatalf("%d emails, alarm %+v", len(f.mails), a)
	}
}

func TestMailer_OneTestAtATime(t *testing.T) {
	f := newMailFixture(t)
	f.m.testing.Lock()
	if _, err := f.m.Test(context.Background(), alertmail.Server{}); !errors.Is(err, ErrTestRunning) {
		t.Fatalf("err = %v", err)
	}
	f.m.testing.Unlock()
	if _, err := f.m.Test(context.Background(), alertmail.Server{}); err != nil || len(f.mails) != 1 {
		t.Fatalf("err = %v, %d emails", err, len(f.mails))
	}
}
