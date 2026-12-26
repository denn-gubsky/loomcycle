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
	fail   int // sends that fail
	tries  int
	mails  []string
	waited time.Duration
}

func newMailFixture(t *testing.T) *mailFixture {
	f := &mailFixture{fixture: newFixture(t), on: true}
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
		Send: func(_ context.Context, _ alertmail.Server, subject, body string, _ time.Time) (int, error) {
			f.tries++
			if f.fail > 0 {
				f.fail--
				return 0, errors.New("connect: refused")
			}
			f.mails = append(f.mails, subject+"\n"+body)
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

func TestMailer_SixAnHourAndTheRestTogether(t *testing.T) {
	f, ctx := newMailFixture(t), context.Background()
	alarm := func(i int) {
		src := addr(i)
		for g := range 10 {
			f.guess(src, fmt.Sprint("w", i, "-", g))
		}
		f.Flush(ctx)
		f.Saw(bearer(src, "right", authguard.Accepted))
		f.Flush(ctx)
		f.m.SendDue(ctx, 0)
	}
	for i := range 9 { // 90 guesses: below an attack
		alarm(i)
	}
	if len(f.mails) != mailsPerHour {
		t.Fatalf("%d emails, want %d", len(f.mails), mailsPerHour)
	}
	f.now = f.now.Add(61 * time.Minute)
	f.m.SendDue(ctx, mailOthersAfter)
	if len(f.mails) != mailsPerHour+1 || !strings.HasPrefix(f.mails[mailsPerHour], "[loomcycle] 3 sign-in alarms\n") {
		t.Fatalf("%d emails, last:\n%s", len(f.mails), f.mails[len(f.mails)-1])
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
