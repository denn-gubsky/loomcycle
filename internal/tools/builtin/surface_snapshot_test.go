package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// driverSnapshotter draws a snapshot with the real driver
// (internal/workspace/snapshotdriver) and a local Chrome or Chromium, as a
// browser session would, and reads pictures from files.
type driverSnapshotter struct {
	t      *testing.T
	chrome string
	files  map[string][]byte
	mu     sync.Mutex
	calls  int
}

func (d *driverSnapshotter) SurfaceSnapshot(_ context.Context, _ lifecycle.Owner, _ string, a workspace.SurfaceSnapshotArgs, bundle []byte) (workspace.SurfaceSnapshotResult, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	full := "0"
	if a.FullHeight {
		full = "1"
	}
	args := []string{"../../workspace/snapshotdriver/snapshot.py", strconv.Itoa(a.Width), strconv.Itoa(a.Height), strconv.Itoa(a.Scale), full, strconv.Itoa(a.MaxHeight), "--",
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--no-first-run", "--no-default-browser-check", "--deny-permission-prompts",
		"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1", "--proxy-server=0.0.0.0:9", "--proxy-bypass-list=<-loopback>"}
	if dir := os.Getenv("LOOMCYCLE_TEST_SNAPSHOT_OUT"); dir != "" {
		_ = os.WriteFile(dir+"/bundle.json", bundle, 0o600)
		_ = os.WriteFile(dir+"/args.txt", []byte(strings.Join(args[1:], "\n")), 0o600)
	}
	cmd := exec.Command("python3", args...)
	cmd.Env = append(os.Environ(), "LOOMCYCLE_SNAPSHOT_BROWSER="+d.chrome)
	cmd.Stdin = bytes.NewReader(bundle)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		d.t.Fatalf("the driver: %v: %s", err, stderr.String())
	}
	return workspace.ParseSnapshotOutput(out.Bytes())
}

func (d *driverSnapshotter) GetFileRow(_ context.Context, _ store.WorkspaceRow, a workspace.GetArgs, out io.Writer, _ int64) (int64, error) {
	b, ok := d.files[a.Path]
	if !ok {
		return 0, errors.New("no such file")
	}
	n, err := out.Write(b)
	return int64(n), err
}

// snapshotFixture is a fluid fixture whose surface takes snapshots with the
// real driver; skipped without python3 and a Chrome or Chromium.
func snapshotFixture(t *testing.T) (*fluidFixture, *driverSnapshotter, context.Context) {
	t.Helper()
	if testing.Short() {
		t.Skip("starts a browser")
	}
	chrome := findTestChrome()
	if _, err := exec.LookPath("python3"); err != nil || chrome == "" {
		t.Skip("no python3, or no Chrome or Chromium (set LOOMCYCLE_TEST_CHROME)")
	}
	f := newFluidFixture(t)
	d := &driverSnapshotter{t: t, chrome: chrome, files: map[string][]byte{"pics/dot.png": tinyPNG(t)}}
	f.surface.Snapshotter = d
	f.surface.Config.Snapshot.Enabled = true
	f.surface.Config.Snapshot.MaxHeightPx = 3000
	f.surface.Config.Snapshot.MaxPerMinute = 12
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	return f, d, ctx
}

