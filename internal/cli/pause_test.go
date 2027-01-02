package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubServer returns a httptest.Server that lets the test assert on
// the incoming request and reply with a canned body. Used by each
// subcommand test below.
func stubServer(t *testing.T, expectMethod, expectPath string, status int, respBody string, captureBody *[]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != expectMethod {
			t.Errorf("method = %q, want %q", r.Method, expectMethod)
		}
		if r.URL.Path != expectPath {
			t.Errorf("path = %q, want %q", r.URL.Path, expectPath)
		}
		if captureBody != nil {
			b, _ := io.ReadAll(r.Body)
			*captureBody = b
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, respBody)
	}))
}

// The one-request commands: what each sends, what it prints, and its exit
// code. 0 is done, 2 a request the server calls wrong, and 1 a right request
// it cannot serve now. A 409 is 1 too: pausing a paused runtime is no bad
// invocation, and a script under set -e around an idempotent pause would bail
// on 2.
func TestAdminCommands_RequestOutputAndExitCode(t *testing.T) {
	file := filepath.Join(t.TempDir(), "snap.json")
	type command func([]string, io.Writer, io.Writer) int
	for _, tc := range []struct {
		name   string
		run    command
		args   []string
		want   string // the request
		body   []string
		status int
		reply  string
		rc     int
		prints []string // on stdout, or on stderr when rc is not 0
		warns  string   // on stderr
	}{
		{name: "pause", run: RunPause, args: []string{"--timeout-ms", "5000"}, want: "POST /v1/_pause", body: []string{`{"timeout_ms":5000}`},
			status: 200, reply: `{"state":"paused","duration_ms":123,"force_cancelled_count":0,"paused_runs_count":2}`,
			prints: []string{"state=paused", "duration_ms=123", "paused_runs=2"}},
		// Not {"timeout_ms":0}: the server then uses its configured default.
		{name: "pause with no timeout sends no body", run: RunPause, want: "POST /v1/_pause", status: 200, reply: `{"state":"paused"}`, prints: []string{"state=paused"}},
		{name: "pause when already pausing", run: RunPause, want: "POST /v1/_pause", status: 409,
			reply: `{"error":"already_pausing","message":"runtime is already pausing or paused"}`, rc: 1, prints: []string{"already_pausing", "already pausing or paused"}},
		{name: "pause not configured", run: RunPause, want: "POST /v1/_pause", status: 503, reply: `{"error":"pause_not_configured"}`, rc: 1, prints: []string{"pause_not_configured"}},
		{name: "pause with a refused token", run: RunPause, want: "POST /v1/_pause", status: 403, reply: `{"error":"insufficient_scope"}`, rc: 2, prints: []string{"insufficient_scope"}},
		{name: "resume", run: RunResume, want: "POST /v1/_resume", status: 200, reply: `{"state":"running","resumed_runs_count":3}`, prints: []string{"state=running", "resumed_runs=3"}},
		{name: "resume when not paused", run: RunResume, want: "POST /v1/_resume", status: 409, reply: `{"error":"not_paused"}`, rc: 1, prints: []string{"not_paused"}},
		{name: "state", run: RunState, want: "GET /v1/_state", status: 200, reply: `{"state":"paused","paused_runs_count":5}`, prints: []string{"state=paused", "paused_runs=5"}},
		{name: "snapshot", run: RunSnapshot, args: []string{"--description", "before-backup"}, want: "POST /v1/_snapshots", body: []string{`"label":"before-backup"`},
			status: 201, reply: `{"id":"snap_123","created_at":"2026-05-18T00:00:00Z","schema_version":1,"byte_size":1024,"label":"before-backup"}`,
			prints: []string{"id=snap_123", "byte_size=1024", `label="before-backup"`}},
		{name: "snapshot with history", run: RunSnapshot, args: []string{"--include-history", "--since", "2026-05-01T00:00:00Z"}, want: "POST /v1/_snapshots",
			body: []string{`"include_history":true`, `"include_history_since":"2026-05-01T00:00:00Z"`}, status: 201, reply: `{"id":"x","schema_version":1,"byte_size":1}`, prints: []string{"id=x"}},
		{name: "snapshot with a capture warning", run: RunSnapshot, want: "POST /v1/_snapshots", body: []string{"{"}, status: 201,
			reply:  `{"id":"snap_w","schema_version":1,"byte_size":10,"warnings":["mcp_server_defs x: headers.Authorization holds a literal value"]}`,
			prints: []string{"id=snap_w"}, warns: "warning: mcp_server_defs x: headers.Authorization"},
		{name: "snapshots export to a file", run: RunSnapshotsExport, args: []string{"--out", file, "snap_x"}, want: "GET /v1/_snapshots/snap_x/export",
			status: 200, reply: `{"schema_version":1,"sections":{}}`, warns: "bytes to " + file},
		{name: "snapshots delete", run: RunSnapshotsDelete, args: []string{"snap_x"}, want: "DELETE /v1/_snapshots/snap_x", status: 204, prints: []string{"deleted id=snap_x"}},
		{name: "health", run: RunHealth, want: "GET /healthz", status: 200, reply: `{"ok":true}`, prints: []string{"200", `{"ok":true}`}},
		{name: "health of a sick server", run: RunHealth, want: "GET /healthz", status: 503, reply: "down for maintenance", rc: 1, prints: []string{"non-OK status: 503"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_AUTH_TOKEN", "s3cret") // the --token default
			var got, auth string
			var body []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, auth = r.Method+" "+r.URL.Path, r.Header.Get("Authorization")
				body, _ = io.ReadAll(r.Body)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer srv.Close()

			var stdout, stderr bytes.Buffer
			if rc := tc.run(append([]string{"--target", srv.URL}, tc.args...), &stdout, &stderr); rc != tc.rc {
				t.Fatalf("rc = %d, want %d; stderr = %q", rc, tc.rc, stderr.String())
			}
			if got != tc.want {
				t.Errorf("request = %q, want %q", got, tc.want)
			}
			if wantAuth := "Bearer s3cret"; auth != wantAuth && !strings.HasSuffix(got, "/healthz") {
				t.Errorf("Authorization = %q, want %q", auth, wantAuth)
			}
			if len(tc.body) == 0 && len(body) != 0 {
				t.Errorf("request body = %q, want none", body)
			}
			for _, want := range tc.body {
				if !strings.Contains(string(body), want) {
					t.Errorf("request body = %q, want it to hold %q", body, want)
				}
			}
			out := stdout.String()
			if tc.rc != 0 {
				out = stderr.String()
			}
			for _, want := range tc.prints {
				if !strings.Contains(out, want) {
					t.Errorf("output = %q, want it to hold %q", out, want)
				}
			}
			if !strings.Contains(stderr.String(), tc.warns) {
				t.Errorf("stderr = %q, want it to hold %q", stderr.String(), tc.warns)
			}
		})
	}
	if data, _ := os.ReadFile(file); string(data) != `{"schema_version":1,"sections":{}}` {
		t.Errorf("exported file = %q, want the server's envelope as sent", data)
	}
}

// --token wins over the environment's.
func TestAdminCommands_TheTokenFlagBeatsTheEnvironment(t *testing.T) {
	t.Setenv("LOOMCYCLE_AUTH_TOKEN", "from-env")
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"state":"paused"}`)
	}))
	defer srv.Close()
	var stdout, stderr bytes.Buffer
	if rc := RunPause([]string{"--target", srv.URL, "--token", "s3cret"}, &stdout, &stderr); rc != 0 || auth != "Bearer s3cret" {
		t.Errorf("rc = %d, Authorization = %q, want 0 and the flag's token", rc, auth)
	}
}

// Nothing listens there: the invocation was right, so 1.
func TestAdminCommands_AnUnreachableServerIsOperational(t *testing.T) {
	type command func([]string, io.Writer, io.Writer) int
	for name, run := range map[string]command{"GET ": RunHealth, "POST ": RunPause} {
		var stdout, stderr bytes.Buffer
		if rc := run([]string{"--target", "http://127.0.0.1:1"}, &stdout, &stderr); rc != 1 || !strings.Contains(stderr.String(), name+"http://127.0.0.1:1/") {
			t.Errorf("rc = %d, stderr = %q; want 1 and the %srequest named", rc, stderr.String(), name)
		}
	}
}
