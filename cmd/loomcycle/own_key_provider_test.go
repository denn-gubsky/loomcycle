package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
)

const ownKeyTestEnv = "LOOMCYCLE_TEST_OWN_KEY_PROVIDER"

// Every driver that takes an API key: with none on the server it refuses a run
// that brings none, sending nothing, and sends a run's own.
func TestOwnKeyProvider_EveryKeyedDriverSendsOnlyTheRunsKey(t *testing.T) {
	t.Setenv(ownKeyTestEnv, "")
	for _, driver := range []string{"anthropic", "openai", "gemini", "deepseek", "ollama", "vllm", "llamacpp"} {
		t.Run(driver, func(t *testing.T) {
			var calls, withKey atomic.Int32
			vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				for _, v := range []string{r.Header.Get("Authorization"), r.Header.Get("x-api-key"), r.Header.Get("x-goog-api-key"), r.URL.Query().Get("key")} {
					if v == "sk-own" || v == "Bearer sk-own" {
						withKey.Add(1)
					}
				}
				http.Error(w, "no", http.StatusBadRequest)
			}))
			defer vendor.Close()
			id := "own-" + driver
			if driver == "ollama" {
				id = "ollama" // the hosted provider is the one that takes a key
			}
			cfg := &config.Config{Providers: map[string]config.ProviderConfig{
				id: {Driver: driver, BaseURL: vendor.URL, APIKeyEnv: ownKeyTestEnv},
			}}
			pr, err := newProviderResolver(cfg)
			if err != nil {
				t.Fatal(err)
			}
			p, err := pr.Get(id)
			if err != nil {
				t.Fatalf("not built for tenants with their own key: %v", err)
			}
			req := providers.Request{Model: "m", MaxTokens: 10, Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}}}
			if _, err := p.Call(context.Background(), req); !errors.Is(err, providers.ErrOperatorKeyForbidden) {
				t.Errorf("without a key: err = %v, want a refusal", err)
			}
			if n := calls.Load(); n != 0 {
				t.Fatalf("%d requests were sent without a key", n)
			}
			ctx := providers.WithCredentialResolver(context.Background(), func(_ context.Context, name string) (providers.CredentialResolution, bool, error) {
				return providers.CredentialResolution{Value: "sk-own", Scope: "tenant"}, name == ownKeyTestEnv, nil
			})
			_, _ = p.Call(ctx, req)
			if withKey.Load() == 0 {
				t.Error("the run's own key was not sent")
			}
		})
	}
}

// The first sweep records such a provider as own-key only, one that cannot be
// built does not stop the boot, and AWS authentication is not a stored key.
func TestOwnKeyProvider_ProbeAndProvidersThatCannotServeOne(t *testing.T) {
	t.Setenv(ownKeyTestEnv, "")
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"good":           {Driver: "openai", APIKeyEnv: ownKeyTestEnv},
		"broken":         {Driver: "no-such-driver", APIKeyEnv: ownKeyTestEnv},
		"keyless-driver": {Driver: "mock", APIKeyEnv: ownKeyTestEnv},
	}}
	pr, err := newProviderResolver(cfg)
	if err != nil {
		t.Fatalf("a provider nobody can use stopped the boot: %v", err)
	}
	r := buildResolver(cfg, pr)
	for id, want := range map[string]bool{"good": true, "broken": false, "keyless-driver": false} {
		if got := r.OwnKeyOnly(id); got != want {
			t.Errorf("%s: own-key only = %v, want %v", id, got, want)
		}
		if !r.Snapshot()[id].Excluded {
			t.Errorf("%s: not excluded for the operator", id)
		}
		if _, err := pr.Get(id); (err == nil) != want {
			t.Errorf("%s: Get err = %v, want built = %v", id, err, want)
		}
	}
	if ownKeyOnly("bedrock", config.ProviderConfig{Driver: "anthropic", APIKeyEnv: ownKeyTestEnv, Auth: &config.ProviderAuth{}}, cfg) {
		t.Error("a provider with an auth block does not lack a key")
	}
}
