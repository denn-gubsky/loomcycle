package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC HM §6, Amendment 3: a custom component is the agent's own code, drawn
// in a frame of its own. Its file is served only from components/, its
// events only on their own path and only as the component's.

// componentTree draws a custom component beside a plain choice.
const componentTree = `{"rev":5,"root":{"id":"s1","type":"screen","children":[
  {"id":"dial","type":"x-dial","label":"Volume","on":{"turn":{"event":"turn","wake":true},"peek":{"event":"peek"}}},
  {"id":"yes","type":"choice","value":true,"on":{"press":{"event":"choose","wake":true}}}
]}}`

var (
	componentEvent = surfaceBase + fluidComponentEventPath
	componentFile  = surfaceBase + fluidComponentPath
)

func componentSurface(t *testing.T) *exposureFixture {
	t.Helper()
	f := surfaceExposureOf(t, true, componentTree, `{"from": "app", "wake": true}`)
	f.files = map[string][]byte{
		"components/dial.js":  []byte("export default class { mount(el) { el.textContent = 'dial'; } }"),
		"components/other.js": []byte("export default class {}"),
		"components/huge.js":  []byte(strings.Repeat("/", fluidMaxComponent+1)),
		"dial.js":             []byte("not a component"),
	}
	return f
}

// The component's file is the workspace's components/<name>.js, of a
// component the tree draws, within the bound, as JavaScript that runs no
// script as a document.
func TestFluidComponent_ServesOnlyTheTreesComponentsFromComponents(t *testing.T) {
	f := componentSurface(t)
	w := f.as(alice, http.MethodGet, componentFile+"dial.js", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "mount(el)") {
		t.Fatalf("dial.js: %d %s", w.Code, w.Body)
	}
	h := w.Header()
	if h.Get("Content-Type") != "text/javascript; charset=utf-8" || h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Content-Security-Policy") != fluidComponentFilePolicy {
		t.Errorf("headers %v", h)
	}
	for _, p := range []string{
		"other.js",         // a file the tree draws no component of
		"dial",             // not .js
		"Dial.js",          // not a component name
		".dial.js",         // a dot-file
		"%2e%2e%2fdial.js", // climbing out
		"a/dial.js",        // a path
		"huge.js",          // drawn by no node, and over the bound anyway
	} {
		if w := f.as(alice, http.MethodGet, componentFile+p, nil); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, w.Code)
		}
	}
	f.mu.Lock()
	reads := append([]string(nil), f.fileReads...)
	f.mu.Unlock()
	if len(reads) != 1 || reads[0] != "components/dial.js" {
		t.Errorf("the workspace was read for %v, want only components/dial.js", reads)
	}
	if n := f.seenCount(); n != 0 {
		t.Errorf("the workspace's server was asked %d times", n)
	}
}

func TestFluidComponent_RefusesAFileOverTheBound(t *testing.T) {
	f := surfaceExposureOf(t, true, strings.Replace(componentTree, "x-dial", "x-huge", 1), `{"from": "app", "wake": true}`)
	f.files = map[string][]byte{"components/huge.js": []byte(strings.Repeat("/", fluidMaxComponent+1))}
	if w := f.as(alice, http.MethodGet, componentFile+"huge.js", nil); w.Code != http.StatusNotFound {
		t.Errorf("a file over the bound: %d", w.Code)
	}
}

// The host document holds no credential and lets the component fetch
// nothing: an opaque origin, its own script by hash and the module from a
// blob, no fetch, frame, form or base. It may be framed, and is served with
// no credential even where the runtime asks one for everything else.
func TestFluidComponent_TheHostIsStaticFramableAndFetchesNothing(t *testing.T) {
	cfg := &config.Config{Env: config.Env{AuthToken: "test-token"}, Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fluidComponentHostRoute, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != string(shell.ComponentHost()) {
		t.Fatalf("host: %d", rec.Code)
	}
	policy := rec.Header().Get("Content-Security-Policy")
	if policy != shell.ComponentHostPolicy {
		t.Fatalf("policy %q", policy)
	}
	for _, want := range []string{"sandbox allow-scripts;", "default-src 'none'", "script-src 'sha256-", "' blob:;", "base-uri 'none'", "form-action 'none'"} {
		if !strings.Contains(policy, want) {
			t.Errorf("policy lacks %q", want)
		}
	}
	for _, never := range []string{"allow-same-origin", "connect-src", "frame-src", "'self'", "'unsafe-eval'", "script-src 'unsafe-inline'"} {
		if strings.Contains(policy, never) {
			t.Errorf("policy has %q", never)
		}
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %v", rec.Header())
	}
	// A component's markup may not have a name resolved in advance (no
	// content security policy governs it), nor ask for a device, sensor,
	// payment or clipboard feature.
	if got := rec.Header().Get("X-DNS-Prefetch-Control"); got != "off" {
		t.Errorf("X-DNS-Prefetch-Control %q, want off", got)
	}
	if got := rec.Header().Get("Permissions-Policy"); got != shell.PermissionsPolicy {
		t.Errorf("Permissions-Policy %q", got)
	}
	// It is there to be framed: the server-wide DENY would refuse every
	// component's frame.
	if xfo := rec.Header().Values("X-Frame-Options"); len(xfo) != 0 {
		t.Errorf("X-Frame-Options %v: the browser would refuse the component's frame", xfo)
	}
	// Everything else still asks for the credential.
	rec = httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/_routing", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("an authenticated route answered %d with no credential", rec.Code)
	}
}

