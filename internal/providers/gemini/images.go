package gemini

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

var _ providers.ImageGenerator = (*Driver)(nil)

// GenerateImage asks for one picture: POST {base_url}/interactions, on the
// same key as a chat call. store is false: Google keeps an interaction for
// later turns otherwise, and there are none.
//
// No seed is sent. generation_config has one, but Google does not say that it
// repeats a picture.
func (d *Driver) GenerateImage(ctx context.Context, req providers.ImageRequest) (providers.ImageResponse, error) {
	if req.Model == "" || req.Prompt == "" || req.Width <= 0 || req.Height <= 0 {
		return providers.ImageResponse{}, errors.New("gemini-image: a model, a prompt and a size are required")
	}
	answer, source, owner, err := d.interact(ctx, "gemini-image", interactionBody(req), providers.MaxImageResponseBytes)
	// Usage is set with a refusal too: one after the model ran was billed.
	out := providers.ImageResponse{Usage: answer.Usage.split(), CredentialSource: source, CredentialScopeID: owner}
	if err != nil {
		return out, err
	}
	data := answer.picture(req.Vector)
	if data == "" {
		return out, unknownAnswer("gemini-image", errors.New("the answer holds nothing of the kind asked for in base64"))
	}
	if out.Image, err = base64.StdEncoding.DecodeString(data); err != nil {
		return out, unknownAnswer("gemini-image", errors.New("the picture is not base64"))
	}
	return out, nil
}

type imageFormat struct {
	Type        string `json:"type"`
	MimeType    string `json:"mime_type,omitempty"`
	Background  string `json:"background,omitempty"`
	AspectRatio string `json:"aspect_ratio"`
	ImageSize   string `json:"image_size"`
}

func interactionBody(req providers.ImageRequest) interactionRequest {
	format := imageFormat{Type: "image", AspectRatio: imageAspect(req.Width, req.Height), ImageSize: imageSize(req.Width, req.Height)}
	r := interactionRequest{Model: req.Model, Input: []interactionContent{{Type: "text", Text: req.Prompt}}}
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
		format.Background, format.MimeType = "transparent", "image/png"
	}
	r.ResponseFormat = &format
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
