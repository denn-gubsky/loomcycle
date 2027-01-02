package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

var imageReq = providers.ImageRequest{Model: "z-image", Prompt: "a red kite", Width: 1360, Height: 768}

func imageDriver(t *testing.T, h http.HandlerFunc) (*Driver, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return New("host-key", srv.URL+"/v1", streamhttp.Options{}, srv.Client()), &calls
}

func imageJSON(data, usage string) string {
	body := `{"created":1,"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString([]byte(data)) + `"}]`
	if usage != "" {
		body += `,"usage":` + usage
	}
	return body + "}"
}

func TestGenerateImage_PostsJSONAndReturnsThePicture(t *testing.T) {
	var path, auth string
	var body map[string]any
	d, _ := imageDriver(t, func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, imageJSON("PNGBYTES", ""))
	})
	seed := int64(42)
	req := imageReq
	req.Seed = &seed
	res, err := d.GenerateImage(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1/images/generations" || auth != "Bearer host-key" {
		t.Errorf("path %q, authorization set right: %v", path, auth == "Bearer host-key")
	}
	if len(body) != 4 || body["model"] != "z-image" || body["prompt"] != "a red kite" || body["size"] != "1360x768" || body["seed"] != 42.0 {
		t.Errorf("body = %v; want model, prompt, size and seed only (OpenAI refuses response_format)", body)
	}
	if string(res.Image) != "PNGBYTES" || !res.SeedSent || res.Usage != nil || res.CredentialSource != "operator" {
		t.Errorf("answer = %q, seed sent %v, usage %v, source %q", res.Image, res.SeedSent, res.Usage, res.CredentialSource)
	}
}

func TestGenerateImage_AsksForTransparencyAsAPNG(t *testing.T) {
	var body map[string]any
	d, _ := imageDriver(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, imageJSON("x", ""))
	})
	req := imageReq
	req.Transparent = true
	if _, err := d.GenerateImage(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if body["background"] != "transparent" || body["output_format"] != "png" {
		t.Errorf("body = %v", body)
	}
}

// roundTrip answers a request without a network, whatever its host.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGenerateImage_SendsNoSeedToOpenAIItself(t *testing.T) {
	var body map[string]any
	d := New("host-key", "", streamhttp.Options{}, &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(imageJSON("x", "")))}, nil
	})})
	seed := int64(42)
	req := imageReq
	req.Seed = &seed
	res, err := d.GenerateImage(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := body["seed"]; ok || res.SeedSent {
		t.Errorf("seed in the body: %v, reported as sent: %v", ok, res.SeedSent)
	}
}

func TestGenerateImage_ReferencesGoToEditsAsFiles(t *testing.T) {
	d, _ := imageDriver(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/edits" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("form: %v", err)
			return
		}
		files := r.MultipartForm.File["image[]"]
		if len(files) != 2 || files[0].Header.Get("Content-Type") != "image/png" || files[1].Filename != "reference-2.jpeg" {
			t.Errorf("files = %+v", files)
		}
		if r.FormValue("prompt") != "a red kite" || r.FormValue("size") != "1360x768" {
			t.Errorf("form = %v", r.MultipartForm.Value)
		}
		_, _ = io.WriteString(w, imageJSON("x", ""))
	})
	req := imageReq
	req.References = []providers.ImageReference{{MediaType: "image/png", Data: []byte("a")}, {MediaType: "image/jpeg", Data: []byte("b")}}
	if _, err := d.GenerateImage(context.Background(), req); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateImage_SplitsTheReportedTokens(t *testing.T) {
	for name, tc := range map[string]struct {
		usage string
		want  providers.ImageUsage
	}{
		"with details":    {`{"input_tokens":60,"output_tokens":1100,"input_tokens_details":{"image_tokens":50,"text_tokens":10},"output_tokens_details":{"image_tokens":1056,"text_tokens":44}}`, providers.ImageUsage{TextInput: 10, ImageInput: 50, TextOutput: 44, ImageOutput: 1056}},
		"without details": {`{"input_tokens":10,"output_tokens":1056}`, providers.ImageUsage{TextInput: 10, ImageOutput: 1056}},
	} {
		d, _ := imageDriver(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, imageJSON("x", tc.usage)) })
		res, err := d.GenerateImage(context.Background(), imageReq)
		if err != nil || res.Usage == nil || *res.Usage != tc.want {
			t.Errorf("%s: usage = %+v, err %v; want %+v", name, res.Usage, err, tc.want)
		}
	}
}