// A component's event is published as the component's, never the
// person's, on the channel its wake selects.
func TestFluidComponent_PublishesAnEventAsTheComponents(t *testing.T) {
	f := componentSurface(t)
	if w := f.postAs(alice, componentEvent, "application/json", `{"node":"dial","name":"turn","value":{"to":7}}`); w.Code != http.StatusAccepted {
		t.Fatalf("an emit: %d %s", w.Code, w.Body)
	}
	if w := f.postAs(alice, componentEvent, "application/json", `{"node":"dial","name":"peek"}`); w.Code != http.StatusAccepted {
		t.Fatalf("a quiet emit: %d %s", w.Code, w.Body)
	}
	ev := f.surfaceMessages(t, "events")
	if len(ev) != 1 || canonJSON(t, ev[0].Payload) != canonJSON(t, `{"fluid":1,"kind":"event","rev":5,"node":"dial","name":"turn","value":{"to":7},"label":"Volume"}`) {
		t.Fatalf("events = %+v", ev)
	}
	if ev[0].PublishedByUserID != wsspec.ComponentPublisher("alice") {
		t.Errorf("publisher %q", ev[0].PublishedByUserID)
	}
	if k := wsspec.PublisherKind(wsspec.StoredName("ws_1", "events"), ev[0].PublishedByUserID); k != wsspec.PublisherKindComponent {
		t.Errorf("publisher_kind = %q, want component", k)
	}
	if d := deliveryPublisher(ev[0].PublishedByUserID); d != "alice" {
		t.Errorf("delivery publisher %q", d)
	}
	if in := f.surfaceMessages(t, "input"); len(in) != 1 || in[0].PublishedByUserID != wsspec.ComponentPublisher("alice") {
		t.Errorf("input = %+v", in)
	}
}

// Each kind of event is taken only on its own path. A component's event
// posted to the person's path is refused, never published as the person's:
// the core's page posts a component's events only to component-event. And
// the component path takes no event of a catalog node, nor one the
// component's node does not declare, nor a value over the bound.
func TestFluidComponent_EachKindOfEventKeepsToItsPath(t *testing.T) {
	f := componentSurface(t)
	cases := []struct {
		name, path, body string
		want             int
	}{
		{"a component's event as the person's", intakeEvent, `{"node":"dial","name":"turn","value":1}`, http.StatusUnprocessableEntity},
		{"a component's quiet event as the person's", intakeEvent, `{"node":"dial","name":"peek"}`, http.StatusUnprocessableEntity},
		{"a person's click as a component's", componentEvent, `{"node":"yes","name":"choose","value":true}`, http.StatusUnprocessableEntity},
		{"an event the component does not declare", componentEvent, `{"node":"dial","name":"spin","value":1}`, http.StatusUnprocessableEntity},
		{"a value over the bound", componentEvent, `{"node":"dial","name":"turn","value":"` + strings.Repeat("a", 9000) + `"}`, http.StatusUnprocessableEntity},
		{"a field the page never sends", componentEvent, `{"node":"dial","name":"turn","wake":false}`, http.StatusUnprocessableEntity},
		{"a node the tree lacks", componentEvent, `{"node":"gone","name":"turn"}`, http.StatusConflict},
		{"a form of another site", componentEvent, `{"node":"dial","name":"turn"}`, http.StatusUnsupportedMediaType},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctype := "application/json"
			if c.want == http.StatusUnsupportedMediaType {
				ctype = "text/plain"
			}
			if w := f.postAs(alice, c.path, ctype, c.body); w.Code != c.want {
				t.Errorf("%d %s, want %d", w.Code, w.Body, c.want)
			}
		})
	}
	for _, ch := range []string{"events", "input"} {
		if msgs := f.surfaceMessages(t, ch); len(msgs) != 0 {
			t.Errorf("%s: a refused post was published: %+v", ch, msgs)
		}
	}
	// The route's own gate holds first: another user reaches no page.
	if w := f.postAs(bob, componentEvent, "application/json", `{"node":"dial","name":"turn"}`); w.Code != http.StatusNotFound {
		t.Errorf("another user: %d", w.Code)
	}
}
