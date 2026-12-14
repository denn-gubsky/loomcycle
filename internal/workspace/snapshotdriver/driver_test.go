package snapshotdriver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"os"
	"os/exec"
	"testing"
)

// The tests run the driver with python3 and a local Chrome or Chromium
// (LOOMCYCLE_TEST_CHROME, else the usual places); without either they are
// skipped. The switches are the worker's that matter here: no address is
// reachable but through the driver's interception. --no-sandbox and
// --disable-dev-shm-usage are the worker's too: Ubuntu 24.04 runners restrict
// the user namespaces Chrome's own sandbox needs, and the browser crashes.
var testSwitches = []string{"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--no-first-run", "--no-default-browser-check",
	"--deny-permission-prompts", "--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1",
	"--proxy-server=0.0.0.0:9", "--proxy-bypass-list=<-loopback>"}

func findChrome() string {
	if p := os.Getenv("LOOMCYCLE_TEST_CHROME"); p != "" {
		return p
	}
	for _, p := range []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, n := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

type header struct {
	Notices []map[string]any `json:"notices"`
	Errors  []string         `json:"errors"`
	Width   int              `json:"width"`
	Height  int              `json:"height"`
}

// runDriver runs the driver on bundle and returns its header and picture.
func runDriver(t *testing.T, bundle map[string]any, args ...string) (header, []byte) {
	t.Helper()
	if testing.Short() {
		t.Skip("starts a browser")
	}
	chrome := findChrome()
	py, err := exec.LookPath("python3")
	if chrome == "" || err != nil {
		t.Skip("no Chrome or Chromium, or no python3")
	}
	in, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(py, append(append([]string{"snapshot.py"}, args...), append([]string{"--"}, testSwitches...)...)...)
	cmd.Env = append(os.Environ(), "LOOMCYCLE_SNAPSHOT_BROWSER="+chrome)
	cmd.Stdin = bytes.NewReader(in)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("the driver: %v: %s", err, stderr.String())
	}
	line, pic, ok := bytes.Cut(out.Bytes(), []byte("\n"))
	if !ok {
		t.Fatalf("no header line: %q", out.String())
	}
	var h header
	if err := json.Unmarshal(line, &h); err != nil {
		t.Fatalf("header %q: %v", line, err)
	}
	return h, pic
}

func file(ct string, body string) map[string]any {
	return map[string]any{"headers": map[string]string{"Content-Type": ct}, "body": base64.StdEncoding.EncodeToString([]byte(body))}
}

// probePage draws itself, then tries the network every way a page can, and
// reports what reached it as its errors.
const probePage = `<!doctype html><html><head><script src="./probe.js"></script></head>
<body style="margin:0;background:#fff"><div id="tall" style="height:1500px">top</div></body></html>`

const probeJS = `window.addEventListener("load", async () => {
  const tries = { external: "https://example.com/", loopback: "http://127.0.0.1:8790/", other: "/not-in-the-bundle" };
  const reached = [];
  for (const [name, url] of Object.entries(tries)) {
    try { await fetch(url); reached.push(name); } catch (_) {}
  }
  let posted = "no";
  try { const r = await fetch("./_fluid/event", { method: "POST", body: "{}" }); posted = String(r.status); } catch (_) {}
  window.__fluidSnapshot = { done: true, notices: [{ node: "tall", kind: "below_fold" }], errors: reached.concat(["post:" + posted]) };
});`

func probeBundle() map[string]any {
	const entry = "/v1/workspaces/exposures/snapshot/"
	return map[string]any{
		"entry": entry,
		"files": map[string]any{
			entry:              file("text/html; charset=utf-8", probePage),
			entry + "probe.js": file("text/javascript", probeJS),
		},
		"posts": []string{entry + "_fluid/event"},
	}
}

// RFC IE §4.2: the page is drawn from the bundle alone. Nothing outside it
// answers, the loopback included; an event post the bundle names answers
// 202, as the intake answers an applied reaction (§4.9); the page's own
// report comes back in the header.
func TestSnapshotDriver_AnswersOnlyFromTheBundleAndFailsTheRest(t *testing.T) {
	h, pic := runDriver(t, probeBundle(), "400", "300", "1", "0", "4000")
	if len(h.Errors) != 1 || h.Errors[0] != "post:202" {
		t.Errorf("the page reached %v; want only the bundle's event post (post:202)", h.Errors)
	}
	if len(h.Notices) != 1 || h.Notices[0]["node"] != "tall" {
		t.Errorf("notices = %v", h.Notices)
	}
	img, err := png.Decode(bytes.NewReader(pic))
	if err != nil {
		t.Fatalf("not a PNG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 400 || b.Dy() != 300 {
		t.Errorf("picture %v, want 400x300", b)
	}
}

// Scale 2 doubles the picture's pixels; full height draws the whole page,
// up to its bound.
func TestSnapshotDriver_ScaleAndFullHeight(t *testing.T) {
	h, pic := runDriver(t, probeBundle(), "300", "200", "2", "1", "1000")
	img, err := png.Decode(bytes.NewReader(pic))
	if err != nil {
		t.Fatalf("not a PNG: %v", err)
	}
	if h.Height != 1000 {
		t.Errorf("height %d, want 1000 (the page is 1500 px, the bound 1000)", h.Height)
	}
	if b := img.Bounds(); b.Dx() != 600 || b.Dy() != 2000 {
		t.Errorf("picture %v, want 600x2000", b)
	}
}

// The driver starts the browser without the system key store. A macOS
// Keychain that is slow to answer held the cookie store, and with it the
// navigation's Fetch.requestPaused, past the driver's deadline: every
// snapshot hung. Checked with a stand-in browser that records its switches.
func TestSnapshotDriver_StartsTheBrowserWithoutTheKeyStore(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	args := dir + "/args"
	fake := dir + "/browser"
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+args+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	in, err := json.Marshal(probeBundle())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(py, "snapshot.py", "200", "100", "1", "0", "4000", "--", "--headless=new")
	cmd.Env = append(os.Environ(), "LOOMCYCLE_SNAPSHOT_BROWSER="+fake)
	cmd.Stdin = bytes.NewReader(in)
	if err := cmd.Run(); err == nil {
		t.Fatal("the driver succeeded with a browser that never answers")
	}
	got, err := os.ReadFile(args)
	if err != nil {
		t.Fatalf("the stand-in browser did not run: %v", err)
	}
	for _, want := range []string{"--use-mock-keychain", "--password-store=basic"} {
		if !bytes.Contains(got, []byte(want+"\n")) {
			t.Errorf("the browser was started without %s; switches:\n%s", want, got)
		}
	}
}

// A page that never says it is done is still shot at the deadline, and the
// header says it did not finish.
func TestSnapshotDriver_APageThatNeverFinishesIsShotAnyway(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the page's deadline")
	}
	const entry = "/v1/workspaces/exposures/snapshot/"
	b := map[string]any{"entry": entry, "files": map[string]any{entry: file("text/html", "<!doctype html><p>never done</p>")}}
	h, pic := runDriver(t, b, "200", "100", "1", "0", "4000")
	if len(h.Errors) != 1 || !bytes.Contains([]byte(h.Errors[0]), []byte("did not finish")) {
		t.Errorf("errors = %v", h.Errors)
	}
	if _, err := png.Decode(bytes.NewReader(pic)); err != nil {
		t.Errorf("not a PNG: %v", err)
	}
}
