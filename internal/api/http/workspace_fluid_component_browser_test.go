package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC HM Amendment 3, in a real browser: a surface framed by another
// origin, through its frame capability and behind the server's own security
// headers, draws an x- node as a nested frame at the component host. The
// host's inline script runs under its hash, imports the component's module
// from a blob in its opaque origin, mounts it, and what the component emits
// reaches the core on the component path and is published as the
// component's. Nothing in the component's frame sees the capability: the
// component reports its own address, its document's referrer and whether a
// fetch is possible, and the test checks all three.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.
func TestFluidComponent_ACustomComponentRunsInAFrameOfItsOwn(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome or Chromium (set LOOMCYCLE_TEST_CHROME)")
	}
	tf := newTicketFixture(t, false, time.Hour)
	tf.f.m.SetExpose(lifecycle.ExposeLimits{Enabled: true, MaxLease: 8 * time.Hour})
	ctx := context.Background()
	decl, err := workspacelink.ParseDeclaration(json.RawMessage(`{
		"events": {"from": "app", "wake": true}, "input": {"from": "app"},
		"state": {"from": "app", "max_messages": 1, "listen": false}}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := tf.f.st.WorkspaceSetChannels(ctx, "acme", "ws_1", nil, &decl); err != nil || !ok {
		t.Fatalf("declare: %v, %v", ok, err)
	}
	tree := `{"rev":1,"root":{"id":"s1","type":"screen","children":[
	  {"id":"dial","type":"x-dial","label":"Volume","start":7,"on":{"turn":{"event":"turn","wake":true}}}]}}`
	if ok, err := tf.f.st.WorkspaceExposureSetTree(ctx, "acme", testExposureID, nil, &tree); err != nil || !ok {
		t.Fatalf("tree: %v, %v", ok, err)
	}
	tf.f.files = map[string][]byte{"components/dial.js": []byte(componentDialScript)}
	bus := channels.NewBus()
	tf.s.SetFluidIntake(workspacelink.NewHandler(tf.f.st, &channels.StorePublisher{Store: tf.f.st, Bus: bus}, bus, 60), tf.f.st, fluid.Limits{})

	// The routes behind the server's own security headers, as Mux serves
	// them: the component host must answer framable through them.
	mux := tf.s.exposureRoutes(http.NewServeMux())
	mux.Handle("GET /v1/fluid/component-host", recoveryMiddleware(http.HandlerFunc(handleFluidComponentHost)))
	ts := httptest.NewServer(tf.s.securityHeaders(mux))
	t.Cleanup(ts.Close)

	m := mustFrame(t, ts, "alice-token", testExposureID)
	frameCap := capOf(t, m.FramePath)
	board := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><iframe sandbox="allow-scripts" style="width:600px;height:400px" src="%s%s"></iframe>`, ts.URL, m.FramePath)
	}))
	t.Cleanup(board.Close)

	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	profile, err := os.MkdirTemp("", "loomcycle-component-chrome-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for i := 0; i < 50 && os.RemoveAll(profile) != nil; i++ {
			time.Sleep(100 * time.Millisecond)
		}
	})
	cmd := exec.CommandContext(runCtx, chrome, "--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
		"--disable-extensions", "--user-data-dir="+profile, board.URL)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the browser: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	var ev store.ChannelMessage
	for {
		msgs, err := tf.f.st.ChannelPeek(ctx, "acme", wsspec.StoredName("ws_1", fluid.ChannelEvents), store.MemoryScopeTenant, "", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) > 0 {
			ev = msgs[0]
			break
		}
		select {
		case <-runCtx.Done():
			t.Fatal("the component's event never reached the core")
		case <-time.After(200 * time.Millisecond):
		}
	}
	if k := wsspec.PublisherKind(wsspec.StoredName("ws_1", fluid.ChannelEvents), ev.PublishedByUserID); k != wsspec.PublisherKindComponent {
		t.Errorf("publisher_kind %q (publisher %q), want component", k, ev.PublishedByUserID)
	}
	var msg struct {
		Node, Name string
		Value      struct {
			Start          int    `json:"start"`
			Href           string `json:"href"`
			Referrer       string `json:"referrer"`
			Fetch          string `json:"fetch"`
			Origin         string `json:"origin"`
			ParentReadable bool   `json:"parent_readable"`
		}
	}
	if err := json.Unmarshal([]byte(ev.Payload), &msg); err != nil {
		t.Fatalf("payload %s: %v", ev.Payload, err)
	}
	t.Logf("the component reported: %s", ev.Payload)
	if msg.Node != "dial" || msg.Name != "turn" || msg.Value.Start != 7 {
		t.Errorf("event %s, want dial/turn with the node's props", ev.Payload)
	}
	if !strings.HasSuffix(msg.Value.Href, "/v1/fluid/component-host") || strings.Contains(msg.Value.Href, frameCap) {
		t.Errorf("the component's frame is at %q", msg.Value.Href)
	}
	if strings.Contains(msg.Value.Referrer, frameCap) || strings.Contains(string(ev.Payload), frameCap) {
		t.Errorf("the component saw the capability: %s", ev.Payload)
	}
	if msg.Value.Origin != "null" || msg.Value.ParentReadable {
		t.Errorf("the component's origin is %q, parent readable %v; want an opaque origin cut off from the page", msg.Value.Origin, msg.Value.ParentReadable)
	}
	if msg.Value.Fetch == "ok" {
		t.Error("the component could fetch")
	}
}

// componentDialScript is a component that, once mounted, reports what its
// frame can see as the value of its declared event.
const componentDialScript = `
export default class Dial {
  async mount(el, props, api) {
    el.textContent = props.label;
    let fetched = "blocked";
    try { await fetch("/v1/fluid/component-host"); fetched = "ok"; } catch (_) {}
    let parentReadable = false;
    try { parentReadable = !!window.parent.document; } catch (_) {}
    api.emit("turn", { start: props.start, href: location.href, referrer: document.referrer,
      fetch: fetched, origin: self.origin, parent_readable: parentReadable });
  }
}
`
