package shell

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
)

// RFC HM Amendment 5 §A5.2 in a real browser: the page loads the tenant
// faces its design pins from ./_fluid/fonts/t/<sha256>.woff2 under the
// page's real policy (font-src 'self') and sandbox, draws the font tokens
// with them, fetches nothing for a face whose descriptors do not read, and
// drops them when the design changes to one without.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.

func TestShell_LoadsTheTenantFacesItsDesignPins(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome or Chromium (set LOOMCYCLE_TEST_CHROME)")
	}
	// The tenant's face: the bundled Inter's bytes, stored under its hash.
	face, _, ok := Font("inter.129128c3830a.woff2")
	if !ok {
		t.Fatal("no bundled Inter")
	}
	sum := sha256.Sum256(face)
	sha := hex.EncodeToString(sum[:])
	brand := func(name string) (fluid.TenantFont, bool, error) {
		return fluid.TenantFont{Name: name, Version: 2, Faces: []fluid.TenantFontFace{{Weight: 400, Style: "normal", SHA256: sha}}}, true, nil
	}
	over, _ := json.Marshal(map[string]any{"type": map[string]any{"body": "font:brand", "heading": "font:brand"}})
	pinned, err := fluid.ResolveDesignWithFonts(fluid.DesignSelection{System: "loom", Theme: "light", Overrides: over}, brand)
	if err != nil {
		t.Fatal(err)
	}
	frame := func(d fluid.DesignState, rev int) json.RawMessage {
		d.Rev = rev
		b, err := fluid.DesignFrame(d)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	// A frame whose face does not read (a path for a hash): the page loads
	// nothing for it, whatever the core sent.
	bad := pinned
	bad.Resolved.Fonts = []fluid.ResolvedFontFace{{Family: "fl-t-brand-v2", Weight: 400, Style: "normal", SHA256: "../../stream"}}
	plain, err := fluid.ResolveDesign(fluid.DesignSelection{System: "loom", Theme: "light"})
	if err != nil {
		t.Fatal(err)
	}
	frames, _ := json.Marshal(map[string]json.RawMessage{"pinned": frame(pinned, 1), "bad": frame(bad, 2), "plain": frame(plain, 3)})
	check := strings.Replace(tenantFontCheckJS, "__FRAMES__", string(frames), 1)

	var mu sync.Mutex
	var result *harnessResult
	var fetched []string
	done := make(chan struct{})
	const base = "/v1/workspaces/exposures/xp_test/"
	mux := http.NewServeMux()
	mux.HandleFunc(base, func(w http.ResponseWriter, r *http.Request) {
		rest := "/" + strings.TrimPrefix(r.URL.Path, base)
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*") // the frame path's CORS (setFrameCORS)
		var body []byte
		ct := "text/javascript; charset=utf-8"
		switch {
		case rest == "/":
			page, _, _ := Asset("/index.html")
			body = []byte(strings.Replace(string(page), `<script src="./shell.js" defer></script>`,
				`<script src="./fake-stream.js"></script><script src="./shell.js" defer></script><script src="./check.js" defer></script>`, 1))
			ct = "text/html; charset=utf-8"
		case rest == "/fake-stream.js":
			body = []byte(fakeStreamJS)
		case rest == "/check.js":
			body = []byte(check)
		case rest == "/result":
			var res harnessResult
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&res); err == nil {
				mu.Lock()
				if result == nil {
					result = &res
					close(done)
				}
				mu.Unlock()
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case strings.HasPrefix(rest, "/_fluid/fonts/"):
			name := strings.TrimPrefix(rest, "/_fluid/fonts/")
			mu.Lock()
			fetched = append(fetched, name)
			mu.Unlock()
			if name != "t/"+sha+".woff2" {
				http.NotFound(w, r)
				return
			}
			body, ct = face, "font/woff2"
		default:
			b, typ, ok := Asset(rest)
			if !ok {
				http.NotFound(w, r)
				return
			}
			body, ct = b, typ
		}
		h.Set("Content-Type", ct)
		h.Set("Content-Security-Policy", Policy) // with its sandbox
		h.Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	profile, err := os.MkdirTemp("", "loomcycle-shell-chrome-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for i := 0; i < 50 && os.RemoveAll(profile) != nil; i++ {
			time.Sleep(100 * time.Millisecond)
		}
	})
	cmd := exec.CommandContext(ctx, chrome, "--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
		"--disable-extensions", "--lang=en-US", "--user-data-dir="+profile, ts.URL+base)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the browser: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the harness never reported")
	}
	mu.Lock()
	defer mu.Unlock()
	if result.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range result.Failures {
		t.Error(f)
	}
	// The pinned face once and no other tenant path. The token's fallback
	// (the bundled sans, Inter) may load too: the browser draws by it while
	// the tenant face swaps in.
	tenant := 0
	for _, name := range fetched {
		switch {
		case name == "t/"+sha+".woff2":
			tenant++
		case strings.HasPrefix(name, "t/"):
			t.Errorf("the page fetched a tenant path no frame pins: %s", name)
		}
	}
	if tenant != 1 {
		t.Errorf("the page fetched %v, want the pinned face once", fetched)
	}
}

// tenantFontCheckJS applies the pinned design, a design whose face does not
// read, and a design with no tenant font, and checks what the page loaded.
const tenantFontCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const F = __FRAMES__;
  const families = (status) => { const s = new Set(); document.fonts.forEach((f) => { if (!status || f.status === status) s.add(f.family.replace(/"/g, "")); }); return s; };
  const settle = async () => { await sleep(400); await document.fonts.ready; await sleep(100); };

  check(window.origin === "null", "the page is not sandboxed (origin " + window.origin + ")");
  const tree = { id: "s", type: "screen", children: [
    { id: "h", type: "heading", level: 1, text: "Title" },
    { id: "t", type: "text", text: "Body text" },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  window.__emit("design", F.pinned);
  await window.__settled("s");
  await settle();
  check(families("loaded").has("fl-t-brand-v2"), "the pinned face did not load: " + Array.from(families()));
  const body = getComputedStyle(document.querySelector("[data-id=t]") || document.body).fontFamily;
  check(body.indexOf("fl-t-brand-v2") >= 0, "the text is not drawn in the tenant family: " + body);
  check(document.fonts.check('16px "fl-t-brand-v2"'), "the tenant face does not draw");

  // A theme switch keeps the set: nothing is loaded again.
  window.__emit("design", Object.assign({}, F.pinned, { rev: 9 }));
  await settle();
  let n = 0; document.fonts.forEach((f) => { if (f.family.replace(/"/g, "") === "fl-t-brand-v2") n++; });
  check(n === 1, "the face was added again for the same design: " + n);

  window.__emit("design", F.bad);
  await settle();
  check(!families().has("fl-t-brand-v2"), "a face that does not read was added: " + Array.from(families()));

  window.__emit("design", F.plain);
  await settle();
  check(Array.from(families()).every((f) => !f.startsWith("fl-t-")), "a design without tenant fonts kept one: " + Array.from(families()));

  await fetch("./result", { method: "POST", headers: { "Content-Type": "text/plain" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", headers: { "Content-Type": "text/plain" }, body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`