func findTestChrome() string {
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

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	// A 1x1 PNG.
	b := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\rIDATx\x9cc\xf8\xcf\xc0\xf0\x1f\x00\x05\x00\x01\xff\x89\x99=\x1d\x00\x00\x00\x00IEND\xaeB`\x82")
	if _, err := png.Decode(bytes.NewReader(b)); err != nil {
		t.Fatalf("the test's PNG: %v", err)
	}
	return b
}

const snapshotTree = `{"id":"s1","type":"screen","children":[
  {"id":"title","type":"heading","text":"Board"},
  {"id":"dot","type":"image","file":"pics/dot.png","alt":"a dot"},
  {"id":"gone","type":"image","file":"pics/missing.png","alt":"missing"},
  {"id":"dial","type":"x-dial","label":"Volume"},
  {"id":"spacer","type":"text","text":"` + "line\\n\\n" + `"},
  {"id":"low","type":"text","text":"far down"}
]}`

// RFC IE §4: a snapshot draws the surface as stored, in the browser, and
// returns the picture with what the page noticed: a picture the workspace
// lacks, a custom component (a placeholder), and with a short viewport the
// first node below the fold. Nothing of the surface changes.
func TestSurfaceSnapshot_ReturnsPNGAtViewport(t *testing.T) {
	f, d, ctx := snapshotFixture(t)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","title":"Board","tree":`+snapshotTree+`,"design":{"system":"loom","theme":"auto"}}`)
	_, before := f.storedTree(t, ctx, "board")
	res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","width":360,"height":120}`)
	if res.IsError {
		t.Fatalf("snapshot: %s", res.Text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 1 {
		t.Fatalf("images = %d, want 1", len(res.Images))
	}
	if dir := os.Getenv("LOOMCYCLE_TEST_SNAPSHOT_OUT"); dir != "" {
		// To look at what was drawn.
		_ = os.WriteFile(dir+"/surface-snapshot.png", res.Images[0].Data, 0o600)
	}
	img, err := png.Decode(bytes.NewReader(res.Images[0].Data))
	if err != nil {
		t.Fatalf("not a PNG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 360 || b.Dy() != 120 {
		t.Errorf("picture %v, want 360x120", b)
	}
	if out["rev"] != float64(1) || out["media_type"] != "image/png" || out["sha256"] == "" || out["theme"] != "auto" {
		t.Errorf("result = %v", out)
	}
	got := map[string]bool{}
	for _, n := range out["notices"].([]any) {
		m := n.(map[string]any)
		got[m["node"].(string)+"/"+m["kind"].(string)] = true
	}
	for _, want := range []string{"gone/image_failed", "dial/skipped"} {
		if !got[want] {
			t.Errorf("notices %v lack %s", out["notices"], want)
		}
	}
	if got["dot/image_failed"] {
		t.Errorf("the picture the workspace has failed: %v", out["notices"])
	}
	foldNoticed := false
	for k := range got {
		foldNoticed = foldNoticed || strings.HasSuffix(k, "/below_fold")
	}
	if !foldNoticed {
		t.Errorf("a 120 px viewport noticed nothing below the fold: %v", out["notices"])
	}
	if _, after := f.storedTree(t, ctx, "board"); *after.FluidTree != *before.FluidTree || *after.FluidDesign != *before.FluidDesign {
		t.Error("the snapshot changed the surface")
	}
	if d.calls != 1 {
		t.Errorf("the driver ran %d times", d.calls)
	}
}

// Scale 2 doubles the pixels; a theme drawn for a snapshot is not the
// surface's; to_model false returns no picture; full_height draws past the
// viewport, up to the bound.
func TestSurfaceSnapshot_ScaleThemeFullHeightAndToModel(t *testing.T) {
	f, _, ctx := snapshotFixture(t)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","title":"Board","tree":`+snapshotTree+`,"design":{"system":"loom","theme":"auto"}}`)
	res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","width":300,"height":100,"scale":2,"full_height":true,"theme":"dark"}`)
	if res.IsError {
		t.Fatalf("snapshot: %s", res.Text)
	}
	img, err := png.Decode(bytes.NewReader(res.Images[0].Data))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 600 || b.Dy() <= 200 {
		t.Errorf("picture %v, want 600 wide and taller than one viewport at scale 2", b)
	}
	if !strings.Contains(res.Text, `"theme":"dark"`) {
		t.Errorf("result %s does not name the theme drawn", res.Text)
	}
	if _, e := f.storedTree(t, ctx, "board"); !strings.Contains(*e.FluidDesign, `"theme":"auto"`) {
		t.Errorf("the snapshot's theme was stored: %s", *e.FluidDesign)
	}
	res = f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","to_model":false}`)
	if res.IsError || len(res.Images) != 0 || !strings.Contains(res.Text, `"bytes"`) {
		t.Errorf("to_model false: images %d, %s", len(res.Images), res.Text)
	}
}

// What a snapshot refuses before any browser starts.
func TestSurfaceSnapshot_Refusals(t *testing.T) {
	f := newFluidFixture(t)
	d := &driverSnapshotter{t: t}
	f.surface.Snapshotter = d
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	if res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board"}`); refusalClass(res) != "not_found" {
		t.Errorf("no surface yet: %s", res.Text)
	}
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+gameTree+`}`)
	if res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board"}`); refusalClass(res) != "snapshot_off" {
		t.Errorf("switched off: %s", res.Text)
	}
	f.surface.Config.Snapshot = config.WorkspaceSurfaceSnapshot{Enabled: true, MaxHeightPx: 4000, MaxPerMinute: 1}
	for _, c := range []struct{ in, want string }{
		{`{"op":"snapshot","workspace":"board","theme":"dark"}`, "unknown_theme"},
		{`{"op":"snapshot","workspace":"board","width":4000}`, "invalid_argument"},
		{`{"op":"snapshot","workspace":"board","scale":3}`, "invalid_argument"},
		{`{"op":"snapshot","workspace":"board","color_scheme":"blue"}`, "invalid_argument"},
		{`{"op":"snapshot","workspace":"board","locale":"not a locale"}`, "invalid_argument"},
		{`{"op":"snapshot","workspace":"board","ops":[]}`, "invalid_argument"},
	} {
		if res := f.surfaceCall(t, ctx, c.in); refusalClass(res) != c.want {
			t.Errorf("%s: %s, want %s", c.in, res.Text, c.want)
		}
	}
	if d.calls != 0 {
		t.Errorf("a refused snapshot reached the browser %d times", d.calls)
	}
}

