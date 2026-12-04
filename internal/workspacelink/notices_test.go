package workspacelink

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// runtimeNotices is what the workspace's _runtime channel holds, oldest
// first, with its publisher checked.
func (l *linkHarness) runtimeNotices(t *testing.T) []map[string]any {
	t.Helper()
	msgs, err := l.st.ChannelPeek(context.Background(), "acme", wsspec.StoredName("ws1", wsspec.RuntimeChannel), store.MemoryScopeTenant, "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		if m.PublishedByUserID != wsspec.PublisherRuntime {
			t.Errorf("a notice published by %q, want the runtime", m.PublishedByUserID)
		}
		var v map[string]any
		if err := json.Unmarshal(m.Payload, &v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

// The worker's exited and lost reach the workspace's _runtime channel as the
// runtime, rebuilt from their own fields, under the channel's bounds.
func TestHandlerNotice_PublishesTheWorkersExitedAndLost(t *testing.T) {
	l := newLinkHarness(t)
	// The handler's clock stands still at the real time: a notice's expiry
	// is set from it, and the store reads it against the wall clock, so a
	// fixed date makes every notice expired once that date is a day past.
	now := time.Now().UTC().Truncate(time.Minute)
	l.h.Now = func() time.Time { return now }
	for _, body := range []string{
		`{"notice":"exited","server":"srv-2","exit_code":-1,"output_tail":"killed\n"}`,
		`{"notice":"lost"}`,
	} {
		if a := l.call(Call{Name: wsspec.LinkCallNotice, Body: []byte(body)}); a.Status != http.StatusAccepted {
			t.Fatalf("notice %s: %d %s", body, a.Status, a.Body)
		}
	}
	got := l.runtimeNotices(t)
	if len(got) != 2 {
		t.Fatalf("_runtime holds %v, want two notices", got)
	}
	if got[0]["notice"] != "exited" || got[0]["server"] != "srv-2" || got[0]["exit_code"] != float64(-1) || got[0]["output_tail"] != "killed\n" {
		t.Errorf("exited = %v", got[0])
	}
	if len(got[1]) != 1 || got[1]["notice"] != "lost" {
		t.Errorf("lost = %v", got[1])
	}
	msgs, _ := l.st.ChannelPeek(context.Background(), "acme", wsspec.StoredName("ws1", wsspec.RuntimeChannel), store.MemoryScopeTenant, "", "", 1)
	if want := now.Add(wsspec.RuntimeTTLSeconds * time.Second); len(msgs) != 1 || !msgs[0].ExpiresAt.Equal(want) {
		t.Errorf("a notice's expiry: %+v, want %s", msgs, want)
	}
}

// The channel keeps at most RuntimeMaxMessages notices.
func TestHandlerNotice_RuntimeChannelKeepsItsBound(t *testing.T) {
	l := newLinkHarness(t)
	for range wsspec.RuntimeMaxMessages + 5 {
		if a := l.call(Call{Name: wsspec.LinkCallNotice, Body: []byte(`{"notice":"lost"}`)}); a.Status != http.StatusAccepted {
			t.Fatalf("lost: %d %s", a.Status, a.Body)
		}
	}
	if got := l.runtimeNotices(t); len(got) != wsspec.RuntimeMaxMessages {
		t.Fatalf("_runtime holds %d notices, want %d", len(got), wsspec.RuntimeMaxMessages)
	}
}

// A notice the worker cannot send is refused and writes nothing: throttled
// is the core's own, a field a notice does not have, a server name that is
// not one, a tail over its bound, and anything but one JSON object.
func TestHandlerNotice_RefusesWhatAWorkerDoesNotSend(t *testing.T) {
	l := newLinkHarness(t)
	for _, body := range []string{
		`{"notice":"throttled","channel":"done","dropped":1}`,
		`{"notice":"exited","server":"srv-1","exit_code":0,"output_tail":"","channel":"x"}`,
		`{"notice":"exited","server":"../x","exit_code":0,"output_tail":""}`,
		`{"notice":"exited","server":"srv-1","exit_code":0,"output_tail":"` + strings.Repeat("a", wsspec.MaxNoticeTail+1) + `"}`,
		`{"notice":"lost","extra":true}`,
		`{"notice":"lost"} {"notice":"lost"}`,
		`{"notice":"other"}`,
		`not json`,
		``,
	} {
		if a := l.call(Call{Name: wsspec.LinkCallNotice, Body: []byte(body)}); a.Status != http.StatusBadRequest || errorClass(a) != "invalid_notice" {
			t.Errorf("notice %q: %d %s, want 400 invalid_notice", body, a.Status, a.Body)
		}
	}
	if got := l.runtimeNotices(t); len(got) != 0 {
		t.Fatalf("refused notices wrote %v", got)
	}
}

// A workspace without a declaration has no _runtime channel: its worker's
// notice is refused and NoticeLost writes nothing.
func TestHandlerNotice_AWorkspaceWithoutChannelsGetsNone(t *testing.T) {
	l := newLinkHarness(t)
	l.row.Channels = nil
	if a := l.call(Call{Name: wsspec.LinkCallNotice, Body: []byte(`{"notice":"lost"}`)}); a.Status != http.StatusForbidden {
		t.Errorf("a notice for a workspace without channels: %d %s", a.Status, a.Body)
	}
	if err := l.h.NoticeLost(context.Background(), l.row); err != nil {
		t.Fatal(err)
	}
	if got := l.runtimeNotices(t); len(got) != 0 {
		t.Fatalf("_runtime holds %v", got)
	}
}

// NoticeLost publishes lost for a workspace with a declaration.
func TestHandlerNoticeLost_PublishesLost(t *testing.T) {
	l := newLinkHarness(t)
	if err := l.h.NoticeLost(context.Background(), l.row); err != nil {
		t.Fatal(err)
	}
	if got := l.runtimeNotices(t); len(got) != 1 || got[0]["notice"] != "lost" {
		t.Fatalf("_runtime holds %v, want one lost", got)
	}
}

// A publish refused over a bound is reported throttled at most once a
// minute per channel, counting the refusals since the last report; another
// channel is reported apart.
func TestHandlerPublish_ThrottledIsReportedOnceAMinutePerChannel(t *testing.T) {
	l := newLinkHarness(t)
	var mu sync.Mutex
	// The handler's clock stands still at the real time: a notice's expiry
	// is set from it, and the store reads it against the wall clock, so a
	// fixed date makes every notice expired once that date is a day past.
	now := time.Now().UTC().Truncate(time.Minute)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	l.h.Now, l.h.Rate, l.h.Wakes = clock, NewRateGate(clock), NewRateGate(clock)
	pub := func(ch, body string) int {
		return l.call(Call{Name: wsspec.LinkCallPublish, Channel: ch, Body: []byte(body)}).Status
	}
	// pct takes 2 a minute: 2 pass, 98 are refused, one notice.
	for range 100 {
		pub("pct", `{"pct":1}`)
	}
	got := l.runtimeNotices(t)
	if len(got) != 1 || got[0]["notice"] != "throttled" || got[0]["channel"] != "pct" || got[0]["dropped"] != float64(1) {
		t.Fatalf("after 98 refusals in a minute: %v, want one throttled of pct, dropped 1", got)
	}
	// done is a waking channel and the wake bound is 1: its refusal is
	// reported apart.
	pub("done", `{}`)
	if s := pub("done", `{}`); s != http.StatusTooManyRequests {
		t.Fatalf("second wake: %d", s)
	}
	if got = l.runtimeNotices(t); len(got) != 2 || got[1]["channel"] != "done" {
		t.Fatalf("after done's refusal: %v", got)
	}
	// A minute on, the next refusal reports the ones no notice did.
	advance(time.Minute)
	for range 3 {
		pub("pct", `{"pct":1}`)
	}
	got = l.runtimeNotices(t)
	if len(got) != 3 || got[2]["channel"] != "pct" || got[2]["dropped"] != float64(97+1) {
		t.Fatalf("a minute on: %v, want a third throttled of pct, dropped 98", got)
	}
}
