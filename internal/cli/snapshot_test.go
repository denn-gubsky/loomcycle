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

func TestRunSnapshot_HappyPath(t *testing.T) {
	var body []byte
	srv := stubServer(t, "POST", "/v1/_snapshots", 201,
		`{"id":"snap_123","created_at":"2026-05-18T00:00:00Z","schema_version":1,"byte_size":1024,"label":"before-backup"}`,
		&body)
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rc := RunSnapshot([]string{"--target", srv.URL, "--description", "before-backup"}, &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("rc = %d, stderr = %q", rc, stderr.String())
	}
	if !strings.Contains(stdout.String(), "id=snap_123") {
		t.Errorf("stdout = %q, expected id=snap_123", stdout.String())
	}
	if !strings.Contains(string(body), `"label":"before-backup"`) {
		t.Errorf("request body = %q, expected label", body)
	}
}

func TestRunSnapshot_IncludeHistorySendsSince(t *testing.T) {
	var body []byte
	srv := stubServer(t, "POST", "/v1/_snapshots", 201, `{"id":"x","schema_version":1,"byte_size":1}`, &body)
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rc := RunSnapshot([]string{
		"--target", srv.URL,
		"--include-history",
		"--since", "2026-05-01T00:00:00Z",
	}, &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("rc = %d", rc)
	}
	if !strings.Contains(string(body), `"include_history":true`) ||
		!strings.Contains(string(body), `"include_history_since":"2026-05-01T00:00:00Z"`) {
		t.Errorf("body = %q missing include_history fields", body)
	}
}

