package http

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

var intakeError = surfaceBase + fluidErrorPath

// reportsErrorOf reports whether payload is the runtime's report that the page
// could not draw revision rev.
func reportsErrorOf(t *testing.T, payload json.RawMessage, rev int64) bool {
	t.Helper()
	var p struct {
		Kind string `json:"kind"`
		Rev  int64  `json:"rev"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatalf("payload %s: %v", payload, err)
	}
	return p.Kind == "error" && p.Rev == rev
}

// RFC IE §4.6: an error the page hit drawing a revision is published on
// input as the runtime's report, never as the person's, and recorded as the
// surface's last error. What the page could not have sent is refused.
func TestFluidErrorIntake_PublishedAsSystemNeverAsPerson(t *testing.T) {
	f := surfaceExposure(t, true)
	if w := f.postAs(alice, intakeError, "application/json", `{"rev":3,"message":"the chart broke"}`); w.Code != http.StatusAccepted {
		t.Fatalf("an error: %d %s", w.Code, w.Body)
	}
	in := f.surfaceMessages(t, "input")
	if len(in) != 1 || !reportsErrorOf(t, in[0].Payload, 3) {
		t.Fatalf("input = %+v", in)
	}
	// The runtime vouches only for its own words: the page's text, which
	// a person could write by hand, never goes out under the runtime's
	// name. It is kept for op=state, fenced there.
	if strings.Contains(string(in[0].Payload), "the chart broke") {
		t.Errorf("the page's text was published as the runtime's: %s", in[0].Payload)
	}
	if in[0].PublishedByUserID != wsspec.PublisherRuntime {
		t.Errorf("published by %q, want the runtime", in[0].PublishedByUserID)
	}
	if k := wsspec.PublisherKind(wsspec.StoredName("ws_1", "input"), in[0].PublishedByUserID); k != wsspec.PublisherKindRuntime {
		t.Errorf("publisher_kind = %q, want runtime", k)
	}
	if ev := f.surfaceMessages(t, "events"); len(ev) != 0 {
		t.Errorf("an error woke something: events = %+v", ev)
	}
	rec, ok := workspacelink.LastSurfaceError(f.surfaceMessages(t, wsspec.SurfaceErrorChannel), testExposureID)
	if !ok || rec.Rev != 3 || rec.Message != "the chart broke" {
		t.Errorf("the last error recorded = %+v, %v", rec, ok)
	}
	for _, c := range []struct{ name, body string }{
		{"a node", `{"rev":3,"node":"yes","message":"x"}`},
		{"no revision", `{"message":"x"}`},
		{"no message", `{"rev":3,"message":""}`},
		{"a message too long", `{"rev":3,"message":"` + strings.Repeat("x", 1001) + `"}`},
	} {
		if w := f.postAs(alice, intakeError, "application/json", c.body); w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s, want 422", c.name, w.Code, w.Body)
		}
	}
	if in := f.surfaceMessages(t, "input"); len(in) != 1 {
		t.Errorf("a refused error was published: input holds %d", len(in))
	}
	// A revision the surface never had is answered as a published one (RFC
	// IH §6.4: no answer may probe how far the stored tree has moved), and
	// dropped: the page never drew it.
	if w := f.postAs(alice, intakeError, "application/json", `{"rev":4,"message":"x"}`); w.Code != http.StatusAccepted || strings.TrimSpace(w.Body.String()) != `{"reported":true}` {
		t.Errorf("a revision past the stored one: %d %s; want 202 reported", w.Code, w.Body)
	}
	if in := f.surfaceMessages(t, "input"); len(in) != 1 {
		t.Errorf("a revision the page never drew was published: input holds %d", len(in))
	}
}

// The core holds the page to one report per revision and five a minute,
// whatever the page sends.
func TestFluidErrorIntake_CoreBoundsPerRevisionAndPerMinute(t *testing.T) {
	tree := `{"rev":9,"root":{"id":"s1","type":"screen","children":[{"id":"t","type":"text","text":"hi"}]}}`
	f := surfaceExposureOf(t, true, tree, `{"from": "app", "wake": true}`)
	post := func(rev string) int {
		return f.postAs(alice, intakeError, "application/json", `{"rev":`+rev+`,"message":"broke"}`).Code
	}
	if c := post("1"); c != http.StatusAccepted {
		t.Fatalf("the first: %d", c)
	}
	// The same revision again is answered as the first was (the answer
	// never says whether a report was a repeat) and spends the bucket as
	// the first did, but is not published again.
	if c := post("1"); c != http.StatusAccepted {
		t.Errorf("the same revision again: %d, want 202 as the first", c)
	}
	for _, rev := range []string{"2", "3", "4"} {
		if c := post(rev); c != http.StatusAccepted {
			t.Fatalf("revision %s: %d", rev, c)
		}
	}
	if c := post("5"); c != http.StatusTooManyRequests {
		t.Errorf("the sixth in a minute: %d, want 429", c)
	}
	if in := f.surfaceMessages(t, "input"); len(in) != 4 {
		t.Errorf("input holds %d errors, want 4 (revisions 1 to 4, once each)", len(in))
	}
}
