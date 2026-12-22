package gemini

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

var _ providers.AudioGenerator = (*Driver)(nil)

// GenerateAudio asks one of Google's music models for one piece. They take the
// length only as words in the prompt and do not hold to it, and no seed: Google
// says that results differ between calls.
//
// It is asked for as MP3. The same piece as WAV is ten times as long, and a
// surface would have to load all of it.
func (d *Driver) GenerateAudio(ctx context.Context, req providers.GenerateAudioRequest) (providers.GenerateAudioResponse, error) {
	if req.Model == "" || req.Prompt == "" {
		return providers.GenerateAudioResponse{}, errors.New("gemini-music: a model and a prompt are required")
	}
	answer, source, owner, err := d.interact(ctx, "gemini-music", interactionRequest{
		Model: req.Model, Input: []interactionContent{{Type: "text", Text: musicPrompt(req)}},
	}, providers.MaxGeneratedAudioBytes)
	out := providers.GenerateAudioResponse{CredentialSource: source, CredentialScopeID: owner}
	if err != nil {
		// No usage: Google bills a piece, and none for a blocked request.
		return out, err
	}
	if u := answer.Usage; u != nil && (u.Input > 0 || u.Output > 0 || u.Thought > 0) {
		out.Usage = &providers.ImageUsage{TextInput: max(u.Input, 0), TextOutput: max(u.Output, 0) + max(u.Thought, 0)}
	}
	data := answer.audio()
	if data == "" {
		return out, unknownAnswer("gemini-music", errors.New("the answer holds no audio in base64"))
	}
	if out.Audio, err = base64.StdEncoding.DecodeString(data); err != nil {
		return out, unknownAnswer("gemini-music", errors.New("the audio is not base64"))
	}
	return out, nil
}

func musicPrompt(req providers.GenerateAudioRequest) string {
	p := req.Prompt
	if req.Instrumental {
		p += "\n\nInstrumental only, no vocals."
	}
	if req.Seconds > 0 {
		p += fmt.Sprintf("\n\nMake it about %d seconds long.", int(math.Round(req.Seconds)))
	}
	return p
}

// audio is the first audio of the model's output, in base64.
func (a interaction) audio() string {
	for _, s := range a.Steps {
		if s.Type != "model_output" {
			continue
		}
		for _, c := range s.Content {
			if c.Type == "audio" && c.Data != "" {
				return c.Data
			}
		}
	}
	return ""
}
