package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

var soundReq = providers.GenerateAudioRequest{Model: "sfx", Prompt: "a tap on wood", Seconds: 1.5}

func TestGenerateAudio_AsksForAWAVAndReturnsTheFile(t *testing.T) {
	var path, auth string
	var body map[string]any
	d, _ := imageDriver(t, func(w http.ResponseWriter, r *http.Request) {
		path, auth, body = r.URL.Path, r.Header.Get("Authorization"), nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, "RIFFDATA")
	})
	res, err := d.GenerateAudio(context.Background(), soundReq)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1/audio/generations" || auth != "Bearer host-key" {
		t.Errorf("path %q, authorization set right: %v", path, auth == "Bearer host-key")
	}
	if len(body) != 4 || body["model"] != "sfx" || body["prompt"] != "a tap on wood" || body["seconds"] != 1.5 || body["response_format"] != "wav" {
		t.Errorf("body = %v", body)
	}
	if string(res.Audio) != "RIFFDATA" || res.SeedSent || res.CredentialSource != "operator" {
		t.Errorf("answer = %q, seed sent %v, source %q", res.Audio, res.SeedSent, res.CredentialSource)
	}
	seed := int64(0)
	req := soundReq
	req.Seed = &seed
	if res, err = d.GenerateAudio(context.Background(), req); err != nil || body["seed"] != 0.0 || !res.SeedSent {
		t.Errorf("seed 0: body %v, sent %v, %v", body, res.SeedSent, err)
	}
}

func TestGenerateAudio_TellsAFailureFromALostAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		h       http.HandlerFunc
		unknown bool
	}{
		"empty answer":    {func(w http.ResponseWriter, r *http.Request) {}, true},
		"connection lost": {func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) }, true},
		"gateway timeout": {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(504) }, true},
		"no such route":   {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }, false},
		"server error":    {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }, false},
	} {
		d, calls := imageDriver(t, c.h)
		_, err := d.GenerateAudio(context.Background(), soundReq)
		if err == nil || errors.Is(err, providers.ErrGenerationUnknown) != c.unknown || calls.Load() != 1 {
			t.Errorf("%s: %v after %d calls", name, err, calls.Load())
		}
	}
}

func TestGenerateAudio_IsNotSentWithoutALengthOrAKey(t *testing.T) {
	d, calls := imageDriver(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "x") })
	req := soundReq
	req.Seconds = 0
	if _, err := d.GenerateAudio(context.Background(), req); err == nil {
		t.Error("a sound of no length was asked for")
	}
	restricted := providers.WithOperatorKeyAllowed(context.Background(), false)
	if _, err := d.GenerateAudio(restricted, soundReq); !errors.Is(err, providers.ErrOperatorKeyForbidden) {
		t.Errorf("a restricted run: %v", err)
	}
	if calls.Load() != 0 {
		t.Errorf("%d calls went out", calls.Load())
	}
}
