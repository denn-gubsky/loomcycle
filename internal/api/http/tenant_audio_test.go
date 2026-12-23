package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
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
	if err := srv.askStoredModelUse(t.Context(), config.ModelRef{Stored: true, Model: "acme-voice"}); err != nil {
		t.Errorf("no rules, yet %v", err)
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
		_, _ = io.WriteString(w, strings.Repeat(" ", 1<<20)+`{"text":"heard","usage":{"type":"tokens","input_tokens":900000000,"output_tokens":900000000}}`)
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

// A tenant that chooses the model is held to the access rules on models.
func TestTenantAudio_AModelRuleHoldsForAStoredAlias(t *testing.T) {
	denyM1 := authz.Rule{Effect: authz.Deny, Actions: []string{"use"}, Resources: []string{"model:m1"}}
	srv, _ := audioServer(t, &speakingProvider{}, &hearingEngine{})
	srv.cfg().Providers = map[string]config.ProviderConfig{"speaches": {Driver: "openai"}, "whisper-local": {Driver: "openai"}}
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"models":{"en-voice":{"provider":"speaches","model":"m1","kind":"synthesizer"},"whisper":{"provider":"whisper-local","model":"m1","kind":"transcriber"}}}`)
	ctx := tools.WithRunIdentity(asCaller(t, denyM1), tools.RunIdentityValue{TenantID: "acme"})
	var denied *errACLDenied
	if _, _, err := srv.resolveSynthesizer(ctx, "en-voice"); !errors.As(err, &denied) {
		t.Errorf("speech: %v", err)
	}
	if _, _, err := srv.ResolveSTTModel(ctx); !errors.As(err, &denied) {
		t.Errorf("transcription: %v", err)
	}
	if _, _, err := srv.ResolveSTTModel(withReportOnlyResolution(ctx)); err != nil {
		t.Errorf("a report asks nothing: %v", err)
	}
	rec := httptest.NewRecorder()
	if !writeAudioModelError(ctx, rec, fmt.Errorf("resolve: %w", denied)) || rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "acl_denied") {
		t.Errorf("answer: %d %s", rec.Code, rec.Body)
	}
}

func TestTenantAudio_AHangingEndpointHoldsUpItsOwnTenantOnly(t *testing.T) {
	srv, _, _ := ownProviderServer(t, nil)
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"providers":{"gateway":{"driver":"openai","base_url":"https://llm.acme.example/v1"}}}`)
	srv.cfg().Env.AudioMaxInflight = 1
	queue, _ := srv.audioQueues()
	slot := srv.audioSlot(queue, &srv.audioQ.ownSpeech)
	as := func(tenant string) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		t.Cleanup(cancel)
		return tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: tenant})
	}
	release, err := slot(as("acme"), "gateway")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slot(as("acme"), "gateway"); err == nil {
		t.Error("the tenant's own requests are not bounded")
	}
	for _, tenant := range []string{"beta", "acme"} {
		give, err := slot(as(tenant), "primary")
		if err != nil {
			t.Fatalf("%s waits for acme's endpoint: %v", tenant, err)
		}
		give()
	}
	release()
	release()
	if n := len(srv.audioQ.ownSpeech.of); n != 0 {
		t.Errorf("%d queues kept with nobody in them", n)
	}
}

// A policy withdrawn after the save: the caller learns that trying again does
// not help, and nothing goes to the operator's model.
func TestTenantAudio_ABrokenTranscriptionModelIsSaidToBe(t *testing.T) {
	srv, _, _ := ownProviderServer(t, nil)
	cfg := srv.cfg()
	cfg.Env.MaxRequestBytes = 16 << 20
	cfg.Models["ears"] = config.ModelRef{Model: "op-ears", Kind: config.ModelKindTranscriber}
	cfg.Transcription.STT = &config.STTConfig{Engine: config.STTEngineOpenAIAudio, Provider: "primary", Model: "ears"}
	view := func() connector.ModelConfigResult {
		res, err := srv.ModelConfig(context.Background(), connector.ModelConfigRequest{Op: "get", Tenant: "acme"})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if a := view().Effective.Models["ears"]; a.Provider != "primary" {
		t.Errorf("the page shows the alias on provider %q", a.Provider)
	}
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"providers":{"gateway":{"driver":"openai","base_url":"https://llm.acme.example/v1"}},
		"models":{"ears":{"provider":"gateway","model":"acme-ears","kind":"transcriber"}}}`)
	stt, err := srv.FileSTT()
	if err != nil {
		t.Fatal(err)
	}
	srv.SetSTT(stt)
	if err := srv.ModelConfigManager().SetPolicy(t.Context(), "acme", []byte(`{}`), "ops"); err != nil {
		t.Fatal(err)
	}
	if p := view().Effective.Models["ears"].Problem; !strings.Contains(p, "does not let this tenant") {
		t.Errorf("the page's reason: %q", p)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "a.wav")
	_, _ = part.Write(pcmWAV(16000, time.Second))
	_ = mw.Close()
	r := newLocalRequest("POST", "/v1/audio/transcriptions", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	srv.handleAudioTranscriptions(rec, r.WithContext(auth.WithPrincipal(r.Context(), auth.Principal{TenantID: "acme", Subject: "u1", Scopes: []string{auth.ScopeTenant}})))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_model_config") || strings.Contains(rec.Body.String(), "gateway") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}
