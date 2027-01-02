package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

var imageReq = providers.ImageRequest{Model: "gemini-nano-banana-3", Prompt: "a red kite", Width: 1360, Height: 768}

func imageDriver(t *testing.T, h http.HandlerFunc) (*Driver, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return New("host-key", srv.URL+"/v1beta", streamhttp.Options{}, srv.Client()), &calls
}

func answers(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func pictureAnswer(data, usage string) string {
	draft := base64.StdEncoding.EncodeToString([]byte("DRAFT"))
	return `{"status":"completed","steps":[
		{"type":"thought","signature":"s","summary":[{"type":"image","data":"` + draft + `"}],"content":[{"type":"image","data":"` + draft + `"}]},
		{"type":"model_output","content":[{"type":"text","text":"Here it is"},{"type":"image","mime_type":"image/png","data":"` + base64.StdEncoding.EncodeToString([]byte(data)) + `"}]}
	],"usage":` + usage + `}`
}

func TestGenerateImage_PostsAnInteractionAndReturnsThePicture(t *testing.T) {
	var path, key, revision string
	var body map[string]any
	d, _ := imageDriver(t, func(w http.ResponseWriter, r *http.Request) {
		path, key, revision = r.URL.Path, r.Header.Get("x-goog-api-key"), r.Header.Get("Api-Revision")
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, pictureAnswer("PNGBYTES", "null"))
	})
	seed := int64(42)
	req := imageReq
	req.Seed = &seed
	res, err := d.GenerateImage(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1beta/interactions" || key != "host-key" || revision != "2026-05-20" {
		t.Errorf("path %q, revision %q, key set right: %v", path, revision, key == "host-key")
	}
	want := map[string]any{
		"model": "gemini-nano-banana-3", "store": false,
		"input":           []any{map[string]any{"type": "text", "text": "a red kite"}},
		"response_format": map[string]any{"type": "image", "aspect_ratio": "16:9", "image_size": "1K"},
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("body = %v\nwant   %v", body, want)
	}
	if string(res.Image) != "PNGBYTES" || res.SeedSent || res.Usage != nil || res.CredentialSource != "operator" {
		t.Errorf("answer = %q, seed sent %v, usage %v, source %q", res.Image, res.SeedSent, res.Usage, res.CredentialSource)
	}
}

func TestGenerateImage_SendsTransparencyAndReferences(t *testing.T) {
	var body interactionRequest
	d, _ := imageDriver(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, pictureAnswer("x", "null"))
	})
	req := imageReq
	req.Transparent = true
	req.References = []providers.ImageReference{{MediaType: "image/png", Data: []byte("a")}, {MediaType: "image/jpeg", Data: []byte("b")}}
	if _, err := d.GenerateImage(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if f := body.ResponseFormat; f.Background != "transparent" || f.MimeType != "image/png" {
		t.Errorf("response_format = %+v", f)
	}
	want := []interactionContent{{Type: "text", Text: "a red kite"}, {Type: "image", MimeType: "image/png", Data: "YQ=="}, {Type: "image", MimeType: "image/jpeg", Data: "Yg=="}}
	if !reflect.DeepEqual(body.Input, want) {
		t.Errorf("input = %+v", body.Input)
	}
}

// TestGenerateImage_ADrawingIsTheSVGAndNotItsPreview — asked for a drawing,
// Google answers with an SVG and a PNG of it, in either order.
func TestGenerateImage_ADrawingIsTheSVGAndNotItsPreview(t *testing.T) {
	var body map[string]any
	answer := `{"steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":"UE5H"},{"type":"image","mime_type":"image/svg+xml","data":"PHN2Zy8+"}]}]}`
	d, _ := imageDriver(t, func(w http.ResponseWriter, r *http.Request) {
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, answer)
	})
	req := imageReq
	req.Vector = true
	res, err := d.GenerateImage(context.Background(), req)
	if err != nil || string(res.Image) != "<svg/>" {
		t.Errorf("drawing = %q, err %v", res.Image, err)
	}
	want := map[string]any{
		"model": "gemini-nano-banana-3", "store": false,
		"input":               []any{map[string]any{"type": "text", "text": "a red kite"}},
		"response_modalities": []any{"text", "image"},
		"generation_config":   map[string]any{"image_config": map[string]any{"task": "svg_layering"}},
		"response_format":     map[string]any{"type": "image", "aspect_ratio": "16:9", "image_size": "1K"},
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("body = %v\nwant   %v", body, want)
	}
	if res, err := d.GenerateImage(context.Background(), imageReq); err != nil || string(res.Image) != "PNG" {
		t.Errorf("picture = %q, err %v", res.Image, err)
	}
	// A preview alone is not what was asked for, and was paid for.
	d, _ = imageDriver(t, answers(200, pictureAnswer("x", `{"total_thought_tokens":300}`)))
	if res, err := d.GenerateImage(context.Background(), req); !errors.Is(err, providers.ErrGenerationUnknown) || res.Usage == nil {
		t.Errorf("a preview alone: usage %+v, err %v", res.Usage, err)
	}
}

