package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A marker flag sends its marker, and without the flag the field is not sent
// at all: tenant_metrics confines a scrape token to its own tenant's series,
// worker_shared makes a workspace worker serve every tenant.
func TestOperatorTokenCreate_AMarkerIsSentOnlyWithItsFlag(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"def_id":"d"}`))
	}))
	defer ts.Close()
	base := []string{"--target", ts.URL, "--token", "t", "--name", "n", "--tenant", "acme", "--scopes", "metrics:read"}
	markers := map[string]string{"--tenant-metrics": "tenant_metrics", "--worker-shared": "worker_shared"}
	for _, flag := range []string{"", "--tenant-metrics", "--worker-shared"} {
		args := base
		if flag != "" {
			args = append(base[:len(base):len(base)], flag)
		}
		var out, errb bytes.Buffer
		if rc := runOperatorTokenCreate(args, &out, &errb); rc != 0 {
			t.Fatalf("%q: rc=%d stderr=%s", flag, rc, errb.String())
		}
		for f, field := range markers {
			if v, sent := got[field]; sent != (f == flag) || (sent && v != true) {
				t.Errorf("flags %q: %s = %v (sent %v)", flag, field, v, sent)
			}
		}
	}
}
