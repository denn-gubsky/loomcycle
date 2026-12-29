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
	counted  int
	clock    time.Time
	log      bytes.Buffer
}

func newFixture() *fixture {
	f := &fixture{c: Count{Principals: 1}, clock: time.Unix(1000, 0)}
	f.Policy = NewPolicy(func() Value { return f.explicit }, func(context.Context) (Count, error) {
		f.counted++
		return f.c, f.err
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

func TestPolicy_FlushClosesAndReopensTheDefaultAtOnce(t *testing.T) {
	f := newFixture()
	if v := f.value(t); v != Member {
		t.Fatalf("one principal: %s", v)
	}
	f.c.Principals = 2
	f.Flush()
	if v := f.value(t); v != Admin {
		t.Fatalf("after a second token and a flush: %s, want admin", v)
	}
	f.c.Principals = 1
	f.Flush()
	if v := f.value(t); v != Member {
		t.Fatalf("after it was retired: %s, want member", v)
	}
	if n := strings.Count(f.log.String(), "value in effect"); n != 3 {
		t.Errorf("logged %d changes, want 3:\n%s", n, f.log.String())
	}
}

func TestPolicy_MissedFlushEndsWithTheCache(t *testing.T) {
	f := newFixture()
	f.value(t)
	f.c.Principals = 2
	f.clock = f.clock.Add(cacheTTL - time.Second)
	if v := f.value(t); v != Member || f.counted != 1 {
		t.Fatalf("inside the cache: %s after %d counts", v, f.counted)
	}
	f.clock = f.clock.Add(time.Second)
	if v := f.value(t); v != Admin {
		t.Fatalf("after the cache expired: %s, want admin", v)
	}
	if cacheTTL > 30*time.Second {
		t.Error("the default may be stale for at most 30 seconds")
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
	if _, err := f.InEffect(context.Background()); err == nil {
		t.Fatal("a count that failed decided something")
	}
	f.err = nil
	if v := f.value(t); v != Member {
		t.Fatalf("after recovery: %s", v)
	}
}

func TestPolicy_ExplicitValueNeedsNoCount(t *testing.T) {
	f := newFixture()
	f.explicit, f.err = Admin, errors.New("db down")
	if v := f.value(t); v != Admin || f.counted != 0 {
		t.Fatalf("explicit: %s after %d counts", v, f.counted)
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
	counted := f.counted
	for range 3 {
		f.PrincipalsChanged(context.Background())
	}
	f.err = errors.New("db down")
	_, _ = f.Describe(context.Background())
	f.err = nil
	if _, err := f.Describe(context.Background()); err != nil || warnings() != 1 {
		t.Errorf("warned again: %v\n%s", err, f.log.String())
	}
	if f.counted != counted+2 {
		t.Errorf("counted %d times after the warning, want only the two reports", f.counted-counted)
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
