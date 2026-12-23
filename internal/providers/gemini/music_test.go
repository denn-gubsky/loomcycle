package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

func musicDriver(t *testing.T, status int, answer string, body *map[string]any) *Driver {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/interactions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		*body = nil
		_ = json.NewDecoder(r.Body).Decode(body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	return New("host-key", srv.URL, streamhttp.Options{}, srv.Client())
}

func musicAnswer(data string) string {
	return `{"steps":[{"type":"thought","content":[{"type":"audio","data":"ZHJhZnQ="}]},{"type":"model_output","content":[{"type":"text","text":"# Title"},{"type":"audio","mime_type":"audio/mpeg","data":"` +
		base64.StdEncoding.EncodeToString([]byte(data)) + `"}]}],"usage":{"total_input_tokens":74}}`
}

func TestGenerateAudio_AsksForMusicInWords(t *testing.T) {
	var body map[string]any
	d := musicDriver(t, 200, musicAnswer("MP3DATA"), &body)
	seed := int64(7)
	res, err := d.GenerateAudio(context.Background(), providers.GenerateAudioRequest{Model: "lyria-4", Prompt: "calm piano", Seconds: 59.6, Seed: &seed, Instrumental: true})
	if err != nil || string(res.Audio) != "MP3DATA" || res.SeedSent || res.CredentialSource != "operator" || res.Usage == nil || res.Usage.TextInput != 74 {
		t.Fatalf("answer = %+v, %v", res, err)
	}
	input, _ := json.Marshal(body["input"])
	if want := `[{"text":"calm piano\n\nInstrumental only, no vocals.\n\nMake it about 60 seconds long.","type":"text"}]`; string(input) != want {
		t.Errorf("input = %s", input)
	}
	if _, has := body["response_format"]; len(body) != 3 || body["model"] != "lyria-4" || body["store"] != false || has {
		t.Errorf("body = %v; want model, input and store: false", body)
	}
	if _, err := d.GenerateAudio(context.Background(), providers.GenerateAudioRequest{Model: "lyria-4", Prompt: "a song"}); err != nil {
		t.Fatal(err)
	}
	if input, _ = json.Marshal(body["input"]); string(input) != `[{"text":"a song","type":"text"}]` {
		t.Errorf("with nothing asked for, input = %s", input)
	}
}

func TestGenerateAudio_TellsARefusalFromALostAnswer(t *testing.T) {
	var body map[string]any
	req := providers.GenerateAudioRequest{Model: "lyria-4", Prompt: "x"}
	_, err := musicDriver(t, 400, `{"error":{"code":"prohibited_content","message":"no such voices"}}`, &body).GenerateAudio(context.Background(), req)
	var refused *providers.GenerationRefusedError
	if !errors.As(err, &refused) || refused.Reason != "no such voices" {
		t.Errorf("a blocked prompt: %v", err)
	}
	for name, answer := range map[string]string{"no audio": `{"steps":[]}`, "not JSON": "<html>", "not base64": `{"steps":[{"type":"model_output","content":[{"type":"audio","data":"%%"}]}]}`} {
		if _, err := musicDriver(t, 200, answer, &body).GenerateAudio(context.Background(), req); !errors.Is(err, providers.ErrGenerationUnknown) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := musicDriver(t, 500, "", &body).GenerateAudio(context.Background(), req); err == nil || errors.Is(err, providers.ErrGenerationUnknown) {
		t.Errorf("500: %v", err)
	}
}