func TestRunSnapshotsList_FormatsRows(t *testing.T) {
	srv := stubServer(t, "GET", "/v1/_snapshots", 200, `{"entries":[
		{"id":"snap_a","created_at":"2026-05-18T00:00:00Z","schema_version":1,"byte_size":100,"label":"l1"},
		{"id":"snap_b","created_at":"2026-05-18T01:00:00Z","schema_version":1,"byte_size":200,"label":""}
	]}`, nil)
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rc := RunSnapshotsList([]string{"--target", srv.URL}, &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("rc = %d, stderr = %q", rc, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "snap_a") || !strings.Contains(out, "snap_b") {
		t.Errorf("stdout = %q missing snapshot ids", out)
	}
	// Tab-separated, one per line.
	if strings.Count(out, "\n") != 2 {
		t.Errorf("expected 2 lines, got %d (out = %q)", strings.Count(out, "\n"), out)
	}
}

func TestRunSnapshotsList_AppendsQueryParams(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"entries":[]}`)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rc := RunSnapshotsList([]string{"--target", srv.URL, "--limit", "5", "--label-contains", "before backup"}, &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("rc = %d", rc)
	}
	// url.QueryEscape encodes space as '+' (HTML form-encoding) —
	// servers using net/url's Query().Get() decode both '+' and
	// '%20' as space.
	if !strings.Contains(gotQuery, "limit=5") || !strings.Contains(gotQuery, "label_contains=before+backup") {
		t.Errorf("query = %q", gotQuery)
	}
}

func TestRunSnapshotsExport_WritesToFile(t *testing.T) {
	envelope := `{"schema_version":1,"sections":{}}`
	srv := stubServer(t, "GET", "/v1/_snapshots/snap_x/export", 200, envelope, nil)
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "snap.json")
	var stdout, stderr bytes.Buffer
	rc := RunSnapshotsExport([]string{"--target", srv.URL, "--out", out, "snap_x"}, &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("rc = %d, stderr = %q", rc, stderr.String())
	}
	data, _ := os.ReadFile(out)
	if string(data) != envelope {
		t.Errorf("file = %q, want %q", string(data), envelope)
	}
}

// TestRunSnapshotsExport_FileIsOwnerOnly: an export holds run transcripts and
// the runtime's stored state, so the file it writes is readable by its owner
// only, whatever the umask.
func TestRunSnapshotsExport_FileIsOwnerOnly(t *testing.T) {
	srv := stubServer(t, "GET", "/v1/_snapshots/snap_x/export", 200, `{"schema_version":1,"sections":{}}`, nil)
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "snap.json")
	var stdout, stderr bytes.Buffer
	if rc := RunSnapshotsExport([]string{"--target", srv.URL, "--out", out, "snap_x"}, &stdout, &stderr); rc != 0 {
		t.Fatalf("rc = %d, stderr = %q", rc, stderr.String())
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("export file mode = %o, want 600", perm)
	}
}

func TestRunSnapshotsExport_WritesToStdout(t *testing.T) {
	envelope := `{"schema_version":1,"sections":{}}`
	srv := stubServer(t, "GET", "/v1/_snapshots/snap_x/export", 200, envelope, nil)
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rc := RunSnapshotsExport([]string{"--target", srv.URL, "snap_x"}, &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("rc = %d", rc)
	}
	if stdout.String() != envelope {
		t.Errorf("stdout = %q, want envelope", stdout.String())
	}
}

func TestRunSnapshotsExport_MissingIDReturnsUserError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rc := RunSnapshotsExport([]string{"--target", "http://nowhere"}, &stdout, &stderr)
	if rc != 2 {
		t.Errorf("rc = %d, want 2 (missing positional arg)", rc)
	}
}

func TestRunSnapshotsDelete_HappyPath(t *testing.T) {
	srv := stubServer(t, "DELETE", "/v1/_snapshots/snap_x", 204, "", nil)
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rc := RunSnapshotsDelete([]string{"--target", srv.URL, "snap_x"}, &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("rc = %d, stderr = %q", rc, stderr.String())
	}
	if !strings.Contains(stdout.String(), "deleted id=snap_x") {
		t.Errorf("stdout = %q", stdout.String())
	}
}

func TestRunRestore_ReadsFileAndSendsInline(t *testing.T) {
	envelope := `{"schema_version":1,"sections":{}}`
	path := filepath.Join(t.TempDir(), "snap.json")
	_ = os.WriteFile(path, []byte(envelope), 0o644)

	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"memory_restored":3,"paused_runs_restored":1}`)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rc := RunRestore([]string{"--target", srv.URL, path}, &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("rc = %d, stderr = %q", rc, stderr.String())
	}
	if !strings.Contains(string(body), `"json"`) {
		t.Errorf("body = %q, expected {\"json\": ...}", body)
	}
	if !strings.Contains(stdout.String(), "memory=3") || !strings.Contains(stdout.String(), "paused_runs=1") {
		t.Errorf("stdout = %q", stdout.String())
	}
}

