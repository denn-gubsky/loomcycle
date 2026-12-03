package link

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func requirePython(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not on PATH")
	}
	return p
}

// Write places an executable copy under a folder named by its digest, the
// same folder each time, and writes a changed copy again.
func TestWrite_PlacesAnExecutableCopyOnceAndRepairsAChangedOne(t *testing.T) {
	dir := t.TempDir()
	bin, err := Write(dir)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(bin) != "bin" || filepath.Dir(filepath.Dir(bin)) != dir {
		t.Fatalf("bin = %q, want <dir>/<digest>/bin", bin)
	}
	path := filepath.Join(bin, Command)
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("loomlink = %v, %v; want owner-only executable", st, err)
	}
	if err := os.WriteFile(path, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := Write(dir)
	if err != nil || again != bin {
		t.Fatalf("second Write = %q, %v; want %q", again, err, bin)
	}
	if b, _ := os.ReadFile(path); !bytes.Equal(b, Source()) {
		t.Fatal("a changed copy was not written again")
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o700 {
		t.Fatalf("the rewritten copy's mode = %v", st.Mode())
	}
}

// fakeLink records each call and answers it from answers, by method and
// path (query left out).
type fakeLink struct {
	mu      sync.Mutex
	calls   []string
	answers map[string]fakeAnswer
}

type fakeAnswer struct {
	code       int
	body       string
	retryAfter string
}

func (f *fakeLink) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI()+" "+string(b))
	a, ok := f.answers[r.Method+" "+r.URL.EscapedPath()]
	f.mu.Unlock()
	if !ok {
		a = fakeAnswer{code: http.StatusNotFound, body: `{"error":"not_declared"}`}
	}
	if a.retryAfter != "" {
		rw.Header().Set("Retry-After", a.retryAfter)
	}
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(a.code)
	_, _ = io.WriteString(rw, a.body)
}

func (f *fakeLink) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type run struct {
	code           int
	stdout, stderr string
}

