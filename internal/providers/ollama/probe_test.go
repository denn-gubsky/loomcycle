package ollama

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// fakeTagsServer serves a canned /api/tags response. Ollama doesn't
// require auth, so no header assertions.
func fakeTagsServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			t.Errorf("path = %q, want /api/tags", r.URL.Path)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
}

func TestListModelsAndProbe_ByTheTagsAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   []string
		down   bool
	}{
		{"models pulled", 200, `{"models": [
			{"name": "qwen3:14b", "modified_at": "2026-05-08T09:06:12Z", "size": 9276198565},
			{"name": "kimi-k2.6", "modified_at": "2026-04-30T00:00:00Z", "size": 14000000000}]}`,
			[]string{"qwen3:14b", "kimi-k2.6"}, false},
		// A fresh install: reachable with no candidates, which the resolver
		// tells apart from a provider that is down.
		{"none pulled", 200, `{"models": []}`, nil, false},
		{"stuck or restarting", 500, "ollama: server error", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := fakeTagsServer(t, tc.status, tc.body)
			defer srv.Close()
			d := New("", "", srv.URL, streamhttp.Options{}, nil)
			models, err := d.ListModels(context.Background())
			if !slices.Equal(models, tc.want) || (err != nil) != tc.down {
				t.Errorf("ListModels = %v, %v; want %v, down %v", models, err, tc.want, tc.down)
			}
			if err := d.Probe(context.Background()); (err != nil) != tc.down {
				t.Errorf("Probe = %v, want down %v", err, tc.down)
			}
		})
	}
}