func TestGenerateImage_AContentRefusalCarriesTheReason(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"no such faces","type":"invalid_request_error","code":"moderation_blocked"}}`,
		`{"error":{"message":"no such faces","type":"image_generation_user_error","code":null}}`,
	} {
		d, calls := imageDriver(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, body)
		})
		_, err := d.GenerateImage(context.Background(), imageReq)
		var refused *providers.GenerationRefusedError
		if !errors.As(err, &refused) || refused.Reason != "no such faces" || calls.Load() != 1 {
			t.Errorf("err = %v after %d calls", err, calls.Load())
		}
	}
}

// TestGenerateImage_AnOutcomeNobodyKnowsIsSaidSoAndNotRepeated — each of these
// may have been made and billed.
func TestGenerateImage_AnOutcomeNobodyKnowsIsSaidSoAndNotRepeated(t *testing.T) {
	t.Parallel() // it waits out a deadline
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	for name, h := range map[string]http.HandlerFunc{
		"timeout": func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-stop:
			}
		},
		"connection lost": func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) },
		"gateway timeout": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(504) },
		"not JSON":        func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "<html>") },
		"no picture":      func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"data":[]}`) },
	} {
		d, calls := imageDriver(t, h)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		got, err := d.GenerateImage(ctx, imageReq)
		cancel()
		if got.CredentialSource != "operator" {
			t.Errorf("%s: key source %q; a call that may be billed must say whose key it used", name, got.CredentialSource)
		}
		if !errors.Is(err, providers.ErrGenerationUnknown) {
			t.Errorf("%s: err = %v, want ErrGenerationUnknown", name, err)
		}
		if calls.Load() != 1 {
			t.Errorf("%s: asked %d times", name, calls.Load())
		}
	}
}

func TestGenerateImage_AKnownFailureIsNotCalledUnknown(t *testing.T) {
	t.Parallel() // it waits out a deadline
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	refused := New("k", "http://127.0.0.1:1/v1", streamhttp.Options{}, nil)
	if _, err := refused.GenerateImage(ctx, imageReq); err == nil || errors.Is(err, providers.ErrGenerationUnknown) {
		t.Errorf("refused connection: err = %v", err)
	}
	for _, status := range []int{400, 401, 500, 503} {
		d, _ := imageDriver(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })
		if _, err := d.GenerateImage(context.Background(), imageReq); err == nil || errors.Is(err, providers.ErrGenerationUnknown) {
			t.Errorf("%d: err = %v", status, err)
		}
	}
	// The deadline passes while a 429 is waited out: the engine made nothing.
	d, _ := imageDriver(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(429)
	})
	ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel2()
	if _, err := d.GenerateImage(ctx2, imageReq); err == nil || errors.Is(err, providers.ErrGenerationUnknown) {
		t.Errorf("429 then deadline: err = %v", err)
	}
}

func TestGenerateImage_ARestrictedRunNeverSpendsTheOperatorsKey(t *testing.T) {
	d, calls := imageDriver(t, func(w http.ResponseWriter, r *http.Request) {})
	restricted := providers.WithOperatorKeyAllowed(context.Background(), false)
	if _, err := d.GenerateImage(restricted, imageReq); !errors.Is(err, providers.ErrOperatorKeyForbidden) || calls.Load() != 0 {
		t.Errorf("err = %v after %d calls", err, calls.Load())
	}
}

func TestGenerateImage_RefusesADrawingBeforeItIsSent(t *testing.T) {
	d, calls := imageDriver(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, imageJSON("x", "")) })
	req := imageReq
	req.Vector = true
	if _, err := d.GenerateImage(context.Background(), req); err == nil || errors.Is(err, providers.ErrGenerationUnknown) || calls.Load() != 0 {
		t.Errorf("err %v after %d calls", err, calls.Load())
	}
}