func TestRunRestore_PrintsEveryCounterFromTheRestoredMap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")
	_ = os.WriteFile(path, []byte(`{"schema_version":1,"sections":{}}`), 0o644)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"memory_restored":3,"restored":{"memory":3,"hook_defs":2,"mcp_server_defs_activated":1,"code_defs":9}}`)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	if rc := RunRestore([]string{"--target", srv.URL, path}, &stdout, &stderr); rc != 0 {
		t.Fatalf("rc = %d, stderr = %q", rc, stderr.String())
	}
	if got, want := stdout.String(), "restored hook_defs=2 mcp_server_defs_activated=1 memory=3\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

// A refused or credential-disabled count under the "restored" label reads as a
// success. It gets its own line, only when one is above zero. The exit code
// stays 0 for those, and is 3 when something was skipped or failed.
func TestRunRestore_PrintsRefusedCountsSeparately(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")
	_ = os.WriteFile(path, []byte(`{"schema_version":1,"sections":{}}`), 0o644)
	cases := []struct {
		name, body, want string
		rc               int
		stderr           string
	}{
		{
			name: "held back",
			body: `{"restored":{"memory":3,"mcp_server_defs":1,"mcp_server_defs_refused":2,"active_pointers_refused":1,"hook_defs_refused":0,"defs_disabled_for_credentials":1}}`,
			want: "restored mcp_server_defs=1 memory=3\n" +
				"not restored active_pointers_refused=1 defs_disabled_for_credentials=1 mcp_server_defs_refused=2\n",
		},
		{
			name: "a SQL Memory scope left as it was",
			body: `{"restored":{"memory":3,"sqlmem_scopes":1,"sqlmem_scopes_skipped":1,"workspaces_skipped":0},"sqlmem_skipped":[{"tenant":"t","scope":"user","scope_id":"u","reason":"rows_in_the_way","tables":[{"name":"chunks","reason":"has_rows"},{"name":"x\nrestored \u001b[2K","reason":"has_rows"}]}]}`,
			want: "restored memory=3 sqlmem_scopes=1\n" +
				"not restored sqlmem_scopes_skipped=1\n" +
				`not restored sqlmem scope t/user/u: rows_in_the_way: "chunks" (has_rows), "x\nrestored \x1b[2K" (has_rows)` + "\n",
			rc:     3,
			stderr: "loomcycle: the restore left something out: sqlmem_scopes_skipped=1\n",
		},
		{
			name: "a SQL Memory scope that failed",
			body: `{"restored":{"memory":3,"sqlmem_scopes_failed":1},"sqlmem_skipped":[{"tenant":"t","scope":"user","scope_id":"u","reason":"partly_written","tables":[]}],"warnings":["bad\nwarning: forged"]}`,
			want: "restored memory=3\n" +
				"not restored sqlmem_scopes_failed=1\n" +
				"not restored sqlmem scope t/user/u: partly_written\n",
			rc:     3,
			stderr: `warning: bad\nwarning: forged` + "\nloomcycle: the restore left something out: sqlmem_scopes_failed=1\n",
		},
		{
			name:   "a section this server does not know",
			body:   `{"restored":{"memory":3,"sections_skipped":1}}`,
			want:   "restored memory=3\nnot restored sections_skipped=1\n",
			rc:     3,
			stderr: "loomcycle: the restore left something out: sections_skipped=1\n",
		},
		{
			name: "nothing held back",
			body: `{"restored":{"memory":3,"mcp_server_defs_refused":0,"defs_disabled_for_credentials":0}}`,
			want: "restored memory=3\n",
		},
		{
			name: "a second restore finds its workspaces there",
			body: `{"restored":{"memory":0,"workspaces_skipped":2}}`,
			want: "restored memory=0\nnot restored workspaces_skipped=2\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			var stdout, stderr bytes.Buffer
			if rc := RunRestore([]string{"--target", srv.URL, path}, &stdout, &stderr); rc != tc.rc || stderr.String() != tc.stderr {
				t.Errorf("rc = %d, stderr = %q; want %d, %q", rc, stderr.String(), tc.rc, tc.stderr)
			}
			if got := stdout.String(); got != tc.want {
				t.Errorf("stdout = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunSnapshot_PrintsCaptureWarnings(t *testing.T) {
	srv := stubServer(t, "POST", "/v1/_snapshots", 201,
		`{"id":"snap_w","created_at":"2026-09-29T00:00:00Z","schema_version":1,"byte_size":10,"warnings":["mcp_server_defs x: headers.Authorization holds a literal value"]}`,
		nil)
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	if rc := RunSnapshot([]string{"--target", srv.URL}, &stdout, &stderr); rc != 0 {
		t.Fatalf("rc = %d, stderr = %q", rc, stderr.String())
	}
	if !strings.Contains(stderr.String(), "warning: mcp_server_defs x: headers.Authorization") {
		t.Errorf("stderr = %q, want the capture warning", stderr.String())
	}
}

func TestRunRestore_MissingFileReturnsUserError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rc := RunRestore([]string{"--target", "http://nowhere"}, &stdout, &stderr)
	if rc != 2 {
		t.Errorf("rc = %d, want 2 (missing positional arg)", rc)
	}
}

func TestRunRestore_BadFilePathReturnsUserError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rc := RunRestore([]string{"--target", "http://nowhere", "/no/such/file.json"}, &stdout, &stderr)
	if rc != 2 {
		t.Errorf("rc = %d, want 2 (file read error)", rc)
	}
}
