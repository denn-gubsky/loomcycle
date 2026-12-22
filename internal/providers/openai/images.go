package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/ratelimit"
)

var _ providers.ImageGenerator = (*Driver)(nil)

// GenerateImage asks for one picture: POST {base_url}/images/generations, or
// /images/edits with the references. The same code serves OpenAI and the
// self-hosted servers that copy its shape (xOllama).
//
// response_format is never sent: OpenAI's image models refuse the field, and
// answer in base64 without it.
//
// Only a 429 is retried, since nothing was made for it. Once a request is on
// the wire, any end but the engine's own answer is ErrGenerationUnknown.
func (d *Driver) GenerateImage(ctx context.Context, req providers.ImageRequest) (providers.ImageResponse, error) {
	if req.Model == "" || req.Prompt == "" || req.Width <= 0 || req.Height <= 0 {
		return providers.ImageResponse{}, errors.New("openai-image: a model, a prompt and a size are required")
	}
	// OpenAI refuses fields it does not know, and takes no seed.
	seedSent := req.Seed != nil && !providers.IsVendorEndpoint(d.baseURL, defaultBaseURL)
	path, contentType, body, err := imageBody(req, seedSent)
	if err != nil {
		return providers.ImageResponse{}, fmt.Errorf("openai-image: build request: %w", err)
	}
	// RFC AR/AX: the key and whose it is, once per call, as Call resolves it.
	apiKey, credSource, credScopeID, err := d.resolveKey(ctx)
	if err != nil {
		return providers.ImageResponse{}, err
	}
	client := d.audioHTTP()
	// Whether the last attempt's request reached the wire: before that,
	// nothing can have been made.
	var sent atomic.Bool
	attempt := func(c context.Context) (*http.Response, error) {
		sent.Store(false)
		c = httptrace.WithClientTrace(c, &httptrace.ClientTrace{WroteHeaders: func() { sent.Store(true) }})
		build := func() (*http.Request, error) {
			r, err := http.NewRequestWithContext(c, http.MethodPost, d.baseURL+path, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			r.Header.Set("Content-Type", contentType)
			return r, nil
		}
		if d.auth != nil && credSource == "operator" {
			return providers.DoWithAuth(client, d.auth, body, build, setBearer)
		}
		r, err := build()
		if err != nil {
			return nil, err
		}
		if apiKey != "" {
			setBearer(r, apiKey)
		}
		return client.Do(r)
	}
	answered := func(c context.Context) (*http.Response, error) {
		resp, err := attempt(c)
		if err == nil {
			// The engine answered, so a cancel while a 429 is waited out
			// leaves nothing unknown.
			sent.Store(false)
		}
		return resp, err
	}
	resp, err := ratelimit.Do(ctx, ratelimit.Config{Provider: "openai", ParseHeader: ratelimit.OpenAIRetryAfter}, answered)
	if err != nil {
		if sent.Load() {
			return providers.ImageResponse{}, unknownImage(err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return providers.ImageResponse{}, err
		}
		return providers.ImageResponse{}, fmt.Errorf("openai-image: http: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return providers.ImageResponse{}, imageFailure(resp, credSource)
	}
	// Base64 is four bytes for three; the rest of the JSON is small.
	limit := int64(providers.MaxImageResponseBytes)/3*4 + 1<<20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return providers.ImageResponse{}, unknownImage(err)
	}
	if int64(len(raw)) > limit {
		return providers.ImageResponse{}, unknownImage(fmt.Errorf("the picture is over %d bytes", providers.MaxImageResponseBytes))
	}
	var out imageAnswer
	if err := json.Unmarshal(raw, &out); err != nil {
		return providers.ImageResponse{}, unknownImage(errors.New("the answer is not JSON"))
	}
	if len(out.Data) == 0 || out.Data[0].B64 == "" {
		return providers.ImageResponse{}, unknownImage(errors.New("the answer holds no picture in base64"))
	}
	img, err := base64.StdEncoding.DecodeString(out.Data[0].B64)
	if err != nil {
		return providers.ImageResponse{}, unknownImage(errors.New("the picture is not base64"))
	}
	return providers.ImageResponse{
		Image: img, SeedSent: seedSent, Usage: out.Usage.split(),
		CredentialSource: credSource, CredentialScopeID: credScopeID,
	}, nil
}

func unknownImage(cause error) error {
	return fmt.Errorf("openai-image: %w: %w", providers.ErrGenerationUnknown, cause)
}

// imageBody is the request's path, content type and bytes.
func imageBody(req providers.ImageRequest, seed bool) (path, contentType string, body []byte, err error) {
	fields := [][2]string{
		{"model", req.Model}, {"prompt", req.Prompt},
		{"size", fmt.Sprintf("%dx%d", req.Width, req.Height)},
	}
	if req.Transparent {
		// OpenAI keeps an alpha channel in a PNG or a WebP only.
		fields = append(fields, [2]string{"background", "transparent"}, [2]string{"output_format", "png"})
	}
	if len(req.References) == 0 {
		m := map[string]any{}
		for _, f := range fields {
			m[f[0]] = f[1]
		}
		if seed {
			m["seed"] = *req.Seed
		}
		body, err = json.Marshal(m)
		return "/images/generations", "application/json", body, err
	}
	if seed {
		fields = append(fields, [2]string{"seed", fmt.Sprint(*req.Seed)})
	}
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for _, f := range fields {
		if err := w.WriteField(f[0], f[1]); err != nil {
			return "", "", nil, err
		}
	}
	for i, ref := range req.References {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image[]"; filename="reference-%d.%s"`, i+1, strings.TrimPrefix(ref.MediaType, "image/")))
		h.Set("Content-Type", ref.MediaType)
		part, err := w.CreatePart(h)
		if err != nil {
			return "", "", nil, err
		}
		if _, err := part.Write(ref.Data); err != nil {
			return "", "", nil, err
		}
	}
	if err := w.Close(); err != nil {
		return "", "", nil, err
	}
	return "/images/edits", w.FormDataContentType(), b.Bytes(), nil
}

type imageAnswer struct {
	Data []struct {
		B64 string `json:"b64_json"`
	} `json:"data"`
	Usage *imageUsage `json:"usage"`
}

type imageUsage struct {
	InputTokens   int           `json:"input_tokens"`
	OutputTokens  int           `json:"output_tokens"`
	InputDetails  *imageDetails `json:"input_tokens_details"`
	OutputDetails *imageDetails `json:"output_tokens_details"`
}

type imageDetails struct {
	Image int `json:"image_tokens"`
	Text  int `json:"text_tokens"`
}

// split is the reported tokens by kind. With no detail the input is text and
// the output is the picture, which is what the request was.
func (u *imageUsage) split() *providers.ImageUsage {
	if u == nil || (u.InputTokens <= 0 && u.OutputTokens <= 0) {
		return nil
	}
	in, out := max(u.InputTokens, 0), max(u.OutputTokens, 0)
	s := &providers.ImageUsage{TextInput: in, ImageOutput: out}
	if d := u.InputDetails; d != nil {
		s.ImageInput = min(max(d.Image, 0), in)
		s.TextInput = in - s.ImageInput
	}
	if d := u.OutputDetails; d != nil {
		s.TextOutput = min(max(d.Text, 0), out)
		s.ImageOutput = out - s.TextOutput
	}
	return s
}

// The error codes and type OpenAI's image endpoint answers with when it will
// not make the picture asked for.
var imageRefusals = []string{"moderation_blocked", "content_policy_violation", "image_generation_user_error"}

// imageFailure is a non-200 answer as an error.
func imageFailure(resp *http.Response, credSource string) error {
	preview, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(preview, &e)
	code, _ := e.Error.Code.(string)
	if slices.Contains(imageRefusals, code) || slices.Contains(imageRefusals, e.Error.Type) {
		return &providers.GenerationRefusedError{Reason: e.Error.Message}
	}
	if len(preview) > 1024 {
		preview = preview[:1024]
	}
	// One word before the status: see SynthesizeSpeech.
	err := fmt.Errorf("openai-image %d: %s", resp.StatusCode, strings.TrimSpace(string(preview)))
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusGatewayTimeout, 524:
		// A proxy gave up on an engine that may still be drawing. 524 is
		// Cloudflare's name for it.
		return fmt.Errorf("%w: %w", err, providers.ErrGenerationUnknown)
	}
	return providers.WithKeySource(err, credSource)
}