func TestImageShape_IsTheNearestOneOffered(t *testing.T) {
	for _, c := range []struct {
		w, h         int
		aspect, size string
	}{
		// What the Media tool asks for, at 1k and at 2k.
		{1024, 1024, "1:1", "1K"}, {1360, 768, "16:9", "1K"}, {768, 1360, "9:16", "1K"}, {1184, 880, "4:3", "1K"},
		{880, 1184, "3:4", "1K"}, {1248, 832, "3:2", "1K"}, {832, 1248, "2:3", "1K"},
		{2048, 2048, "1:1", "2K"}, {2720, 1536, "16:9", "2K"}, {1536, 2720, "9:16", "2K"}, {2368, 1760, "4:3", "2K"},
		{1760, 2368, "3:4", "2K"}, {2496, 1664, "3:2", "2K"}, {1664, 2496, "2:3", "2K"},
		{4096, 4096, "1:1", "4K"}, {5000, 1000, "21:9", "2K"},
	} {
		if a, s := imageAspect(c.w, c.h), imageSize(c.w, c.h); a != c.aspect || s != c.size {
			t.Errorf("%dx%d = %s %s, want %s %s", c.w, c.h, a, s, c.aspect, c.size)
		}
	}
}

// TestGenerateImage_ReportsThoughtsAsTextOutput — thoughts are billed, and
// Google counts them beside the output, not in it.
func TestGenerateImage_ReportsThoughtsAsTextOutput(t *testing.T) {
	for name, tc := range map[string]struct {
		usage string
		want  providers.ImageUsage
	}{
		"by modality": {`{"total_input_tokens":1140,"input_tokens_by_modality":[{"modality":"text","tokens":20},{"modality":"image","tokens":1120}],
			"total_output_tokens":1130,"output_tokens_by_modality":[{"modality":"image","tokens":1120},{"modality":"text","tokens":10}],"total_thought_tokens":639}`,
			providers.ImageUsage{TextInput: 20, ImageInput: 1120, TextOutput: 649, ImageOutput: 1120}},
		"totals only": {`{"total_input_tokens":20,"total_output_tokens":1120,"total_thought_tokens":639}`,
			providers.ImageUsage{TextInput: 20, TextOutput: 639, ImageOutput: 1120}},
	} {
		d, _ := imageDriver(t, answers(200, pictureAnswer("x", tc.usage)))
		res, err := d.GenerateImage(context.Background(), imageReq)
		if err != nil || res.Usage == nil || *res.Usage != tc.want {
			t.Errorf("%s: usage = %+v, err %v; want %+v", name, res.Usage, err, tc.want)
		}
	}
}

func TestGenerateImage_AContentRefusalCarriesTheReason(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"safety":    answers(400, `{"error":{"code":"safety","message":"no such faces"}}`),
		"image":     answers(400, `{"error":{"code":"image_prohibited_content","message":"no such faces"}}`),
		"in errors": answers(200, `{"status":"failed","errors":[{"code":"image_safety","message":"no such faces"}]}`),
	} {
		d, calls := imageDriver(t, h)
		_, err := d.GenerateImage(context.Background(), imageReq)
		var refused *providers.GenerationRefusedError
		if !errors.As(err, &refused) || refused.Reason != "no such faces" || calls.Load() != 1 {
			t.Errorf("%s: err = %v after %d calls", name, err, calls.Load())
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
		"google deadline": answers(504, `{"error":{"code":"deadline_exceeded","message":"late"}}`),
		"not JSON":        answers(200, "<html>"),
		"a link":          answers(200, `{"steps":[{"type":"model_output","content":[{"type":"image","uri":"https://x/y.png"}]}]}`),
		"not base64":      answers(200, `{"steps":[{"type":"model_output","content":[{"type":"image","data":"?"}]}]}`),
	} {
		d, calls := imageDriver(t, h)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		got, err := d.GenerateImage(ctx, imageReq)
		cancel()
		if !errors.Is(err, providers.ErrGenerationUnknown) || got.CredentialSource != "operator" || calls.Load() != 1 {
			t.Errorf("%s: err = %v, key source %q, asked %d times", name, err, got.CredentialSource, calls.Load())
		}
	}
}

