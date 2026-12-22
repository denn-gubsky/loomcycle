package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/ratelimit"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// interactionsRevision pins the shape of the Interactions API's requests and
// answers, which Google versions by date.
const interactionsRevision = "2026-05-20"

// interact sends one request to the Interactions API, which makes pictures and
// music: POST {base_url}/interactions, on the same key as a chat call. who
// starts an error's text; maxBytes bounds the file in the answer.
//
// Only a 429 is retried, since nothing was made for it. Once a request is on
// the wire, any end but the engine's own answer is ErrGenerationUnknown. The
// answer is returned with a refusal, for its usage.
func (d *Driver) interact(ctx context.Context, who string, req interactionRequest, maxBytes int64) (answer interaction, source, owner string, err error) {
	body, err := json.Marshal(req)
	if err != nil {
		return answer, "", "", fmt.Errorf("%s: build request: %w", who, err)
	}
	apiKey, source, owner, err := d.resolveKey(ctx)
	if err != nil {
		return answer, "", "", err
	}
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
			return answer, source, owner, unknownAnswer(who, err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return answer, "", "", err
		}
		return answer, "", "", fmt.Errorf("%s: http: %w", who, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return answer, source, owner, interactionFailure(who, resp, source)
	}
	// Base64 is four bytes for three; the rest is small, thought signatures
	// included.
	limit := maxBytes/3*4 + 4<<20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return answer, source, owner, unknownAnswer(who, err)
	}
	if int64(len(raw)) > limit {
		return answer, source, owner, unknownAnswer(who, fmt.Errorf("%w: over %d bytes", providers.ErrGenerationTooLarge, maxBytes))
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return interaction{}, source, owner, unknownAnswer(who, errors.New("the answer is not JSON"))
	}
	for _, e := range answer.Errors {
		if slices.Contains(contentRefusals, e.Code) {
			return answer, source, owner, &providers.GenerationRefusedError{Reason: e.Message}
		}
	}
	return answer, source, owner, nil
}

func unknownAnswer(who string, cause error) error {
	return fmt.Errorf("%s: %w: %w", who, providers.ErrGenerationUnknown, cause)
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
	ResponseFormat *imageFormat         `json:"response_format,omitempty"`
}

type generationConfig struct {
	ImageConfig struct {
		Task string `json:"task"`
	} `json:"image_config"`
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

// contentRefusals are the error codes for a request Google's content rules
// blocked, before or after the model ran.
var contentRefusals = []string{
	"safety", "jailbreak", "recitation", "language", "prohibited_content", "spii", "blocklist",
	"image_safety", "image_prohibited_content", "image_recitation", "image_other", "content_blocked",
}

// interactionFailure is a non-200 answer as an error.
func interactionFailure(who string, resp *http.Response, credSource string) error {
	preview, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		// The API's older errors have a number for a code.
		Error struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(preview, &e)
	if code, _ := e.Error.Code.(string); slices.Contains(contentRefusals, code) {
		return &providers.GenerationRefusedError{Reason: e.Error.Message}
	}
	if len(preview) > 1024 {
		preview = preview[:1024]
	}
	// One word before the status, as the error classes read it.
	err := fmt.Errorf("%s %d: %s", who, resp.StatusCode, strings.TrimSpace(string(preview)))
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusGatewayTimeout, 524:
		// The deadline of Google or of a proxy passed on a model that may
		// still be at work. 524 is Cloudflare's name for it.
		return fmt.Errorf("%w: %w", err, providers.ErrGenerationUnknown)
	}
	return providers.WithKeySource(err, credSource)
}
