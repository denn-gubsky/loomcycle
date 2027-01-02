package builtin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// uaServer records the User-Agent of every request it answers.
func uaServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("User-Agent"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

func wantOnlyUA(t *testing.T, got []string, want string) {
	t.Helper()
	if len(got) == 0 {
		t.Fatal("the server saw no request")
	}
	for i, ua := range got {
		if ua != want {
			t.Errorf("request %d User-Agent = %q, want %q", i, ua, want)
		}
	}
}

// Many sites refuse Go's own "Go-http-client/1.1", so every call names
// loomcycle, or what its caller asked for.
func TestHTTP_UserAgentSent(t *testing.T) {
	const configured = "loomcycle/v9.9.9 (+test)"
	for _, tc := range []struct{ rule, configured, header, want string }{
		{"the configured one", configured, "", configured},
		// A construction site that forgot UserAgent.
		{"the version-less default when none is configured", "", "", config.DefaultToolUserAgent("")},
		{"the caller's", configured, "User-Agent", "caller-agent/1"},
		{"the caller's, header in lower case", configured, "user-agent", "caller-agent/1"},
		{"the caller's, header in upper case", configured, "USER-AGENT", "caller-agent/1"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			srv, seen := uaServer(t)
			h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true, UserAgent: tc.configured}
			in := map[string]any{"method": "GET", "url": srv.URL}
			if tc.header != "" {
				in["headers"] = map[string]string{tc.header: "caller-agent/1"}
			}
			if res := execDef(t, h, context.Background(), string(mustMarshal(t, in))); res.IsError {
				t.Fatalf("GET: %s", res.Text)
			}
			wantOnlyUA(t, seen(), tc.want)
		})
	}
}

// WebFetch has no header argument: it always sends the backend's User-Agent.
func TestWebFetch_SendsTheBackendUserAgent(t *testing.T) {
	srv, seen := uaServer(t)
	f := &WebFetch{HTTP: &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true, UserAgent: "operator-override/2"}}
	body, _ := json.Marshal(map[string]string{"url": srv.URL})
	if res, err := f.Execute(context.Background(), body); err != nil || res.IsError {
		t.Fatalf("Execute: %v %q", err, res.Text)
	}
	wantOnlyUA(t, seen(), "operator-override/2")
}

// File op=download goes out on the same backend and carries its User-Agent.
func TestFileDownload_SendsTheBackendUserAgent(t *testing.T) {
	srv, seen := uaServer(t)
	tf := newTransferFile(&HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true, UserAgent: "loomcycle/v9.9.9"})
	_, ctx, _ := transferRun(t, inbox.Service{})
	if _, res := tf.exec(t, ctx, map[string]any{"op": "download", "url": srv.URL + "/a.txt"}); res.IsError {
		t.Fatalf("download: %q", res.Text)
	}
	wantOnlyUA(t, seen(), "loomcycle/v9.9.9")
}
