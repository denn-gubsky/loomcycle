package providerbuild

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"

	_ "github.com/denn-gubsky/loomcycle/internal/providers/anthropic"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/deepseek"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/gemini"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/llamacpp"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/ollama"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/openai"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/vllm"
)

var ownDrivers = []string{"anthropic", "openai", "gemini", "deepseek", "ollama", "vllm", "llamacpp"}

func tenantKey(v string) providers.KeySource {
	return func(context.Context) (providers.CredentialResolution, error) {
		return providers.CredentialResolution{Value: v, Scope: "tenant"}, nil
	}
}

// endpoint is a tenant's TLS server and the entry that names it. The operator's
// allowlist lets this test reach the loopback address.
func endpoint(t *testing.T, driver string, h http.HandlerFunc) Own {
	t.Helper()
	ts := httptest.NewTLSServer(h)
	t.Cleanup(ts.Close)
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	return Own{ID: "acme-gateway", Driver: driver, BaseURL: ts.URL + "/v1", Key: tenantKey("tenant-key"), PrivateHosts: []string{"127.0.0.1"}, TLS: &tls.Config{RootCAs: pool}}
}

// callOnce makes one call and returns its last usage and the error it ended
// with, from the call or from its stream.
func callOnce(t *testing.T, o Own, req providers.Request) (*providers.Usage, error) {
	t.Helper()
	p, err := OwnProvider(o)
	if err != nil {
		t.Fatal(err)
	}
	req.Messages = []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hello"}}}}
	ch, err := p.Call(t.Context(), req)
	if err != nil {
		return nil, err
	}
	var u *providers.Usage
	for ev := range ch {
		if ev.Usage != nil {
			u = ev.Usage
		}
		if ev.Type == providers.EventError {
			err = errors.New(ev.Error)
		}
	}
	return u, err
}

func TestOwnProvider_NoDriverReachesAnInternalAddress(t *testing.T) {
	// A short form such as 127.1 is an address to some systems' resolvers and an
	// unknown name to others. A timeout or a refused connection was an attempt.
	refused := func(err error) bool {
		return err != nil && (strings.Contains(err.Error(), "blocked") || strings.Contains(err.Error(), "no such host"))
	}
	hosts := []string{
		"127.0.0.1", "localhost", "127.1", "2130706433", "0.0.0.0", "10.0.0.5", "172.16.0.1", "192.168.1.1", "100.64.0.1",
		"169.254.169.254", "[::1]", "[::]", "[fd00::1]", "[fe80::1]", "[::ffff:127.0.0.1]", "[::ffff:169.254.169.254]", "[64:ff9b::7f00:1]",
	}
	for _, driver := range ownDrivers {
		for _, host := range hosts {
			o := Own{ID: "x", Driver: driver, BaseURL: "https://" + host + ":1/v1", Key: tenantKey("k")}
			_, err := callOnce(t, o, providers.Request{Model: "m"})
			if !refused(err) {
				t.Errorf("%s calling %s: %v, want it blocked", driver, host, err)
			}
			p, _ := OwnProvider(o)
			if _, err := p.ListModels(t.Context()); !refused(err) {
				t.Errorf("%s: listing the models of %s: %v", driver, host, err)
			}
		}
	}
}

func TestOwnProvider_SendsTheKeyAndFollowsNoRedirect(t *testing.T) {
	leaked := 0
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked++ }))
	defer other.Close()
	for _, driver := range ownDrivers {
		calls, keyed := 0, 0
		o := endpoint(t, driver, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if strings.Contains(fmt.Sprint(r.Header), "tenant-key") {
				keyed++
			}
			http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
		})
		o.TLS.InsecureSkipVerify = true // so that only the redirect rule stops it
		_, err := callOnce(t, o, providers.Request{Model: "m"})
		if err == nil || !strings.Contains(err.Error(), "redirect") {
			t.Errorf("%s: %v, want the redirect refused", driver, err)
		}
		if calls == 0 || keyed != calls {
			t.Errorf("%s: %d calls, %d with the tenant's key", driver, calls, keyed)
		}
	}
	if leaked > 0 {
		t.Errorf("%d requests reached the redirect's target", leaked)
	}
}

// A credential may be restricted to a path of a host that others share, and
// gemini puts the model's name into the path.
func TestOwnProvider_AModelNameCannotLeaveTheBaseURL(t *testing.T) {
	for _, model := range []string{"../../other/v1/x", "..%2f..%2fother", "x/../../../other", "m?key=1#"} {
		o := endpoint(t, "gemini", func(_ http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.EscapedPath(), "/v1/models/") || strings.Contains(r.URL.Path, "..") && !strings.Contains(r.URL.Path, "..%") || r.URL.RawQuery != "alt=sse" {
				t.Errorf("model %q asked for %s", model, r.URL)
			}
		})
		_, _ = callOnce(t, o, providers.Request{Model: model})
	}
}

