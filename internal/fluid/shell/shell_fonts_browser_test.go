package shell

import (
	"context"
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

// RFC HM Amendment 4, §A4.4 in a real browser: the page draws a design's
// font roles from the bundled files, loads only the files its design uses
// (none with no design), and does so under the page's real policy and
// sandbox. The sandbox makes the page an opaque origin, so its font fetch
// is cross-origin: the frame path answers it with Access-Control-Allow-
// Origin: *, as this server does, and a policy without font-src 'self'
// would refuse it.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.

func TestShell_LoadsOnlyTheBundledFontsItsDesignUses(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome or Chromium (set LOOMCYCLE_TEST_CHROME)")
	}
	display, err := json.Marshal(map[string]any{"type": map[string]any{"heading": "display"}})
	if err != nil {
		t.Fatal(err)
	}
	frames, _ := json.Marshal(map[string]json.RawMessage{
		"paper":   json.RawMessage(designFrame(t, fluid.DesignSelection{System: "paper", Theme: "light"}, 1)),
		"bloom":   json.RawMessage(designFrame(t, fluid.DesignSelection{System: "bloom", Theme: "light"}, 2)),
		"clear":   json.RawMessage(designFrame(t, fluid.DesignSelection{System: "clear", Theme: "light"}, 3)),
		"mono":    json.RawMessage(designFrame(t, fluid.DesignSelection{System: "mono", Theme: "light"}, 4)),
		"slate":   json.RawMessage(designFrame(t, fluid.DesignSelection{System: "slate", Theme: "light"}, 5)),
		"display": json.RawMessage(designFrame(t, fluid.DesignSelection{System: "loom", Theme: "light", Overrides: display}, 6)),
	})
	check := strings.Replace(fontCheckJS, "__FRAMES__", string(frames), 1)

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
			b, typ, ok := Font(name)
			if !ok {
				http.NotFound(w, r)
				return
			}
			mu.Lock()
			fetched = append(fetched, name)
			mu.Unlock()
			body, ct = b, typ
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
	// Each family once, and nothing the designs do not use: the server saw
	// exactly the six files.
	seen := map[string]int{}
	for _, n := range fetched {
		seen[strings.SplitN(n, ".", 2)[0]]++
	}
	for _, file := range ruledFamilies {
		if seen[file] != 1 {
			t.Errorf("%s was fetched %d times, want once: %v", file, seen[file], fetched)
		}
	}
	if len(fetched) != len(ruledFamilies) {
		t.Errorf("the page fetched %v, want each family once", fetched)
	}
}

// fontCheckJS applies each design in turn and checks, after the browser
// has drawn it, which families are loaded and which files were fetched. The
// page is sandboxed, so it reports with a simple request (text/plain, no
// preflight).
const fontCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const F = __FRAMES__;
  const loaded = () => { const s = new Set(); document.fonts.forEach((f) => { if (f.status === "loaded") s.add(f.family.replace(/"/g, "")); }); return s; };
  const settle = async () => { await sleep(400); await document.fonts.ready; await sleep(100); };

  check(document.documentElement && window.origin === "null", "the page is not sandboxed (origin " + window.origin + ")");
  const tree = { id: "s", type: "screen", children: [
    { id: "h", type: "heading", level: 1, text: "Title" },
    { id: "t", type: "text", text: "Body text, Привіт" },
    { id: "st", type: "stat", label: "Count", value: "42" },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  await window.__settled("s");
  await settle();
  check(loaded().size === 0, "a page with no design loaded fonts: " + Array.from(loaded()));

  const steps = [
    // paper's figures (the stat) are drawn in its numeric face, sans.
    ["paper", ["Source Serif 4", "Inter"]],
    ["bloom", ["Nunito"]],
    ["clear", ["Atkinson Hyperlegible Next"]],
    ["mono", ["JetBrains Mono"]],
    ["slate", []],
    ["display", ["Fraunces"]],
  ];
  for (const [name, want] of steps) {
    const before = loaded();
    window.__emit("design", F[name]);
    await settle();
    const now = loaded();
    const fresh = Array.from(now).filter((f) => !before.has(f)).sort();
    check(JSON.stringify(fresh) === JSON.stringify(want.slice().sort()),
      name + " loaded " + JSON.stringify(fresh) + ", want " + JSON.stringify(want));
  }
  check(document.fonts.check("16px Fraunces") && document.fonts.check("16px Inter"), "a loaded face does not draw");

  await fetch("./result", { method: "POST", headers: { "Content-Type": "text/plain" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", headers: { "Content-Type": "text/plain" }, body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`
