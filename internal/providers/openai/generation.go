package openai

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
)

// generation posts one request that makes a file and returns the answer's
// bytes, at most limit of them, with whose key paid. label opens its errors.
//
// Only a 429 is retried, since nothing was made for it. Once a request is on
// the wire, any end but the engine's own answer is ErrGenerationUnknown.
func (d *Driver) generation(ctx context.Context, label, path, contentType string, body []byte, limit int64) (raw []byte, credSource, credScopeID string, err error) {
	// RFC AR/AX: the key and whose it is, once per call, as Call resolves it.
	apiKey, credSource, credScopeID, err := d.resolveKey(ctx)
	if err != nil {
		return nil, "", "", err
	}
	client := d.audioHTTP()
	attempt := func(c context.Context) (*http.Response, error) {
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
	resp, unanswered, err := ratelimit.DoGeneration(ctx, ratelimit.Config{Provider: "openai", ParseHeader: ratelimit.OpenAIRetryAfter}, attempt)
	if err != nil {
		if unanswered {
			return nil, credSource, credScopeID, unknownGeneration(label, err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, "", "", err
		}
		return nil, "", "", fmt.Errorf("%s: http: %w", label, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, credSource, credScopeID, generationFailure(label, resp, credSource)
	}
	raw, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, credSource, credScopeID, unknownGeneration(label, err)
	}
	if int64(len(raw)) > limit {
		return nil, credSource, credScopeID, unknownGeneration(label, fmt.Errorf("%w: over %d bytes", providers.ErrGenerationTooLarge, limit))
	}
	return raw, credSource, credScopeID, nil
}

func unknownGeneration(label string, cause error) error {
	return fmt.Errorf("%s: %w: %w", label, providers.ErrGenerationUnknown, cause)
}

// The error codes and type OpenAI's image endpoint answers with when it will
// not make what was asked for.
var generationRefusals = []string{"moderation_blocked", "content_policy_violation", "image_generation_user_error"}

// generationFailure is a non-200 answer as an error.
func generationFailure(label string, resp *http.Response, credSource string) error {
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
	if slices.Contains(generationRefusals, code) || slices.Contains(generationRefusals, e.Error.Type) {
		return &providers.GenerationRefusedError{Reason: e.Error.Message}
	}
	if len(preview) > 1024 {
		preview = preview[:1024]
	}
	// One word before the status: see SynthesizeSpeech.
	err := fmt.Errorf("%s %d: %s", label, resp.StatusCode, strings.TrimSpace(string(preview)))
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusGatewayTimeout, 524:
		// A proxy gave up on an engine that may still be at work. 524 is
		// Cloudflare's name for it.
		return fmt.Errorf("%w: %w", err, providers.ErrGenerationUnknown)
	}
	return providers.WithKeySource(err, credSource)
}