// Without a stand-in, the snapshot goes to the workspace's worker, which
// here runs the host engine: refused browser_unavailable, as screenshot is.
func TestSurfaceSnapshot_WorkerWithoutBrowserRefused(t *testing.T) {
	f := newFluidFixture(t)
	f.surface.Config.Snapshot.Enabled = true
	f.surface.Config.Snapshot.MaxHeightPx = 4000
	f.surface.Config.Snapshot.MaxPerMinute = 12
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+gameTree+`}`)
	if res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board"}`); refusalClass(res) != workspace.ClassBrowserUnavailable {
		t.Errorf("a host-engine worker: %s", res.Text)
	}
}

// A run takes at most max_per_minute snapshots a minute.
func TestSurfaceSnapshot_RateLimited(t *testing.T) {
	var r shotRate
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	if !r.take("run", now, 2) || !r.take("run", now, 2) {
		t.Fatal("the first two were refused")
	}
	if r.take("run", now, 2) {
		t.Error("the third in a minute was taken")
	}
	if !r.take("other", now, 2) {
		t.Error("another run's was refused")
	}
	if !r.take("run", now.Add(61e9), 2) {
		t.Error("a minute later it was still refused")
	}
}

const actionTree = `{"id":"s1","type":"screen","children":[
  {"id":"q","type":"heading","text":"Does it live in water?"},
  {"id":"note","type":"text_input","label":"Note","bind":"note","on":{"change":{"event":"note"}}},
  {"id":"pick","type":"choices","label":"Colour","bind":"colour","options":[{"value":"red","label":"Red"},{"value":"blue","label":"Blue"}],"on":{"change":{"event":"colour"}}},
  {"id":"yes","type":"choice","label":"Yes","value":true,"on":{"press":{"event":"choose","wake":true,"then":[
    {"op":"update","id":"q","props":{"text":"Does it have fins?"}}]}}}
]}`