// TestGenerateImage_ABilledRefusalReportsItsTokens — a picture blocked after
// the model ran was paid for.
func TestGenerateImage_ABilledRefusalReportsItsTokens(t *testing.T) {
	d, _ := imageDriver(t, answers(200, `{"status":"failed","errors":[{"code":"image_safety","message":"no"}],"usage":{"total_input_tokens":20,"total_thought_tokens":300}}`))
	res, err := d.GenerateImage(context.Background(), imageReq)
	var refused *providers.GenerationRefusedError
	if want := (providers.ImageUsage{TextInput: 20, TextOutput: 300}); !errors.As(err, &refused) || res.Usage == nil || *res.Usage != want {
		t.Errorf("err = %v, usage = %+v", err, res.Usage)
	}
}

// TestGenerateImage_WordsInsteadOfAPictureAreStillBilled — the tokens are
// reported with the error, so the ledger gets what was spent.
func TestGenerateImage_WordsInsteadOfAPictureAreStillBilled(t *testing.T) {
	d, _ := imageDriver(t, answers(200, `{"steps":[{"type":"model_output","content":[{"type":"text","text":"I would rather not"}]}],
		"usage":{"total_input_tokens":20,"total_output_tokens":12,"output_tokens_by_modality":[{"modality":"text","tokens":12}],"total_thought_tokens":300}}`))
	res, err := d.GenerateImage(context.Background(), imageReq)
	if want := (providers.ImageUsage{TextInput: 20, TextOutput: 312}); !errors.Is(err, providers.ErrGenerationUnknown) || res.Usage == nil || *res.Usage != want {
		t.Errorf("err = %v, usage = %+v", err, res.Usage)
	}
}

func TestGenerateImage_AKnownFailureIsNotCalledUnknown(t *testing.T) {
	t.Parallel() // it waits out a deadline
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	refused := New("k", "http://127.0.0.1:1/v1beta", streamhttp.Options{}, nil)
	if _, err := refused.GenerateImage(ctx, imageReq); err == nil || errors.Is(err, providers.ErrGenerationUnknown) {
		t.Errorf("refused connection: err = %v", err)
	}
	for _, status := range []int{400, 401, 500, 503} {
		d, _ := imageDriver(t, answers(status, `{"error":{"code":"invalid_request","message":"no"}}`))
		var content *providers.GenerationRefusedError
		if _, err := d.GenerateImage(context.Background(), imageReq); err == nil || errors.Is(err, providers.ErrGenerationUnknown) || errors.As(err, &content) {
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

// TestGenerateImage_WaitsPastTheHeaderTimeout — a picture takes 10 to 24
// seconds, and nothing is sent before it is done.
func TestGenerateImage_WaitsPastTheHeaderTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, pictureAnswer("late", "null"))
	}))
	t.Cleanup(srv.Close)
	d := New("k", srv.URL, streamhttp.Options{HeaderTimeout: 20 * time.Millisecond}, nil)
	if res, err := d.GenerateImage(context.Background(), imageReq); err != nil || string(res.Image) != "late" {
		t.Errorf("answer = %q, err = %v", res.Image, err)
	}
}

func TestGenerateImage_ARestrictedRunNeverSpendsTheOperatorsKey(t *testing.T) {
	d, calls := imageDriver(t, answers(200, ""))
	restricted := providers.WithOperatorKeyAllowed(context.Background(), false)
	if _, err := d.GenerateImage(restricted, imageReq); !errors.Is(err, providers.ErrOperatorKeyForbidden) || calls.Load() != 0 {
		t.Errorf("err = %v after %d calls", err, calls.Load())
	}
}
