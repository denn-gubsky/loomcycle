package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

var _ providers.AudioGenerator = (*Driver)(nil)

// GenerateAudio asks for one sound: POST {base_url}/audio/generations, which
// answers with the file itself. OpenAI has no such route: it is xOllama's, a
// self-hosted server. WAV is asked for because the caller works on the samples.
func (d *Driver) GenerateAudio(ctx context.Context, req providers.GenerateAudioRequest) (providers.GenerateAudioResponse, error) {
	if req.Model == "" || req.Prompt == "" || req.Seconds <= 0 {
		return providers.GenerateAudioResponse{}, errors.New("openai-sound: a model, a prompt and a length are required")
	}
	m := map[string]any{"model": req.Model, "prompt": req.Prompt, "seconds": req.Seconds, "response_format": "wav"}
	if req.Seed != nil {
		m["seed"] = *req.Seed
	}
	body, err := json.Marshal(m)
	if err != nil {
		return providers.GenerateAudioResponse{}, fmt.Errorf("openai-sound: build request: %w", err)
	}
	raw, source, owner, err := d.generation(ctx, "openai-sound", "/audio/generations", "application/json", body, providers.MaxGeneratedAudioBytes)
	out := providers.GenerateAudioResponse{CredentialSource: source, CredentialScopeID: owner}
	if err != nil {
		return out, err
	}
	if len(raw) == 0 {
		return out, unknownGeneration("openai-sound", errors.New("the answer is empty"))
	}
	out.Audio, out.SeedSent = raw, req.Seed != nil
	return out, nil
}
