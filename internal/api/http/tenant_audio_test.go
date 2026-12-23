package http

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/transcribe"
)

func speakAs(srv *Server, tenant, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r := newLocalRequest("POST", "/v1/audio/speech", strings.NewReader(body))
	srv.handleAudioSpeech(rec, r.WithContext(auth.WithPrincipal(r.Context(), auth.Principal{TenantID: tenant, Subject: "u1", Scopes: []string{auth.ScopeTenant}})))
	return rec
}

func TestTenantAudio_SpeechUsesTheTenantsModel(t *testing.T) {
	prov := &speakingProvider{}
	srv, _ := audioServer(t, prov, &hearingEngine{})
	cfg := srv.cfg()
	cfg.Providers = map[string]config.ProviderConfig{"speaches": {Driver: "openai"}, "whisper-local": {Driver: "openai"}}
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"models":{"en-voice":{"provider":"speaches","model":"acme-voice","kind":"synthesizer"}}}`)
	for _, body := range []string{`{"input":"Hello."}`, `{"input":"Hello.","model":"en-voice"}`} {
		for _, tenant := range []string{"acme", "beta"} {
			if rec := speakAs(srv, tenant, body); rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", tenant, rec.Code, rec.Body)
			}
		}
	}
	var got []string
	for _, r := range prov.sent {
		got = append(got, r.Model)
	}
	if want := "acme-voice kokoro acme-voice kokoro"; strings.Join(got, " ") != want {
		t.Errorf("models %v, want %s", got, want)
	}
	// Broken by the operator afterwards: refused, and not sent to the
	// operator's model. The caller is not told the provider.
	cfg.Providers["speaches"] = config.ProviderConfig{Driver: "anthropic"}
	setModels(t, srv, store.ModelConfigTenant, "beta", `{"defaults":{"provider":"whisper-local","model":"m"}}`)
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"defaults":{"provider":"whisper-local","model":"m"}}`)
	rec := speakAs(srv, "acme", `{"input":"Hello."}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_model_config") || strings.Contains(rec.Body.String(), "speaches") || prov.requests() != 4 {
		t.Errorf("broken: %d %s, %d requests", rec.Code, rec.Body, prov.requests())
	}
}

func TestTenantAudio_TranscriptionGoesToTheTenantsProvider(t *testing.T) {
	srv, _, _ := ownProviderServer(t, map[string]string{"acme": "acme-key"})
	var models []string
	own := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer acme-key" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		models = append(models, r.FormValue("model"))
		_, _ = io.WriteString(w, `{"text":"heard","usage":{"type":"tokens","input_tokens":900000000,"output_tokens":900000000}}`)
	}))
	t.Cleanup(own.Close)
	cfg := srv.cfg()
	cfg.Models["ears"] = config.ModelRef{Model: "op-ears", Kind: config.ModelKindTranscriber} // on transcription.stt.provider
	cfg.Transcription.STT = &config.STTConfig{Engine: config.STTEngineOpenAIAudio, Provider: "primary", Model: "ears"}
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"providers":{"gateway":{"driver":"openai","base_url":"`+own.URL+`/v1","credential":"LLM_KEY"}},
		"models":{"ears":{"provider":"gateway","model":"acme-ears","kind":"transcriber"}}}`)
	stt, err := srv.FileSTT()
	if err != nil {
		t.Fatal(err)
	}
	as := func(tenant string) context.Context {
		return tools.WithRunIdentity(t.Context(), tools.RunIdentityValue{TenantID: tenant})
	}
	plan, err := stt.Engine.Plan(as("acme"))
	if err != nil || plan.Provider != "gateway" || plan.Model != "acme-ears" {
		t.Fatalf("plan %+v: %v", plan, err)
	}
	if p, m, err := srv.ResolveSTTModel(as("beta")); err != nil || p != "primary" || m != "op-ears" {
		t.Errorf("beta: %s/%s %v", p, m, err)
	}
	unit, err := transcribe.NewUnit(bytes.NewReader([]byte("RIFF")), 0, 4, "audio/wav")
	if err != nil {
		t.Fatal(err)
	}
	res, err := stt.Engine.Transcribe(as("acme"), plan, unit, transcribe.STTOptions{})
	if err != nil || len(models) != 1 || models[0] != "acme-ears" || res.CredentialSource != "tenant" {
		t.Fatalf("%+v: %v, asked for %v", res, err, models)
	}
	// What the endpoint says it used is spent from budgets others share.
	if res.InputTokens > 10_000 || res.OutputTokens > 10_000 {
		t.Errorf("believed %d and %d tokens for four bytes of sound", res.InputTokens, res.OutputTokens)
	}
}