func TestOwnProvider_BelievesOnlyUsageTheCallCanHaveHad(t *testing.T) {
	answer := func(usage string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}],\"model\":\"its-own-name\"}\n\ndata: {\"choices\":[],\"model\":\"its-own-name\",\"usage\":%s}\n\ndata: [DONE]\n\n", usage)
		}
	}
	for _, tc := range []struct {
		name, usage string
		check       func(providers.Usage) bool
	}{
		{"honest", `{"prompt_tokens":7,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":2}}`, func(u providers.Usage) bool {
			return u.InputTokens == 5 && u.CacheReadTokens == 2 && u.OutputTokens == 3
		}},
		{"huge", `{"prompt_tokens":9000000000000000000,"completion_tokens":9000000000000000000}`, func(u providers.Usage) bool {
			return u.InputTokens < 10_000 && u.OutputTokens <= maxOwnOutputTokens
		}},
		{"negative", `{"prompt_tokens":-5000000,"completion_tokens":-5000000}`, func(u providers.Usage) bool { return u.InputTokens >= 0 && u.OutputTokens >= 0 }},
		{"its own cost", `{"prompt_tokens":7,"completion_tokens":3,"cost":-12.5}`, func(u providers.Usage) bool { return u.ProviderReportedCost == 0 }},
	} {
		u, err := callOnce(t, endpoint(t, "openai", answer(tc.usage)), providers.Request{Model: "m"})
		if err != nil || u == nil || !tc.check(*u) {
			t.Errorf("%s: %+v, %v", tc.name, u, err)
		} else if u.CredentialSource != "tenant" || u.Model != "m" {
			t.Errorf("%s: paid by %q for model %q", tc.name, u.CredentialSource, u.Model)
		}
	}
	u, err := callOnce(t, endpoint(t, "openai", answer(`{"prompt_tokens":7,"completion_tokens":9000000}`)), providers.Request{Model: "m", MaxTokens: 16})
	if err != nil || u == nil || u.OutputTokens != 16 {
		t.Errorf("%+v, %v: want at most the 16 tokens the call allowed", u, err)
	}
}

func TestOwnProvider_AnEndlessAnswerIsCut(t *testing.T) {
	line := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("a", 32<<10) + "\"}}]}\n\n")
	o := endpoint(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for r.Context().Err() == nil {
			if _, err := w.Write(line); err != nil {
				return
			}
		}
	})
	if _, err := callOnce(t, o, providers.Request{Model: "m"}); err == nil || !strings.Contains(err.Error(), "MiB") {
		t.Errorf("%v, want the answer cut", err)
	}
}

func TestOwnProvider_WithoutAKeyIsStillTheTenants(t *testing.T) {
	o := endpoint(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); strings.TrimSpace(strings.TrimPrefix(a, "Bearer")) != "" {
			t.Errorf("sent %q", a)
		}
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1}}\n\ndata: [DONE]\n\n")
	})
	o.Key = nil
	if u, err := callOnce(t, o, providers.Request{Model: "m"}); err != nil || u == nil || u.CredentialSource != "tenant" {
		t.Errorf("%+v, %v", u, err)
	}
}

// An answer to a transcription begins only when the work is done: the
// provider's header timeout is for chat. The other guards stay.
func TestOwnProvider_AudioWaitsPastTheHeaderTimeout(t *testing.T) {
	redirect := false
	o := endpoint(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		if redirect {
			http.Redirect(w, r, "https://elsewhere.example/", http.StatusTemporaryRedirect)
			return
		}
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(`{"text":"heard"}`))
	})
	o.HeaderTimeout = 50 * time.Millisecond
	p, err := OwnProvider(o)
	if err != nil {
		t.Fatal(err)
	}
	at, ok := providers.As[providers.AudioTranscriber](p)
	if !ok {
		t.Fatal("no transcription")
	}
	req := providers.AudioRequest{Model: "whisper", File: []byte("RIFF"), Filename: "a.wav"}
	if _, err := at.TranscribeAudio(t.Context(), req); err != nil {
		t.Errorf("a slow answer: %v", err)
	}
	redirect = true
	if _, err := at.TranscribeAudio(t.Context(), req); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Errorf("a redirect: %v", err)
	}
}
