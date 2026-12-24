package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/textproto"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

var _ providers.ImageGenerator = (*Driver)(nil)

// GenerateImage asks for one picture: POST {base_url}/images/generations, or
// /images/edits with the references. The same code serves OpenAI and the
// self-hosted servers that copy its shape (xOllama).
//
// response_format is never sent: OpenAI's image models refuse the field, and
// answer in base64 without it.
func (d *Driver) GenerateImage(ctx context.Context, req providers.ImageRequest) (providers.ImageResponse, error) {
	if req.Model == "" || req.Prompt == "" || req.Width <= 0 || req.Height <= 0 {
		return providers.ImageResponse{}, errors.New("openai-image: a model, a prompt and a size are required")
	}
	if req.Vector {
		return providers.ImageResponse{}, errors.New("openai-image: this endpoint makes no SVG drawing")
	}
	// OpenAI refuses fields it does not know, and takes no seed.
	seedSent := req.Seed != nil && !providers.IsVendorEndpoint(d.baseURL, defaultBaseURL)
	path, contentType, body, err := imageBody(req, seedSent)
	if err != nil {
		return providers.ImageResponse{}, fmt.Errorf("openai-image: build request: %w", err)
	}
	// Base64 is four bytes for three; the rest of the JSON is small.
	raw, credSource, credScopeID, err := d.generation(ctx, "openai-image", path, contentType, body, int64(providers.MaxImageResponseBytes)/3*4+1<<20)
	paidBy := providers.ImageResponse{CredentialSource: credSource, CredentialScopeID: credScopeID}
	if err != nil {
		return paidBy, err
	}
	unknownImage := func(what string) error { return unknownGeneration("openai-image", errors.New(what)) }
	var out imageAnswer
	if err := json.Unmarshal(raw, &out); err != nil {
		return paidBy, unknownImage("the answer is not JSON")
	}
	if len(out.Data) == 0 || out.Data[0].B64 == "" {
		return paidBy, unknownImage("the answer holds no picture in base64")
	}
	img, err := base64.StdEncoding.DecodeString(out.Data[0].B64)
	if err != nil {
		return paidBy, unknownImage("the picture is not base64")
	}
	return providers.ImageResponse{
		Image: img, SeedSent: seedSent, Usage: out.Usage.split(),
		CredentialSource: credSource, CredentialScopeID: credScopeID,
	}, nil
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
