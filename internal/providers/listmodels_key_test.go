package providers_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/anthropic"
	"github.com/denn-gubsky/loomcycle/internal/providers/gemini"
	"github.com/denn-gubsky/loomcycle/internal/providers/ollama"
	"github.com/denn-gubsky/loomcycle/internal/providers/openai"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// A model list read for a caller is read with the key its calls would use:
// another key can see other models, and a caller kept off the operator's key
// must not spend it here. The background probe names no caller.
func TestListModels_ReadsWithTheCallersKey(t *testing.T) {
	for name, tc := range map[string]struct {
		header, prefix string
		driver         func(url string) providers.Provider
	}{
		"anthropic": {"x-api-key", "", func(u string) providers.Provider {
			return anthropic.New("host", u, streamhttp.Options{}, http.DefaultClient)
		}},
		"openai": {"Authorization", "Bearer ", func(u string) providers.Provider {
			return openai.New("host", u, streamhttp.Options{}, http.DefaultClient)
		}},
		"gemini": {"x-goog-api-key", "", func(u string) providers.Provider {
			return gemini.New("host", u, streamhttp.Options{}, http.DefaultClient)
		}},
		"ollama": {"Authorization", "Bearer ", func(u string) providers.Provider {
			return ollama.New("ollama", "host", u, streamhttp.Options{}, http.DefaultClient)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			var sent string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent = r.Header.Get(tc.header)
				_, _ = w.Write([]byte(`{"data":[],"models":[]}`))
			}))
			defer srv.Close()
			p := tc.driver(srv.URL)
			held := true
			ctx := providers.WithCredentialResolver(context.Background(), func(context.Context, string) (providers.CredentialResolution, bool, error) {
				return providers.CredentialResolution{Value: "mine", Scope: "tenant"}, held, nil
			})
			for _, step := range []struct {
				what string
				ctx  context.Context
				held bool
				want string
			}{{"a caller with a key", ctx, true, "mine"}, {"a caller without", ctx, false, "host"}, {"the probe", context.Background(), true, "host"}} {
				held = step.held
				if _, err := p.ListModels(step.ctx); err != nil || sent != tc.prefix+step.want {
					t.Errorf("%s: sent %q, %v; want %q", step.what, sent, err, tc.prefix+step.want)
				}
			}
			sent, held = "", false
			if _, err := p.ListModels(providers.WithOperatorKeyAllowed(ctx, false)); !errors.Is(err, providers.ErrOperatorKeyForbidden) || sent != "" {
				t.Errorf("a caller kept off the operator's key: %v, sent %q", err, sent)
			}
		})
	}
}

type signingAuth struct{ listed int }

func (*signingAuth) Apply(context.Context, *http.Request, []byte, func(*http.Request, string)) error {
	return nil
}
func (*signingAuth) Invalidate()                         {}
func (*signingAuth) Classify(int, []byte) (bool, string) { return false, "" }
func (a *signingAuth) ListModels(context.Context) ([]string, error) {
	a.listed++
	return []string{"m"}, nil
}

// A provider that signs its listing with the operator's cloud credentials lists
// for the operator only.
func TestListModels_ASignedListingIsTheOperatorsOnly(t *testing.T) {
	auth := &signingAuth{}
	for _, name := range []string{"openai", "anthropic"} {
		p, err := providers.NewDriver(name, providers.DriverOptions{ID: name, BaseURL: "http://unused", KeyEnvName: "CLOUD_API_KEY", RequestAuth: auth})
		if err != nil {
			t.Fatal(err)
		}
		auth.listed = 0
		own := providers.WithCredentialResolver(context.Background(), func(context.Context, string) (providers.CredentialResolution, bool, error) {
			return providers.CredentialResolution{Value: "mine", Scope: "tenant"}, true, nil
		})
		if _, err := p.ListModels(own); err == nil {
			t.Errorf("%s: a caller with its own key listed on the operator's credentials", name)
		}
		if _, err := p.ListModels(providers.WithOperatorKeyAllowed(context.Background(), false)); !errors.Is(err, providers.ErrOperatorKeyForbidden) {
			t.Errorf("%s: a caller kept off the operator's key: %v", name, err)
		}
		if auth.listed != 0 {
			t.Errorf("%s: the operator's credentials signed %d listing(s)", name, auth.listed)
		}
		if got, err := p.ListModels(context.Background()); err != nil || len(got) != 1 {
			t.Errorf("%s: the probe: %v, %v", name, got, err)
		}
	}
}