// RFC IE §4.9: the steps run as a person's gestures. The events the page
// would have sent come back checked, with the step that caused them, and
// the prepared reaction is drawn. Nothing is published, and the stored
// tree is untouched.
func TestSurfaceSnapshot_TapReturnsTheEventAndPublishesNothing(t *testing.T) {
	f, _, ctx := snapshotFixture(t)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","title":"Board","tree":`+actionTree+`}`)
	_, before := f.storedTree(t, ctx, "board")
	res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","width":400,"height":600,"actions":[
	  {"type":{"node":"note","text":"a fish"}},{"key":"Tab"},
	  {"select":{"node":"pick","value":"blue"}},
	  {"shot":true},
	  {"tap":"yes"}]}`)
	if res.IsError {
		t.Fatalf("snapshot: %s", res.Text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	t.Logf("result: %s", res.Text)
	acts, _ := out["actions"].([]any)
	if len(acts) != 5 {
		t.Fatalf("actions = %v", out["actions"])
	}
	for _, a := range acts {
		if a.(map[string]any)["ok"] != true {
			t.Errorf("a step failed: %v", a)
		}
	}
	got := map[string]map[string]any{}
	for _, e := range out["events"].([]any) {
		m := e.(map[string]any)
		got[m["node"].(string)] = m
	}
	if e := got["yes"]; e == nil || e["name"] != "choose" || e["check"] != "ok" || e["then"] != "applied_locally" || e["label"] != "Yes" || e["step"] != float64(4) {
		t.Errorf("the tap's event = %v", got["yes"])
	}
	if e := got["note"]; e == nil || e["check"] != "ok" || e["value"] != "a fish" {
		t.Errorf("the note's change = %v", got["note"])
	}
	if e := got["pick"]; e == nil || e["check"] != "ok" || e["value"] != "blue" {
		t.Errorf("the pick = %v", got["pick"])
	}
	if st, _ := out["state"].(map[string]any); st == nil || st["local"].(map[string]any)["note"] != "a fish" {
		t.Errorf("state = %v", out["state"])
	}
	if out["step_pictures"] != float64(1) || len(res.Images) != 2 {
		t.Errorf("step pictures %v, images %d; want 1 and 2", out["step_pictures"], len(res.Images))
	}
	if _, after := f.storedTree(t, ctx, "board"); *after.FluidTree != *before.FluidTree {
		t.Error("the snapshot's tap moved the stored tree")
	}
	for _, ch := range []string{"events", "input", "state"} {
		if n := len(f.channelMessages(t, ctx, "board", ch)); n != 0 {
			t.Errorf("%s holds %d messages after a snapshot", ch, n)
		}
	}
}

// A step on a node the page does not draw stops the list there; the
// picture is still taken.
func TestSurfaceSnapshot_ActionOnMissingNodeStopsAndStillShoots(t *testing.T) {
	f, _, ctx := snapshotFixture(t)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+actionTree+`}`)
	res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","actions":[{"tap":"nowhere"},{"tap":"yes"}]}`)
	if res.IsError {
		t.Fatalf("snapshot: %s", res.Text)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(res.Text), &out)
	acts, _ := out["actions"].([]any)
	if len(acts) != 1 || acts[0].(map[string]any)["reason"] != "not_found" {
		t.Errorf("actions = %v", out["actions"])
	}
	if evs, _ := out["events"].([]any); len(evs) != 0 {
		t.Errorf("a step past the failed one ran: %v", evs)
	}
	if len(res.Images) != 1 {
		t.Errorf("images = %d, want the final picture", len(res.Images))
	}
}

// What the action list refuses before any browser starts.
func TestSurfaceSnapshot_ActionsRefused(t *testing.T) {
	f := newFluidFixture(t)
	d := &driverSnapshotter{t: t}
	f.surface.Snapshotter = d
	f.surface.Config.Snapshot = config.WorkspaceSurfaceSnapshot{Enabled: true, MaxHeightPx: 4000, MaxPerMinute: 100}
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+actionTree+`}`)
	many := strings.Repeat(`{"key":"Tab"},`, 21)
	for _, a := range []string{
		`{"tap":"yes","key":"Tab"}`, `{"jump":"yes"}`, `{"key":"F5"}`, `{"wait_ms":5000}`, `{"shot":false}`,
		`{"type":{"node":"note"}}`, `{"type":{"node":"note","text":"` + strings.Repeat("x", 2001) + `"}}`,
		`{"select":{"node":"pick","value":"green"}}`, `{"select":{"node":"yes","value":true}}`,
		`{"shot":true},{"shot":true},{"shot":true},{"shot":true},{"shot":true}`, many[:len(many)-1],
	} {
		if res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","actions":[`+a+`]}`); refusalClass(res) != "invalid_argument" {
			t.Errorf("%.60s: %s", a, res.Text)
		}
	}
	if d.calls != 0 {
		t.Errorf("a refused action list reached the browser %d times", d.calls)
	}
}

// channelMessages is what workspace ws's channel ch holds.
func (f *fluidFixture) channelMessages(t *testing.T, ctx context.Context, ws, ch string) []store.ChannelMessage {
	t.Helper()
	row := f.row(t, ctx, ws)
	msgs, err := f.st.ChannelPeek(context.Background(), row.TenantID, wsspec.StoredName(row.ID, ch), store.MemoryScopeTenant, "", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}
