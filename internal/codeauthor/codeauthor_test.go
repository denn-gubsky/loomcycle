package codeauthor

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestParse_UnknownValueIsAnError(t *testing.T) {
	for in, want := range map[string]Value{"": "", " Admin ": Admin, "tenant": Tenant, "MEMBER": Member} {
		if got, err := Parse(in); err != nil || got != want {
			t.Errorf("Parse(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"operator", "1", "members", "off"} {
		if _, err := Parse(in); err == nil || !strings.Contains(err.Error(), EnvVar) {
			t.Errorf("Parse(%q): err = %v, want one naming %s", in, err, EnvVar)
		}
	}
}

func TestDecide_DefaultFollowsThePrincipals(t *testing.T) {
	for _, tc := range []struct {
		name     string
		explicit Value
		c        Count
		want     Value
	}{
		{"none", "", Count{}, Member},
		{"one", "", Count{Principals: 1}, Member},
		{"two", "", Count{Principals: 2}, Admin},
		{"gate alone", "", Count{Gate: true}, Admin},
		{"one left of two", "", Count{Principals: 1, ClosedBefore: true}, Admin},
		{"explicit member on one left of two", Member, Count{Principals: 1, ClosedBefore: true}, Member},
		{"explicit admin on one", Admin, Count{Principals: 1}, Admin},
		{"explicit member on many", Member, Count{Principals: 9, Gate: true}, Member},
	} {
		if got := Decide(tc.explicit, tc.c); got.Value != tc.want || got.Explicit != (tc.explicit != "") {
			t.Errorf("%s: %+v, want %s", tc.name, got, tc.want)
		}
	}
}

type fixture struct {
	*Policy
	explicit Value
	c        Count
	err      error
	saveErr  error
	counts   int
	saved    int
	clock    time.Time
	log      bytes.Buffer
}

func newFixture() *fixture {
	f := &fixture{c: Count{Principals: 1}, clock: time.Unix(1000, 0)}
	f.Policy = NewPolicy(func() Value { return f.explicit }, func(context.Context) (Count, error) {
		f.counts++
		return f.c, f.err
	}, func(context.Context) error {
		if f.saveErr == nil {
			f.saved++
			f.c.ClosedBefore = true
		}
		return f.saveErr
	}, slog.New(slog.NewTextHandler(&f.log, nil)))
	f.now = func() time.Time { return f.clock }
	return f
}

func (f *fixture) value(t *testing.T) Value {
	t.Helper()
	d, err := f.InEffect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return d.Value
}

// The second principal closes the default at once, and it stays closed when one
// is left, in this process and in the next, until the setting names a value.
func TestPolicy_TheDefaultDoesNotReopenByItself(t *testing.T) {
	f := newFixture()
	if v := f.value(t); v != Member || f.saved != 0 {
		t.Fatalf("one principal: %s, stored as closed %d times", v, f.saved)
	}
	f.c.Principals = 2
	f.Flush()
	if v := f.value(t); v != Admin || f.saved != 1 {
		t.Fatalf("after a second token and a flush: %s, want admin; stored %d times, want once", v, f.saved)
	}
	f.c.Principals = 1
	f.Flush()
	if v := f.value(t); v != Admin {
		t.Fatalf("after it was retired: %s, want admin", v)
	}
	next := newFixture()
	next.c = f.c // what the store holds
	d, err := next.InEffect(context.Background())
	if err != nil || d.Value != Admin || !strings.Contains(d.Reason(), "closed; set the value explicitly to reopen") {
		t.Fatalf("after a restart: %+v (%v), reason %q", d, err, d.Reason())
	}
	next.explicit = Member
	if v := next.value(t); v != Member {
		t.Fatalf("an explicit member: %s", v)
	}
	if n := strings.Count(f.log.String(), "value in effect"); n != 2 || f.saved != 1 {
		t.Errorf("logged %d changes, want 2; stored %d times, want once:\n%s", n, f.saved, f.log.String())
	}
}

// A principal who comes and goes before anybody asks who may author code is
// remembered where it came, under any value of the setting.
func TestPolicy_APrincipalThatCameAndWentIsRemembered(t *testing.T) {
	for _, v := range []Value{"", Admin, Tenant, Member} {
		f := newFixture()
		f.explicit = v
		f.c.Principals = 2
		gone, cancel := context.WithCancel(context.Background())
		cancel() // the request that minted the token ended
		f.PrincipalsChanged(gone)
		f.c.Principals = 1
		f.PrincipalsChanged(gone)
		f.explicit = ""
		if got := f.value(t); got != Admin || f.saved != 1 {
			t.Errorf("setting %q: %s, stored %d times; want admin, once", v, got, f.saved)
		}
	}
}

// A count that failed half way still says what it saw: a gate, or the
// configuration's principals, are remembered.
func TestPolicy_WhatAFailedCountSawIsRemembered(t *testing.T) {
	f := newFixture()
	f.c, f.err = Count{Gate: true}, errors.New("db down")
	if _, err := f.InEffect(context.Background()); err == nil || f.saved != 1 {
		t.Fatalf("err %v, stored %d times, want an error and once", err, f.saved)
	}
	f.c.Gate, f.err = false, nil
	if v := f.value(t); v != Admin {
		t.Errorf("after the gate went: %s, want admin", v)
	}
}

// A store that cannot be told keeps this process closed, and is told at the
// next question.
func TestPolicy_ClosedIsStoredAgainAfterAFailure(t *testing.T) {
	f := newFixture()
	f.c.Principals, f.saveErr = 2, errors.New("db down")
	if v := f.value(t); v != Admin || !strings.Contains(f.log.String(), "level=ERROR") {
		t.Fatalf("not stored: %s, log:\n%s", v, f.log.String())
	}
	f.c.Principals = 1
	if v := f.value(t); v != Admin {
		t.Fatalf("one left, not stored yet: %s, want admin", v)
	}
	f.saveErr = nil
	if v := f.value(t); v != Admin || f.saved != 1 {
		t.Fatalf("the store is back: %s, stored %d times", v, f.saved)
	}
}

// A replica that never hears of the second principal closes all the same: the
// open default is never answered from the cache. The closed one is.
func TestPolicy_AMissedFlushNeverServesTheOpenDefault(t *testing.T) {
	f := newFixture()
	if v := f.value(t); v != Member {
		t.Fatalf("one principal: %s", v)
	}
	f.c.ClosedBefore = true // another replica stored it; nobody flushed this one
	if v := f.value(t); v != Admin {
		t.Fatalf("after another replica closed it: %s, want admin", v)
	}
	counted := f.counts
	if v := f.value(t); v != Admin || f.counts != counted {
		t.Errorf("the closed default: %s, counted %d more times, want it from the cache", v, f.counts-counted)
	}
}

func TestPolicy_FlushDuringACountIsNotLost(t *testing.T) {
	f := newFixture()
	inner := f.count
	f.count = func(ctx context.Context) (Count, error) {
		c, err := inner(ctx)
		f.c.Principals = 2 // minted after the count read the store
		f.Flush()
		return c, err
	}
	f.value(t)
	f.count = inner
	if v := f.value(t); v != Admin {
		t.Fatalf("the count from before the flush was cached: %s", v)
	}
}

func TestPolicy_StoreErrorIsReturnedAndNotCached(t *testing.T) {
	f := newFixture()
	f.err = errors.New("db down")
	if d, err := f.InEffect(context.Background()); err == nil || d.Value != Admin {
		t.Fatalf("a count that failed: %+v, %v; want an error and the closed value", d, err)
	}
	f.err = nil
	if v := f.value(t); v != Member {
		t.Fatalf("after recovery: %s", v)
	}
}

func TestPolicy_ExplicitValueNeedsNoCount(t *testing.T) {
	f := newFixture()
	f.explicit, f.err = Admin, errors.New("db down")
	if v := f.value(t); v != Admin || f.counts != 0 {
		t.Fatalf("explicit: %s after %d counts", v, f.counts)
	}
}

func TestPolicy_WarnsWhenOpenedForSeveral(t *testing.T) {
	f := newFixture()
	f.explicit, f.c.Principals = Tenant, 3
	if _, err := f.Describe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.log.String(), "level=WARN") {
		t.Errorf("no warning:\n%s", f.log.String())
	}
	g := newFixture()
	g.explicit = Member
	if _, err := g.Describe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(g.log.String(), "level=WARN") {
		t.Errorf("warned on a single operator's own choice:\n%s", g.log.String())
	}
}

// A second principal who arrives after the start makes an opened setting worth
// the warning; it is given once, however often the principals change.
func TestPolicy_WarnsWhenASecondPrincipalArrivesLater(t *testing.T) {
	f := newFixture()
	f.explicit = Member
	warnings := func() int { return strings.Count(f.log.String(), "level=WARN") }
	if _, err := f.Describe(context.Background()); err != nil || warnings() != 0 {
		t.Fatalf("alone: %v\n%s", err, f.log.String())
	}
	f.c.Principals = 2
	f.PrincipalsChanged(context.Background())
	if warnings() != 1 {
		t.Fatalf("no warning when the second principal arrived:\n%s", f.log.String())
	}
	counted := f.counts
	for range 3 {
		f.PrincipalsChanged(context.Background())
	}
	f.err = errors.New("db down")
	_, _ = f.Describe(context.Background())
	f.err = nil
	if _, err := f.Describe(context.Background()); err != nil || warnings() != 1 {
		t.Errorf("warned again: %v\n%s", err, f.log.String())
	}
	if f.counts != counted+2 {
		t.Errorf("counted %d times after the warning, want only the two reports", f.counts-counted)
	}
}

func TestPolicy_NilIsTheClosedValue(t *testing.T) {
	var p *Policy
	p.Flush()
	p.PrincipalsChanged(context.Background())
	for what, ask := range map[string]func(context.Context) (Decision, error){"InEffect": p.InEffect, "Describe": p.Describe} {
		if d, err := ask(context.Background()); err != nil || d.Value != Admin {
			t.Errorf("%s: %+v, %v, want admin", what, d, err)
		}
	}
}
