package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/ratelimit"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

var _ providers.ImageGenerator = (*Driver)(nil)

// interactionsRevision pins the shape of the Interactions API's requests and
// answers, which Google versions by date.
const interactionsRevision = "2026-05-20"

// GenerateImage asks for one picture: POST {base_url}/interactions, on the
// same key as a chat call. store is false: Google keeps an interaction for
// later turns otherwise, and there are none.
//
// No seed is sent. generation_config has one, but Google does not say that it
// repeats a picture.
//
// Only a 429 is retried, since nothing was made for it. Once a request is on
// the wire, any end but the engine's own answer is ErrGenerationUnknown.
func (d *Driver) GenerateImage(ctx context.Context, req providers.ImageRequest) (providers.ImageResponse, error) {
	if req.Model == "" || req.Prompt == "" || req.Width <= 0 || req.Height <= 0 {
		return providers.ImageResponse{}, errors.New("gemini-image: a model, a prompt and a size are required")
	}
	body, err := json.Marshal(interactionBody(req))
	if err != nil {
		return providers.ImageResponse{}, fmt.Errorf("gemini-image: build request: %w", err)
	}
	apiKey, credSource, credScopeID, err := d.resolveKey(ctx)
	if err != nil {
		return providers.ImageResponse{}, err
	}
	out := providers.ImageResponse{CredentialSource: credSource, CredentialScopeID: credScopeID}
	d.imageOnce.Do(func() { d.imageClient = streamhttp.WithoutHeaderTimeout(d.http) })
	attempt := func(c context.Context) (*http.Response, error) {
		r, err := http.NewRequestWithContext(c, http.MethodPost, d.baseURL+"/interactions", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Api-Revision", interactionsRevision)
		if apiKey != "" {
			r.Header.Set("x-goog-api-key", apiKey)
		}
		return d.imageClient.Do(r)
	}
	resp, unanswered, err := ratelimit.DoGeneration(ctx, ratelimit.Config{Provider: "gemini", ParseHeader: ratelimit.OpenAIRetryAfter}, attempt)
	if err != nil {
		if unanswered {
			return out, unknownImage(err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return providers.ImageResponse{}, err
		}
		return providers.ImageResponse{}, fmt.Errorf("gemini-image: http: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, imageFailure(resp, credSource)
	}
	// Base64 is four bytes for three; the rest is small, thought signatures
	// included.
	limit := int64(providers.MaxImageResponseBytes)/3*4 + 4<<20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return out, unknownImage(err)
	}
	if int64(len(raw)) > limit {
		return out, unknownImage(fmt.Errorf("the picture is over %d bytes", providers.MaxImageResponseBytes))
	}
	var answer interaction
	if err := json.Unmarshal(raw, &answer); err != nil {
		return out, unknownImage(errors.New("the answer is not JSON"))
	}
	// Set before anything can fail: a refusal after the model ran, or an answer
	// in words, was billed too.
	out.Usage = answer.Usage.split()
	for _, e := range answer.Errors {
		if slices.Contains(imageRefusals, e.Code) {
			return out, &providers.GenerationRefusedError{Reason: e.Message}
		}
	}
	data := answer.picture(req.Vector)
	if data == "" {
		return out, unknownImage(errors.New("the answer holds nothing of the kind asked for in base64"))
	}
	if out.Image, err = base64.StdEncoding.DecodeString(data); err != nil {
		return out, unknownImage(errors.New("the picture is not base64"))
	}
	return out, nil
}

func unknownImage(cause error) error {
	return fmt.Errorf("gemini-image: %w: %w", providers.ErrGenerationUnknown, cause)
}

type interactionContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Data     string `json:"data,omitempty"`
}

type interactionRequest struct {
	Model          string               `json:"model"`
	Input          []interactionContent `json:"input"`
	Store          bool                 `json:"store"`
	Modalities     []string             `json:"response_modalities,omitempty"`
	Generation     *generationConfig    `json:"generation_config,omitempty"`
	ResponseFormat imageFormat          `json:"response_format"`
}

type generationConfig struct {
	ImageConfig struct {
		Task string `json:"task"`
	} `json:"image_config"`
}

type imageFormat struct {
	Type        string `json:"type"`
	MimeType    string `json:"mime_type,omitempty"`
	Background  string `json:"background,omitempty"`
	AspectRatio string `json:"aspect_ratio"`
	ImageSize   string `json:"image_size"`
}

func interactionBody(req providers.ImageRequest) interactionRequest {
	r := interactionRequest{
		Model:          req.Model,
		Input:          []interactionContent{{Type: "text", Text: req.Prompt}},
		ResponseFormat: imageFormat{Type: "image", AspectRatio: imageAspect(req.Width, req.Height), ImageSize: imageSize(req.Width, req.Height)},
	}
	for _, ref := range req.References {
		r.Input = append(r.Input, interactionContent{Type: "image", MimeType: ref.MediaType, Data: base64.StdEncoding.EncodeToString(ref.Data)})
	}
	if req.Vector {
		// Only gemini-nano-banana-3 has the task. It draws an SVG and a PNG
		// preview of it.
		r.Modalities, r.Generation = []string{"text", "image"}, &generationConfig{}
		r.Generation.ImageConfig.Task = "svg_layering"
	}
	if req.Transparent {
		// Only a PNG keeps the alpha channel. Not asked for, background is
		// left out: older picture models do not document the field.
		r.ResponseFormat.Background, r.ResponseFormat.MimeType = "transparent", "image/png"
	}
	return r
}

// imageAspects are the shapes every picture model on the API takes. Pixels
// cannot be asked for.
var imageAspects = []struct {
	name string
	w, h float64
}{
	{"1:1", 1, 1}, {"2:3", 2, 3}, {"3:2", 3, 2}, {"3:4", 3, 4}, {"4:3", 4, 3},
	{"4:5", 4, 5}, {"5:4", 5, 4}, {"9:16", 9, 16}, {"16:9", 16, 9}, {"21:9", 21, 9},
}

// imageAspect is the offered shape nearest to w by h.
func imageAspect(w, h int) string {
	best, name := math.Inf(1), ""
	for _, a := range imageAspects {
		// A ratio's distance is in its logarithm: 2:1 is as far from 1:1 as
		// 1:2 is.
		if off := math.Abs(math.Log(float64(w) / float64(h) * a.h / a.w)); off < best {
			best, name = off, a.name
		}
	}
	return name
}

// imageSize is the offered size nearest to w by h: about 1, 4 or 16
// megapixels, whatever the shape.
func imageSize(w, h int) string {
	switch side := math.Sqrt(float64(w) * float64(h)); {
	case side < 1500:
		return "1K"
	case side < 3000:
		return "2K"
	}
	return "4K"
}

type interaction struct {
	Steps []struct {
		Type    string               `json:"type"`
		Content []interactionContent `json:"content"`
	} `json:"steps"`
	Errors []interactionError `json:"errors"`
	Usage  *interactionUsage  `json:"usage"`
}

type interactionError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// picture is the first picture of the model's output, in base64, or the first
// SVG when vector is set. A thought step's pictures are drafts, not the answer.
func (a interaction) picture(vector bool) string {
	for _, s := range a.Steps {
		if s.Type != "model_output" {
			continue
		}
		for _, c := range s.Content {
			if c.Type == "image" && c.Data != "" && strings.Contains(c.MimeType, "svg") == vector {
				return c.Data
			}
		}
	}
	return ""
}

type interactionUsage struct {
	Input    int              `json:"total_input_tokens"`
	Output   int              `json:"total_output_tokens"`
	Thought  int              `json:"total_thought_tokens"`
	InputBy  []modalityTokens `json:"input_tokens_by_modality"`
	OutputBy []modalityTokens `json:"output_tokens_by_modality"`
}

type modalityTokens struct {
	Modality string `json:"modality"`
	Tokens   int    `json:"tokens"`
}

func tokensOf(by []modalityTokens, modality string, total int) int {
	n := 0
	for _, m := range by {
		if strings.EqualFold(m.Modality, modality) {
			n += max(m.Tokens, 0)
		}
	}
	return min(n, total)
}

// split is the reported tokens by kind. Thoughts are billed as text and are
// not part of the output total. What the engine gives no modality for is text
// in the input and the picture in the output, its dearer kind.
func (u *interactionUsage) split() *providers.ImageUsage {
	if u == nil || (u.Input <= 0 && u.Output <= 0 && u.Thought <= 0) {
		return nil
	}
	in, out := max(u.Input, 0), max(u.Output, 0)
	images, text := tokensOf(u.InputBy, "image", in), tokensOf(u.OutputBy, "text", out)
	return &providers.ImageUsage{
		TextInput: in - images, ImageInput: images,
		TextOutput: text + max(u.Thought, 0), ImageOutput: out - text,
	}
}

// imageRefusals are the error codes for a request Google's content rules
// blocked, before or after the model ran.
var imageRefusals = []string{
	"safety", "jailbreak", "recitation", "language", "prohibited_content", "spii", "blocklist",
	"image_safety", "image_prohibited_content", "image_recitation", "image_other", "content_blocked",
}

// imageFailure is a non-200 answer as an error.
func imageFailure(resp *http.Response, credSource string) error {
	preview, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		// The API's older errors have a number for a code.
		Error struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(preview, &e)
	if code, _ := e.Error.Code.(string); slices.Contains(imageRefusals, code) {
		return &providers.GenerationRefusedError{Reason: e.Error.Message}
	}
	if len(preview) > 1024 {
		preview = preview[:1024]
	}
	// One word before the status, as the error classes read it.
	err := fmt.Errorf("gemini-image %d: %s", resp.StatusCode, strings.TrimSpace(string(preview)))
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusGatewayTimeout, 524:
		// The deadline of Google or of a proxy passed on a model that may
		// still be drawing. 524 is Cloudflare's name for it.
		return fmt.Errorf("%w: %w", err, providers.ErrGenerationUnknown)
	}
	return providers.WithKeySource(err, credSource)
}
