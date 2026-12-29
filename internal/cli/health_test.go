package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Happy path: server returns 200 + a healthy body → rc=0.
func TestRunHealth_OK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rc := RunHealth([]string{"--target", srv.URL}, &stdout, &stderr)
	if rc != 0 {
		t.Errorf("rc=%d, want 0; stderr=%q", rc, stderr.String())
	}
	if !strings.Contains(stdout.String(), "200") {
		t.Errorf("stdout missing 200: %q", stdout.String())
	}
}

// Server up but returning non-200 → rc=1 (operational failure: the
// runtime/infra is sick, not the operator's invocation).
func TestRunHealth_Non200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down for maintenance", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rc := RunHealth([]string{"--target", srv.URL}, &stdout, &stderr)
	if rc != 1 {
		t.Errorf("rc=%d, want 1 (operational: server reachable but unhealthy)", rc)
	}
	if !strings.Contains(stderr.String(), "non-OK status: 503") {
		t.Errorf("stderr missing diagnostic: %q", stderr.String())
	}
}

// Server unreachable → rc=1 (operational: network failure).
func TestRunHealth_Unreachable(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rc := RunHealth([]string{"--target", "http://127.0.0.1:1", "--timeout", "200ms"}, &stdout, &stderr)
	if rc != 1 {
		t.Errorf("rc=%d, want 1 (operational: connection refused)", rc)
	}
	if !strings.Contains(stderr.String(), "GET ") {
		t.Errorf("stderr missing GET diagnostic: %q", stderr.String())
	}
}

// Default target falls through env → defaults file URL.
func TestDefaultHealthTarget(t *testing.T) {
	t.Setenv("LOOMCYCLE_BASE_URL", "")
	if got := defaultHealthTarget(); got != "http://127.0.0.1:8787" {
		t.Errorf("default fallback: got %q", got)
	}
	t.Setenv("LOOMCYCLE_BASE_URL", "http://other:9000")
	if got := defaultHealthTarget(); got != "http://other:9000" {
		t.Errorf("env override: got %q", got)
	}
}

// Sanity: timeout flag actually takes effect.
func TestRunHealth_TimeoutFlag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rc := RunHealth([]string{"--target", srv.URL, "--timeout", "50ms"}, &stdout, &stderr)
	if rc == 0 {
		t.Errorf("rc=0, want non-zero (timeout should trigger)")
	}
}

// --ready asks /readyz and fails while it says not ready, although /healthz is
// 200; without the flag /healthz is asked, as before.
func TestRunHealth_ReadyFlagAsksReadyz(t *testing.T) {
	var ready atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/readyz" && ready.Load():
			_, _ = w.Write([]byte(`{"status":"ready"}`))
		case r.URL.Path == "/readyz":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"not_ready"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	run := func(extra ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		rc := RunHealth(append([]string{"--target", srv.URL}, extra...), &stdout, &stderr)
		return rc, stdout.String() + stderr.String()
	}
	if rc, out := run("--ready"); rc != 1 || !strings.Contains(out, "/readyz -> 503") {
		t.Errorf("not ready: rc=%d out=%q, want 1 from /readyz", rc, out)
	}
	if rc, out := run(); rc != 0 || !strings.Contains(out, "/healthz -> 200") {
		t.Errorf("without --ready: rc=%d out=%q, want 0 from /healthz", rc, out)
	}
	ready.Store(true)
	if rc, out := run("--ready"); rc != 0 || !strings.Contains(out, "/readyz -> 200") {
		t.Errorf("ready: rc=%d out=%q, want 0 from /readyz", rc, out)
	}
}

// With --ready a 200 alone is not ready: a redirect to a page that answers 200
// is not followed, and a 200 with another body is refused.
func TestRunHealth_ReadyFlagRefusesAnythingButTheReadyAnswer(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"redirect to a login page": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/readyz" {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			_, _ = w.Write([]byte(`{"status":"ready"}`))
		},
		"200 with a page":         func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>sign in</html>")) },
		"200 with another status": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"status":"not_ready"}`)) },
		"200 with an empty body":  func(http.ResponseWriter, *http.Request) {},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(handler)
			defer srv.Close()
			var stdout, stderr bytes.Buffer
			if rc := RunHealth([]string{"--target", srv.URL, "--ready"}, &stdout, &stderr); rc != 1 {
				t.Errorf("rc=%d, want 1; stdout=%q stderr=%q", rc, stdout.String(), stderr.String())
			}
		})
	}
}

func TestRunHealth_ReadyFlagUnreachableFails(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rc := RunHealth([]string{"--target", "http://127.0.0.1:1", "--timeout", "200ms", "--ready"}, &stdout, &stderr)
	if rc != 1 || !strings.Contains(stderr.String(), "/readyz") {
		t.Errorf("rc=%d stderr=%q, want 1 naming /readyz", rc, stderr.String())
	}
}