// loomlink runs the embedded command with python3 under env (the link
// address and nothing else of the test's own environment but PATH).
func loomlink(t *testing.T, env []string, stdin string, args ...string) run {
	t.Helper()
	py := requirePython(t)
	script := filepath.Join(t.TempDir(), Command)
	if err := os.WriteFile(script, Source(), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- the test's own python3 and loomlink copy
	cmd := exec.Command(py, append([]string{script}, args...)...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return run{code: code, stdout: out.String(), stderr: errb.String()}
}

// Each command makes the call the link takes, under the address's secret
// path, and prints the answer; read --ack commits the cursor it answered.
// No proxy is asked, whatever the environment names.
func TestLoomlink_EachCommandMakesItsCall(t *testing.T) {
	f := &fakeLink{answers: map[string]fakeAnswer{
		"POST /s3cret/publish/progress": {code: 202, body: `{"id":"m1"}`},
		"GET /s3cret/read/control":      {code: 200, body: `{"messages":[{"id":"m2","payload":{"stop":true}}],"cursor":"c2"}`},
		"POST /s3cret/ack/control":      {code: 200, body: `{"cursor":"c2"}`},
		"GET /s3cret/channels":          {code: 200, body: `{"channels":{}}`},
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	env := []string{"LOOMCYCLE_LINK_URL=" + srv.URL + "/s3cret", "http_proxy=http://127.0.0.1:9", "HTTP_PROXY=http://127.0.0.1:9", "no_proxy="}
	for _, c := range []struct {
		args  []string
		stdin string
		out   string
	}{
		{[]string{"publish", "progress", `{"pct":40}`}, "", `{"id":"m1"}`},
		{[]string{"publish", "progress"}, `{"pct":41}`, `{"id":"m1"}`},
		{[]string{"read", "control", "--wait", "30", "--limit", "2", "--ack"}, "", `"cursor":"c2"`},
		{[]string{"ack", "control", "c2"}, "", `{"cursor":"c2"}`},
		{[]string{"channels"}, "", `{"channels":{}}`},
	} {
		r := loomlink(t, env, c.stdin, c.args...)
		if r.code != 0 || !strings.Contains(r.stdout, c.out) {
			t.Errorf("loomlink %v = %d %q %q, want 0 and %q", c.args, r.code, r.stdout, r.stderr, c.out)
		}
	}
	want := []string{
		`POST /s3cret/publish/progress {"pct":40}`,
		`POST /s3cret/publish/progress {"pct":41}`,
		`GET /s3cret/read/control?wait_s=30&limit=2 `,
		`POST /s3cret/ack/control {"cursor": "c2"}`,
		`POST /s3cret/ack/control {"cursor": "c2"}`,
		`GET /s3cret/channels `,
	}
	if got := f.took(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A refusal exits 1 with the runtime's answer and its Retry-After on
// stderr; nothing is acked after a read that answered nothing.
func TestLoomlink_ARefusalExitsOneWithTheAnswer(t *testing.T) {
	f := &fakeLink{answers: map[string]fakeAnswer{
		"POST /s/publish/done": {code: 429, body: `{"error":"rate_limited"}`, retryAfter: "7"},
		"GET /s/read/control":  {code: 200, body: `{"messages":[],"cursor":"c0"}`},
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	env := []string{"LOOMCYCLE_LINK_URL=" + srv.URL + "/s/"}
	r := loomlink(t, env, "", "publish", "done", `{}`)
	if r.code != 1 || !strings.Contains(r.stderr, "429") || !strings.Contains(r.stderr, "rate_limited") || !strings.Contains(r.stderr, "Retry-After: 7") || r.stdout != "" {
		t.Errorf("a refused publish = %+v", r)
	}
	if r := loomlink(t, env, "", "read", "control", "--ack"); r.code != 0 {
		t.Errorf("an empty read = %+v", r)
	}
	for _, c := range f.took() {
		if strings.HasPrefix(c, "POST /s/ack/") {
			t.Errorf("an empty read was acked: %q", c)
		}
	}
}

// A channel name is one path segment: a slash in it cannot reach another
// call.
func TestLoomlink_AChannelIsOnePathSegment(t *testing.T) {
	f := &fakeLink{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	_ = loomlink(t, []string{"LOOMCYCLE_LINK_URL=" + srv.URL + "/s"}, "", "publish", "../channels", `{}`)
	got := f.took()
	if len(got) != 1 || !strings.HasPrefix(got[0], "POST /s/publish/..%2Fchannels ") {
		t.Fatalf("calls = %q, want the name as one escaped segment", got)
	}
}

// Without the address, with a bad usage, or with an address nothing
// answers, loomlink says so and exits 2 or 3, calling nothing.
func TestLoomlink_UsageAndUnreachable(t *testing.T) {
	if r := loomlink(t, nil, "", "channels"); r.code != 2 || !strings.Contains(r.stderr, "LOOMCYCLE_LINK_URL is not set") {
		t.Errorf("no address = %+v", r)
	}
	env := []string{"LOOMCYCLE_LINK_URL=http://127.0.0.1:1/s"}
	for _, args := range [][]string{{"publish"}, {"read", "c", "--wait", "x"}, {"read", "c", "--bogus"}, {"ack", "c"}, {"frob"}} {
		if r := loomlink(t, env, "", args...); r.code != 2 {
			t.Errorf("loomlink %v = %+v, want 2", args, r)
		}
	}
	if r := loomlink(t, env, "", "channels"); r.code != 3 || !strings.Contains(r.stderr, "could not be reached") {
		t.Errorf("an unreachable address = %+v", r)
	}
}

// The answer a read prints is JSON a script can parse.
func TestLoomlink_ReadPrintsJSON(t *testing.T) {
	f := &fakeLink{answers: map[string]fakeAnswer{"GET /s/read/control": {code: 200, body: `{"messages":[{"id":"m","payload":{"stop":true}}],"cursor":"c"}`}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	r := loomlink(t, []string{"LOOMCYCLE_LINK_URL=" + srv.URL + "/s"}, "", "read", "control")
	var ans struct {
		Messages []struct {
			Payload map[string]bool `json:"payload"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &ans); err != nil || len(ans.Messages) != 1 || !ans.Messages[0].Payload["stop"] {
		t.Fatalf("read printed %q (%v)", r.stdout, err)
	}
}
