package http

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// TestVolumeDef_AMemberCannotRemoveAColleaguesVolume (review finding B-3):
// over the real route, a member neither purges, deletes nor changes a volume
// another member or an operator created, and its files stay. Its own is its
// own to purge.
func TestVolumeDef_AMemberCannotRemoveAColleaguesVolume(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
		Volumes: map[string]config.Volume{"pool": {Path: root, Mode: "rw", DynamicRoot: true}}}
	cfg.Env.AuthToken = "test-token"
	cfg.Env.OperatorTokenPepper = testTokenPepper
	srv := New(cfg, &stubResolver{}, []tools.Tool{&builtin.VolumeDef{Store: st, Cfg: cfg}}, concurrency.New(1, 1, time.Second), st)
	member := []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}
	seedToken(t, st, "lct_op", "acme", "ops", []string{auth.ScopeTenant}, time.Time{})
	seedToken(t, st, "lct_dev", "acme", "dev", member, time.Time{})
	seedToken(t, st, "lct_carol", "acme", "carol", member, time.Time{})
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)
	call := func(token, body string) (bool, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/_volumedef", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode == http.StatusOK, string(raw)
	}
	for token, by := range map[string]string{"lct_op": "an operator", "lct_carol": "another member"} {
		name := "of-" + strings.TrimPrefix(token, "lct_")
		if ok, raw := call(token, `{"op":"create","name":"`+name+`"}`); !ok {
			t.Fatalf("create: %s", raw)
		}
		file := filepath.Join(root, "acme", name, "notes.txt")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, op := range []string{`"purge"`, `"delete"`, `"create","mode":"ro"`} {
			if ok, raw := call("lct_dev", `{"name":"`+name+`","op":`+op+`}`); ok || !strings.Contains(raw, "created by "+by) {
				t.Errorf("a member's %s of a volume of %s: %s", op, by, raw)
			}
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("a refused purge touched the files: %v", err)
		}
		if ok, raw := call("lct_dev", `{"op":"get","name":"`+name+`"}`); !ok || !strings.Contains(raw, `"rw"`) || strings.Contains(raw, "creator") {
			t.Errorf("a member's get: %s", raw)
		}
		if ok, raw := call(token, `{"op":"purge","name":"`+name+`"}`); !ok || !strings.Contains(raw, `"files_removed":true`) {
			t.Errorf("the creator's purge: %s", raw)
		}
	}
}
