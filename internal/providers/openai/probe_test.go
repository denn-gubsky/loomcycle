package openai

import (
	"context"
	"fmt"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// fakeModelsServer serves a canned /models response.
func fakeModelsServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("path = %q, want /models", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", got)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
}

// DeepSeek's driver delegates here; it answers without "created".
func TestListModels_ReturnsTheIDs(t *testing.T) {
	for _, c := range []struct {
		name, body string
		want       []string
	}{
		{"OpenAI", `{"object":"list","data":[{"id":"gpt-5.4-mini","object":"model","created":1700000000},{"id":"gpt-5.5","object":"model","created":1700000002}]}`,
			[]string{"gpt-5.4-mini", "gpt-5.5"}},
		{"DeepSeek", `{"object":"list","data":[{"id":"deepseek-v4-flash","object":"model"},{"id":"deepseek-v4-pro","object":"model"}]}`,
			[]string{"deepseek-v4-flash", "deepseek-v4-pro"}},
	} {
		srv := fakeModelsServer(t, http.StatusOK, c.body)
		got, err := New("test-key", srv.URL, streamhttp.Options{}, nil).ListModels(context.Background())
		srv.Close()
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: ListModels = %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}

func TestProbe_AuthFailure(t *testing.T) {
	srv := fakeModelsServer(t, http.StatusUnauthorized,
		`{"error": {"message": "Incorrect API key", "type": "invalid_request_error"}}`)
	defer srv.Close()

	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	if err := d.Probe(context.Background()); err == nil {
		t.Fatal("Probe should error on 401")
	}
}
