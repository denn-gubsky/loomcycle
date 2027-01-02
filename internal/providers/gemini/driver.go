// Package gemini implements the Provider interface for Google's
// Gemini API (generative language API, /v1beta/models surface).
//
// Gemini's wire shape differs from Anthropic and OpenAI in three
// material ways:
//
//   - Streaming endpoint takes the model name in the URL path
//     (`/v1beta/models/{model}:streamGenerateContent`) rather than
//     in the body. The request body carries no model field.
//   - Auth is via the `x-goog-api-key` header (also accepts the
//     legacy `?key=` query param; we use the header to keep keys
//     out of access logs).
//   - Streaming uses Server-Sent Events with `?alt=sse`. Without
//     that query param, the endpoint returns a JSON array of full
//     responses — not what we want for incremental rendering.
//
// Tool dispatch maps loomcycle's ToolUse / ToolResult onto Gemini's
// `functionCall` / `functionResponse` content parts. Gemini does NOT
// issue tool_call IDs (similar to Ollama), so the loop's
// synthesized-ID path handles correlation.
//
// Reasoning models (gemini-2.5-flash, gemini-2.5-pro) emit thinking
// in a `thoughtSignature` field and surface a thinking-tokens count
// in usageMetadata. This driver doesn't yet plumb that through to
// EventThinking — Gemini's thinking surface is opaque (signature is
// a base64 blob, not text). When Gemini opens up a text trace
// surface, this is the wiring point. Tracked alongside the rest of
// the EventThinking work in v0.7.1.
package gemini

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/ratelimit"
	"github.com/denn-gubsky/loomcycle/internal/providers/schemaunion"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

const (
	defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"
)

// Driver speaks Gemini's generateContent API.
type Driver struct {
	apiKey      string
	keySource   providers.KeySource // see providers.DriverOptions
	baseURL     string
	http        *http.Client
	idleTimeout time.Duration
	// id is the provider identity reported by ID(). Defaults to "gemini" in
	// New(); the RFC BF driver registry sets it from DriverOptions.ID.
	id string
	// keyEnvName is the env-var NAME whose tenant/user credential overrides the
	// host key (RFC AR/AX). Defaults to "GEMINI_API_KEY" in New(); a
	// config-declared api_key_env re-points it via SetKeyEnvName so a custom-id
	// gemini provider resolves tenant overrides under its OWN var, matching the
	// var toDriverOptions already sourced the host key from.
	keyEnvName string
	// capsPatch is an optional operator override applied inside Capabilities()
	// (RFC BF). Nil = advertise the driver defaults.
	capsPatch *providers.CapabilityPatch
	// imageClient is http without its response-header timeout, built on the
	// first picture call.
	imageOnce   sync.Once
	imageClient *http.Client
}

// New constructs a Driver. baseURL may be empty for the default
// endpoint, or set to a self-hosted Vertex AI Gemini gateway. The
// trailing path "/v1beta" is included in the default — operator
// overrides should match that pattern. streamOpts controls per-stream
// timeouts (zero = streamhttp defaults). When httpClient is nil, a
// fresh streaming client honoring streamOpts.HeaderTimeout is built.
func New(apiKey, baseURL string, streamOpts streamhttp.Options, httpClient *http.Client) *Driver {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	streamOpts = streamOpts.Resolve()
	if httpClient == nil {
		httpClient = streamhttp.NewClient(streamOpts.HeaderTimeout)
	}
	return &Driver{apiKey: apiKey, baseURL: baseURL, http: httpClient, idleTimeout: streamOpts.IdleTimeout, id: "gemini", keyEnvName: "GEMINI_API_KEY"}
}

func (d *Driver) ID() string { return d.id }

// SetKeyEnvName overrides the env-var name whose tenant/user credential shadows
// the host key (RFC AR). New() defaults it to GEMINI_API_KEY; the RFC BF registry
// factory forwards a config-declared api_key_env through here so a custom-id
// gemini provider's tenant overrides resolve under the SAME var the host key was
// read from.
func (d *Driver) SetKeyEnvName(name string) { d.keyEnvName = name }

// SetKeySource makes src the only place the key comes from
// (providers.DriverOptions.KeySource): the driver then has no key name whose
// credential could stand in for it. Nil leaves the driver as it is.
func (d *Driver) SetKeySource(src providers.KeySource) {
	if src != nil {
		d.keySource, d.keyEnvName = src, ""
	}
}

// resolveKey returns the API key to authenticate an inference request AND which
// credential scope it came from. A tenant/user credential named GEMINI_API_KEY
// overrides the operator's host key (RFC AR); source is "operator" when none
// did. The source/scopeID ride the per-call Usage so the server can attribute
// spend (RFC AV). RFC AX: a RESTRICTED run with no override gets
// ErrOperatorKeyForbidden instead of the host key — Call aborts on it.
// A model list (fetchModels) is read with the same key: the background probe's
// ctx names no caller, so it reads the host's.
func (d *Driver) resolveKey(ctx context.Context) (key, source, scopeID string, err error) {
	return providers.ResolveKeyFrom(ctx, d.keySource, d.keyEnvName, d.apiKey)
}

// KeyEnvName reports the env-var name whose tenant/user credential can key this
// provider (RFC AX Layer-1 routing). Same var resolveKey resolves.
func (d *Driver) KeyEnvName() string { return d.keyEnvName }

func (d *Driver) Capabilities() providers.Capabilities {
	return d.capsPatch.Apply(providers.Capabilities{
		// Gemini has implicit prompt caching on long contexts but no
		// operator-controlled cache_control like Anthropic. Mark
		// false until we add the explicit-cache surface.
		NativePromptCache: false,
		ParallelToolCalls: true,
		Streaming:         true,
		// RFC DG: toolConfig.functionCallingConfig carries the constraint.
		SupportsToolChoice: true,
		// RFC DI: generationConfig.responseJsonSchema; with tools only on the
		// Gemini 3 line (EnforcesStructuredOutput).
		SupportsStructuredOutput: true,
		StructuredOutputNative:   true,
		// gemini-2.5-pro tops out at 2M; gemini-2.5-flash at 1M.
		// (gemini-2.0-flash was retired by Google 2026-05 — no
		// longer available to new users; replaced by 2.5-flash.)
		// Report the optimistic case.
		MaxContextTokens: 2_000_000,
		// gemini-2.5-flash / 2.5-pro support thinking via
		// generationConfig.thinkingConfig. Capability is true; the
		// driver attaches thinkingBudget when Effort is set on the
		// request (see Call).
		SupportsThinking: true,
		SupportsEffort:   true,
		// All current Gemini models (2.5 flash / pro) are multimodal.
		// No per-model gate — operator-trust per RFC AT §5.3; a non-vision
		// model surfaces via the existing provider-fallback error.
		SupportsVision: true,
	})
}

// Call sends the request and returns a channel of Events.
//
// 429 retry: ratelimit.Do honours Gemini's `retry-after` header
// when present; otherwise it falls back to exponential backoff.
func (d *Driver) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	body, err := buildRequestBody(req)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	streamCtx, cancelStream := context.WithCancelCause(ctx)

	// RFC AR/AV: resolve the key + its owning scope ONCE per call (not per retry
	// attempt) so the header uses it and the source rides the per-call Usage.
	// RFC AX: a restricted run with no override refuses here (never the host key).
	apiKey, credSource, credScopeID, err := d.resolveKey(ctx)
	if err != nil {
		cancelStream(nil)
		return nil, err
	}

	endpoint := d.baseURL + "/models/" + url.PathEscape(req.Model) + ":streamGenerateContent?alt=sse"
	attempt := func(attemptCtx context.Context) (*http.Response, error) {
		// v0.10.0 OTEL: one loomcycle.provider.call span per attempt.
		spanCtx, span := lcotel.RecordProviderCall(attemptCtx, lcotel.ProviderCallAttrs{
			Provider: "gemini",
			Model:    req.Model,
			Effort:   req.Effort,
		})
		defer span.End()
		httpReq, err := http.NewRequestWithContext(spanCtx, "POST", endpoint, bytes.NewReader(body))
		if err != nil {
			lcotel.SetSpanError(span, err)
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "text/event-stream")
		if apiKey != "" {
			httpReq.Header.Set("x-goog-api-key", apiKey)
		}
		resp, err := d.http.Do(httpReq)
		lcotel.SetProviderResponse(span, resp, err)
		return resp, err
	}

	resp, err := ratelimit.Do(streamCtx, ratelimit.Config{
		Provider:    "gemini",
		ParseHeader: ratelimit.OpenAIRetryAfter, // Gemini uses the same header shape
		OnEvent:     req.OnEvent,
	}, attempt)
	if err != nil {
		cancelStream(nil)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, fmt.Errorf("http: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		cancelStream(nil)
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		// The key source lets the loop tell the operator's refused key (the
		// provider is down for every run) from a tenant's (this run only).
		return nil, providers.WithKeySource(fmt.Errorf("gemini %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody))), credSource)
	}

	resp.Body = streamhttp.WrapBody(resp.Body, d.idleTimeout, cancelStream)

	out := make(chan providers.Event, 16)
	go func() {
		defer cancelStream(nil)
		defer close(out)
		stream := providers.NewEventStream(ctx, streamCtx, d.id, out)
		defer stream.Recover(req.Model)
		streamEvents(stream, resp.Body, req.Model, credSource, credScopeID, req.OnPartialUsage)
	}()
	return out, nil
}

// --- request marshalling ---

type wireRequest struct {
	Contents          []wireContent  `json:"contents"`
	Tools             []wireTool     `json:"tools,omitempty"`
	SystemInstruction *wireContent   `json:"systemInstruction,omitempty"`
	GenerationConfig  *wireGenConfig `json:"generationConfig,omitempty"`
	// ToolConfig constrains which function the model may call (RFC DG).
	// Omitted unless the caller asked, so an unopted body is byte-identical.
	ToolConfig *wireToolConfig `json:"toolConfig,omitempty"`
}

// wireToolConfig is Gemini's shape — the constraint lives in its own object
// rather than beside `tools`, and the named form is a LIST of allowed names
// rather than a single one.
type wireToolConfig struct {
	FunctionCallingConfig wireFunctionCallingConfig `json:"functionCallingConfig"`
}

type wireFunctionCallingConfig struct {
	Mode                 string   `json:"mode"`
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

// geminiToolConfig maps loomcycle's neutral vocabulary onto Gemini's.
// nil = send nothing, which is the API's own AUTO default.
//
// A single forced tool is expressed as ANY narrowed by allowedFunctionNames:
// Gemini has no "call exactly this one" mode, and a one-element allow-list is
// the documented equivalent.
func geminiToolConfig(tc providers.ToolChoice) *wireToolConfig {
	switch tc.Mode {
	case providers.ToolChoiceNone:
		return &wireToolConfig{FunctionCallingConfig: wireFunctionCallingConfig{Mode: "NONE"}}
	case providers.ToolChoiceRequired:
		return &wireToolConfig{FunctionCallingConfig: wireFunctionCallingConfig{Mode: "ANY"}}
	case providers.ToolChoiceTool:
		if tc.Name == "" {
			return nil
		}
		return &wireToolConfig{FunctionCallingConfig: wireFunctionCallingConfig{
			Mode: "ANY", AllowedFunctionNames: []string{tc.Name},
		}}
	default:
		return nil
	}
}

type wireContent struct {
	Role  string     `json:"role,omitempty"`
	Parts []wirePart `json:"parts"`
}

// wirePart is the union type Gemini uses for message body. Only one
// of Text / FunctionCall / FunctionResponse is set per part.
type wirePart struct {
	Text             string                `json:"text,omitempty"`
	FunctionCall     *wireFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *wireFunctionResponse `json:"functionResponse,omitempty"`
	InlineData       *wireInlineData       `json:"inlineData,omitempty"` // type == "image" (RFC AT)
}

// wireInlineData is Gemini's inline binary part: {"mimeType","data"} with the
// data being raw base64 (no "data:" prefix). camelCase keys match the rest of
// this driver (functionCall/functionResponse); the Gemini API also accepts the
// snake_case form.
type wireInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type wireFunctionCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type wireFunctionResponse struct {
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

type wireTool struct {
	FunctionDeclarations []wireFunctionDecl `json:"functionDeclarations"`
}

type wireFunctionDecl struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type wireGenConfig struct {
	MaxOutputTokens int      `json:"maxOutputTokens,omitempty"`
	Temperature     *float64 `json:"temperature,omitempty"`
	// Gemini generationConfig sampling knobs. frequency/presence_penalty are
	// not Gemini params (dropped). seed is supported on recent models.
	TopP           *float64            `json:"topP,omitempty"`
	TopK           *int                `json:"topK,omitempty"`
	Seed           *int                `json:"seed,omitempty"`
	StopSequences  []string            `json:"stopSequences,omitempty"`
	ThinkingConfig *wireThinkingConfig `json:"thinkingConfig,omitempty"`
	// RFC DI: a JSON answer held to a schema. responseJsonSchema takes plain
	// JSON Schema; the older responseSchema (an OpenAPI subset) is deprecated.
	ResponseMimeType   string          `json:"responseMimeType,omitempty"`
	ResponseJSONSchema json.RawMessage `json:"responseJsonSchema,omitempty"`
}

type wireThinkingConfig struct {
	// ThinkingBudget caps tokens spent on internal reasoning. 0 disables
	// thinking on the models that allow it (the 2.5 line). Positive values
	// are explicit token budgets. A pointer so the field is left off the
	// wire when ThinkingLevel is sent: the API refuses a request carrying
	// both.
	ThinkingBudget *int `json:"thinkingBudget,omitempty"`
	// ThinkingLevel is the Gemini 3 control. Sent only in place of a zero
	// budget, which that line refuses (see geminiThinkingConfig).
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

// geminiThinkingConfig builds the thinkingConfig for an effort hint, or nil
// for none.
//
// A zero budget means "do not think". The 2.5 line honours it. The Gemini 3
// line cannot turn thinking off, and its models do not agree on what to do
// with the request: gemini-3.8-flash accepts thinkingBudget 0, while
// gemini-3.5-flash-lite answers 400 "Request contains an invalid argument"
// with nothing naming the field. That is what an `effort: low` agent sent, and
// so did any agent whose max_tokens left no room for a budget — so a fallback
// from a local model onto flash-lite failed the run instead of rescuing it.
//
// On Gemini 3 the zero budget is therefore sent as thinkingLevel "low": the
// lowest level every model of the line accepts ("minimal" is refused by
// gemini-3.8-flash and the Pro models). Positive budgets are unchanged; both
// 3.x models above accept them.
func geminiThinkingConfig(model, effort string, maxTokens int) *wireThinkingConfig {
	budget := geminiEffortBudget(effort, maxTokens)
	if budget < 0 {
		return nil
	}
	if budget == 0 && isGemini3(model) {
		return &wireThinkingConfig{ThinkingLevel: "low"}
	}
	return &wireThinkingConfig{ThinkingBudget: &budget}
}

// isGemini3 reports whether model belongs to the Gemini 3 line.
func isGemini3(model string) bool {
	return strings.HasPrefix(strings.ToLower(model), "gemini-3")
}

// buildRequestBody marshals a providers.Request into Gemini's wire
// shape. The model field is intentionally NOT in the body — Gemini
// reads it from the URL path.
func buildRequestBody(req providers.Request) ([]byte, error) {
	w := wireRequest{
		Contents: make([]wireContent, 0, len(req.Messages)),
	}

	// System segments → systemInstruction (Gemini's dedicated slot).
	// Loomcycle's loop concatenates system content into req.System;
	// we flatten to one wireContent with text parts.
	if len(req.System) > 0 {
		var sysParts []wirePart
		for _, c := range req.System {
			if c.Type == "text" && c.Text != "" {
				sysParts = append(sysParts, wirePart{Text: c.Text})
			}
		}
		if len(sysParts) > 0 {
			w.SystemInstruction = &wireContent{Parts: sysParts}
		}
	}

	toolNames := map[string]string{} // tool call id → the tool it called
	for _, msg := range req.Messages {
		role := msg.Role
		// Gemini uses "user" and "model" instead of "user" and
		// "assistant". Translate.
		if role == "assistant" {
			role = "model"
		}
		parts, err := flattenMessageContent(msg, toolNames)
		if err != nil {
			return nil, err
		}
		if len(parts) == 0 {
			continue
		}
		w.Contents = append(w.Contents, wireContent{Role: role, Parts: parts})
	}

	if len(req.Tools) > 0 {
		decls := make([]wireFunctionDecl, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, wireFunctionDecl{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  sanitizeGeminiSchema(t.InputSchema),
			})
		}
		w.Tools = []wireTool{{FunctionDeclarations: decls}}
	}
	w.ToolConfig = geminiToolConfig(req.ToolChoice)

	if req.MaxTokens > 0 || req.Temperature != nil || req.Effort != "" || req.OutputFormat != nil ||
		req.TopP != nil || req.TopK != nil || req.Seed != nil || len(req.Stop) > 0 {
		gc := &wireGenConfig{
			MaxOutputTokens: req.MaxTokens,
			Temperature:     req.Temperature,
			TopP:            req.TopP,
			TopK:            req.TopK,
			Seed:            req.Seed,
			StopSequences:   req.Stop,
		}
		gc.ThinkingConfig = geminiThinkingConfig(req.Model, req.Effort, req.MaxTokens)
		if req.OutputFormat != nil {
			gc.ResponseMimeType = "application/json"
			gc.ResponseJSONSchema = req.OutputFormat.Schema
		}
		w.GenerationConfig = gc
	}

	return json.Marshal(w)
}

// flattenMessageContent translates one loomcycle Message's content
// blocks into Gemini wire parts. Mixed text + tool_use / tool_result
// blocks are common on the assistant turn after a tool call;
// ordering is preserved so the wire roundtrips faithfully.
//
// toolNames collects the calls seen so far in the conversation. Gemini matches
// a result to its call by the tool's name, and a result may carry only the
// call's id: one rebuilt from a stored transcript, or one from a gateway
// client, whose tool message has no name.
func flattenMessageContent(msg providers.Message, toolNames map[string]string) ([]wirePart, error) {
	var out []wirePart
	// A tool's pictures (RFC GW §5.8) follow every function response of the
	// turn, each call's led by a text part naming it: the function responses
	// stay together, as the model's function calls were.
	var toolPictures []wirePart
	for _, c := range msg.Content {
		switch c.Type {
		case "text":
			if c.Text != "" {
				out = append(out, wirePart{Text: c.Text})
			}
		case "image":
			out = append(out, wirePart{InlineData: &wireInlineData{MimeType: c.MediaType, Data: c.Data}})
		case "tool_use":
			toolNames[c.ToolUseID] = c.ToolName
			out = append(out, wirePart{FunctionCall: &wireFunctionCall{
				Name: c.ToolName,
				Args: c.ToolInput,
			}})
		case "tool_result":
			if c.ToolName == "" {
				c.ToolName = toolNames[c.ToolUseID]
			}
			// Gemini's functionResponse expects a wrapped object;
			// loomcycle's tool_result text becomes {"content": "..."}
			// so the model sees structured JSON either way.
			respBody, err := json.Marshal(map[string]string{"content": c.Text})
			if err != nil {
				return nil, fmt.Errorf("marshal tool_result: %w", err)
			}
			out = append(out, wirePart{FunctionResponse: &wireFunctionResponse{
				Name:     c.ToolName,
				Response: respBody,
			}})
			if len(c.Images) > 0 {
				toolPictures = append(toolPictures, wirePart{Text: providers.ToolPicturesLead(c)})
				for _, im := range c.Images {
					toolPictures = append(toolPictures, wirePart{InlineData: &wireInlineData{MimeType: im.MediaType, Data: im.Data}})
				}
			}
		}
	}
	return append(out, toolPictures...), nil
}

// geminiEffortBudget translates loomcycle's effort hint into a
// thinkingBudget value. Returns -1 to mean "no thinkingConfig"
// (drivers leave the field off the wire entirely).
//
//	effort == ""     → no thinkingConfig (driver default; thinking
//	                   may still happen on 2.5 models per Gemini's
//	                   own dynamic budget — we just don't assert)
//	effort == "low"  → thinkingBudget=0 (explicitly disable)
//	effort == "medium" → thinkingBudget=2048
//	effort == "high" → thinkingBudget=8192 (or maxTokens-1024 if smaller)
//
// The "low → disable" choice mirrors Anthropic's effort=low → no
// thinking block, so operators get consistent semantics across
// providers.
func geminiEffortBudget(effort string, maxTokens int) int {
	switch effort {
	case "":
		return -1
	case "low":
		return 0
	case "medium":
		budget := 2048
		if maxTokens > 0 && budget >= maxTokens {
			budget = maxTokens - 256
			if budget <= 0 {
				return 0
			}
		}
		return budget
	case "high":
		budget := 8192
		if maxTokens > 0 && budget >= maxTokens {
			budget = maxTokens - 1024
			if budget < 1024 {
				return 0
			}
		}
		return budget
	default:
		return -1
	}
}

// --- streaming response parsing ---

type chunk struct {
	Candidates []struct {
		Content struct {
			Parts []chunkPart `json:"parts"`
			Role  string      `json:"role"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata *chunkUsage `json:"usageMetadata"`
	ModelVersion  string      `json:"modelVersion"`
	// PromptFeedback.BlockReason is set when the prompt itself was refused.
	// The answer then has no candidates, and so no finishReason.
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	// Error is a failure reported after the 200 went out; see frameError.
	Error json.RawMessage `json:"error"`
}

// chunkPart mirrors wirePart on the response side — Gemini uses the
// same union shape for input and output.
type chunkPart struct {
	Text         string `json:"text"`
	FunctionCall *struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
}

type chunkUsage struct {
	PromptTokenCount     int `json:"promptTokenCount"`
	CandidatesTokenCount int `json:"candidatesTokenCount"`
	TotalTokenCount      int `json:"totalTokenCount"`
	// CachedContentTokenCount is set when implicit caching kicks in
	// on long contexts. Maps to Usage.CacheReadTokens. It is INSIDE
	// promptTokenCount, so InputTokens is the difference (RFC IL §3.1).
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
	// ThoughtsTokenCount is the internal reasoning of a thinking model. It is
	// billed as output and is NOT inside candidatesTokenCount, so OutputTokens
	// is the sum of the two (RFC JL §4.5).
	ThoughtsTokenCount int `json:"thoughtsTokenCount"`
}

func streamEvents(stream *providers.EventStream, body io.ReadCloser, requestModel, credSource, credScopeID string, onPartial func(providers.Usage)) {
	defer body.Close()

	send := stream.Send

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	var stopReason string
	var usage *providers.Usage
	model := requestModel

	// pendingFunctionCalls accumulates tool_call parts seen in the
	// stream. Gemini emits one functionCall per chunk on a tool turn;
	// we surface them as EventToolCall after the stream ends so the
	// loop sees them in arrival order with synthesised IDs.
	type pendingCall struct {
		name string
		args json.RawMessage
	}
	var pending []pendingCall

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if string(payload) == "[DONE]" {
			break
		}
		var c chunk
		if err := json.Unmarshal(payload, &c); err != nil {
			stream.SkippedFrame(err)
			continue
		}
		if status, msg, ok := frameError(c.Error); ok {
			stream.ProviderFailed(status, msg)
			return
		}
		if c.ModelVersion != "" {
			model = c.ModelVersion
		}

		if reason := c.PromptFeedback.BlockReason; reason != "" {
			stopReason = mapStopReason(reason)
		}
		for _, cand := range c.Candidates {
			for _, p := range cand.Content.Parts {
				if p.Text != "" {
					if !send(providers.Event{Type: providers.EventText, Text: p.Text}) {
						return
					}
				}
				if p.FunctionCall != nil {
					args := p.FunctionCall.Args
					if len(args) == 0 {
						args = json.RawMessage("{}")
					}
					pending = append(pending, pendingCall{
						name: p.FunctionCall.Name,
						args: args,
					})
				}
			}
			if cand.FinishReason != "" {
				stopReason = mapStopReason(cand.FinishReason)
			}
		}

		if c.UsageMetadata != nil {
			usage = &providers.Usage{
				InputTokens:     max(c.UsageMetadata.PromptTokenCount-c.UsageMetadata.CachedContentTokenCount, 0),
				OutputTokens:    c.UsageMetadata.CandidatesTokenCount + c.UsageMetadata.ThoughtsTokenCount,
				CacheReadTokens: c.UsageMetadata.CachedContentTokenCount,
				Model:           model,
			}
			// The counts so far, for a call cut off before the stream ends
			// (Request.OnPartialUsage); the last one still rides on done.
			if onPartial != nil {
				onPartial(*usage)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		stream.ReadFailed(err)
		return
	}
	// A clean end of the body before a finishReason: the connection was closed
	// on an unfinished answer. Reported as done, the run completed on a part of
	// it. (mapStopReason never returns "".)
	if stopReason == "" {
		stream.Truncated("the response stream ended without a finishReason (the model did not finish)")
		return
	}

	// Emit accumulated function calls in arrival order. Gemini doesn't
	// issue tool_call IDs; the loop synthesises them.
	if len(pending) > 0 {
		for _, p := range pending {
			if !send(providers.Event{
				Type: providers.EventToolCall,
				ToolUse: &providers.ToolUse{
					Name:  p.name,
					Input: p.args,
				},
			}) {
				return
			}
		}
		// Function calls override "STOP" finishReason — the loop must
		// iterate, not terminate.
		if stopReason == "end_turn" {
			stopReason = "tool_use"
		}
	}

	if usage == nil {
		usage = &providers.Usage{Model: model}
	}
	// RFC AV: tag the per-call usage with which credential scope paid.
	if usage != nil {
		usage.CredentialSource = credSource
		usage.CredentialScopeID = credScopeID
	}
	send(providers.Event{
		Type:       providers.EventDone,
		StopReason: stopReason,
		Usage:      usage,
	})
}

// mapStopReason translates Gemini's finishReason vocabulary into the
// shared stop-reason vocabulary the loop branches on.
//
//	STOP, FINISH_REASON_UNSPECIFIED, (empty) → end_turn
//	MAX_TOKENS, CONTINUATION                 → max_tokens (both stop at a
//	                                           token limit before the end)
//	anything else                            → the reason lower-cased
//
// Only a natural stop is a normal end. Every other documented reason — a
// safety or policy filter, a recitation, a malformed or refused tool call, an
// unknown reason — ends the answer unfinished, and used to read as end_turn,
// so a caller took a filtered or empty answer for a finished one. They keep
// Gemini's own name, which builtin.UnfinishedStop lists. A reason added to the
// API later passes through lower-cased: visible, but a normal end until it is
// listed there.
func mapStopReason(reason string) string {
	switch reason {
	case "STOP", "FINISH_REASON_UNSPECIFIED", "":
		return "end_turn"
	case "MAX_TOKENS", "CONTINUATION":
		return "max_tokens"
	default:
		return strings.ToLower(reason)
	}
}

// --- probe + listmodels ---

// Probe checks reachability + auth by hitting GET /v1beta/models.
// Reuses fetchModels' round-trip — a single HTTP call covers both
// health and the model-list payload.
func (d *Driver) Probe(ctx context.Context) error {
	_, err := d.fetchModels(ctx)
	return err
}

// ListModels returns the wire-name list Gemini's /v1beta/models
// endpoint serves. The wire response prefixes names with "models/";
// we strip the prefix so the resolver matches against bare aliases
// (e.g. "gemini-2.0-flash") consistent with the other drivers.
func (d *Driver) ListModels(ctx context.Context) ([]string, error) {
	return d.fetchModels(ctx)
}

func (d *Driver) fetchModels(ctx context.Context) ([]string, error) {
	apiKey, _, _, err := d.resolveKey(ctx)
	if err != nil {
		return nil, err
	}
	endpoint := d.baseURL + "/models"
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build models request: %w", err)
	}
	if apiKey != "" {
		req.Header.Set("x-goog-api-key", apiKey)
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("gemini /models %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	var body struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("decode /models: %w", err)
	}
	out := make([]string, 0, len(body.Models))
	for _, m := range body.Models {
		// Strip the "models/" prefix the API uses internally.
		name := strings.TrimPrefix(m.Name, "models/")
		if name != "" {
			out = append(out, name)
		}
	}
	return out, nil
}

// sanitizeGeminiSchema transforms a JSON-Schema tool input into the
// OpenAPI-3.0 subset Gemini's function_declarations.parameters
// accepts. Without this, MCP tool schemas generated by zod-to-json-
// schema (and similar tools that produce $ref / oneOf / anyOf /
// allOf) get rejected with `400 INVALID_ARGUMENT` at deeply nested
// paths.
//
// Three transforms applied (in order):
//
//  1. Collect `$defs` + `definitions` from anywhere in the tree
//     into a flat ref-string → schema lookup.
//  2. Walk the tree:
//     - Replace any `$ref` node with the looked-up definition
//     (deep-copied; cycles emit `{}`; unresolved refs emit `{}`).
//     - Collapse `allOf: [...]` by merging each variant's
//     `properties` + `required` into the parent.
//     - Collapse `oneOf: [...]` / `anyOf: [...]` into one schema that
//     admits every variant (schemaunion.Fold), merged into the parent.
//     - Strip the keys Gemini doesn't accept on each node:
//     `additionalProperties`, `$schema`, `$id`, `$defs`,
//     `definitions`.
//  3. Put each `const` and `enum` in the one form Gemini has for
//     them (geminiValues).
//
// Best-effort: on parse failure (malformed schema), returns the
// original bytes so Gemini surfaces a clear 400 rather than the
// driver swallowing the problem.
//
// Documented in `docs/TOOLS.md`. Operators don't need to know
// which tools are Gemini-compatible — the driver does the work.
func sanitizeGeminiSchema(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return raw
	}
	defs := collectGeminiDefs(parsed)
	budget := maxGeminiSchemaNodes
	parsed = transformGeminiSchema(parsed, defs, map[string]bool{}, &budget)
	if budget < 0 {
		return raw // too large once inlined; Gemini refuses it with a clear 400
	}
	geminiValues(parsed)
	out, err := json.Marshal(parsed)
	if err != nil {
		return raw
	}
	return out
}

// collectGeminiDefs walks the schema tree and gathers every
// `$defs` and `definitions` map it finds, keyed by canonical
// JSON-pointer ref strings (`#/$defs/Foo`, `#/definitions/Bar`).
// Nested definition blocks (a sub-schema with its own `$defs`)
// are merged into the same flat namespace — zod-to-json-schema
// hoists everything to the top, but other generators don't, so
// we tolerate both shapes.
func collectGeminiDefs(node any) map[string]any {
	defs := map[string]any{}
	collectGeminiDefsInto(node, defs)
	return defs
}

func collectGeminiDefsInto(node any, defs map[string]any) {
	switch n := node.(type) {
	case map[string]any:
		if d, ok := n["$defs"].(map[string]any); ok {
			for k, v := range d {
				defs["#/$defs/"+k] = v
			}
		}
		if d, ok := n["definitions"].(map[string]any); ok {
			for k, v := range d {
				defs["#/definitions/"+k] = v
			}
		}
		for _, v := range n {
			collectGeminiDefsInto(v, defs)
		}
	case []any:
		for _, item := range n {
			collectGeminiDefsInto(item, defs)
		}
	}
}

// maxGeminiSchemaNodes bounds the nodes visited or copied for one schema. Definitions that
// each refer twice to the next double at every step, and the schema can come
// from a tenant's own MCP server. Real tools stay far below it.
const maxGeminiSchemaNodes = 200_000

// transformGeminiSchema is the workhorse: per-node, it inlines
// `$ref`, collapses combinators, strips unsupported keys, then
// recurses. `visited` carries the set of ref strings currently
// being inlined on this path — entering a ref already in the set
// breaks the cycle by emitting `{}` rather than recursing
// forever. `budget` is the number of nodes still allowed: once it is
// below zero the result is incomplete and must not be used.
func transformGeminiSchema(node any, defs map[string]any, visited map[string]bool, budget *int) any {
	if *budget--; *budget < 0 {
		return map[string]any{}
	}
	switch n := node.(type) {
	case map[string]any:
		// $ref takes precedence — replace the whole node.
		if ref, ok := n["$ref"].(string); ok {
			if visited[ref] {
				return map[string]any{}
			}
			def, found := defs[ref]
			if !found {
				return map[string]any{}
			}
			visited[ref] = true
			defer delete(visited, ref)
			return transformGeminiSchema(deepCopyJSON(def, budget), defs, visited, budget)
		}
		// Strip top-level def blocks + unsupported keys.
		delete(n, "$defs")
		delete(n, "definitions")
		delete(n, "additionalProperties")
		delete(n, "$schema")
		delete(n, "$id")
		// allOf / oneOf / anyOf: merge ALL variants' properties into
		// the parent. Gemini's OpenAPI subset can't
		// represent unions — the alternative (pick first variant)
		// silently drops every other variant's shape, which breaks
		// every Zod `z.discriminatedUnion` call once the model
		// chooses any variant past the first. Merging is lossy (which
		// field goes with which `kind` is no longer said) but keeps
		// every variant's discriminator value and payload shape.
		//
		// `mergeGeminiSchemaInto` defends against type-conflicting
		// variants (e.g. one variant `type: object`, another
		// `type: array`) by skipping the structural fields of the
		// conflicting variant.
		for _, key := range []string{"allOf", "oneOf", "anyOf"} {
			if variants, ok := n[key].([]any); ok {
				var parts []map[string]any
				for _, v := range variants {
					if sub, ok := transformGeminiSchema(v, defs, visited, budget).(map[string]any); ok {
						parts = append(parts, sub)
					}
				}
				if key != "allOf" {
					parts = []map[string]any{schemaunion.Fold(n, parts, mergeGeminiSchemaInto, geminiTypesConflict)}
				}
				for _, part := range parts {
					// The merge reads again what is required so far.
					required, _ := n["required"].([]any)
					if *budget -= len(required); *budget < 0 {
						break
					}
					mergeGeminiSchemaInto(n, part)
				}
				delete(n, key)
			}
		}
		// Recurse into remaining children.
		for k, v := range n {
			n[k] = transformGeminiSchema(v, defs, visited, budget)
		}
		return n
	case []any:
		for i := range n {
			n[i] = transformGeminiSchema(n[i], defs, visited, budget)
		}
		return n
	}
	return node
}

// geminiValues rewrites the values each schema allows into what Gemini's Schema
// has for them: an enum of strings, on a schema whose type says so. It has no
// const, and a field it does not have, like an enum of anything else, is a 400
// for the whole call. A string const becomes an enum of one value; any other
// const or enum is left out, and the type alone remains.
//
// It runs on the finished tree, after the unions are folded: the fold needs the
// values of every variant, also those that cannot be sent. It goes only where a
// schema can be, so a property named "const" or a default that holds one stays.
func geminiValues(node any) {
	schema, ok := node.(map[string]any)
	if !ok {
		return
	}
	if c, ok := schema["const"]; ok {
		delete(schema, "const")
		schema["enum"] = []any{c}
	}
	stringEnum(schema)
	props, _ := schema["properties"].(map[string]any)
	for _, p := range props {
		geminiValues(p)
	}
	geminiValues(schema["items"])
}

func stringEnum(schema map[string]any) {
	values, ok := schema["enum"].([]any)
	if !ok {
		return
	}
	for _, v := range values {
		if _, isString := v.(string); !isString {
			delete(schema, "enum")
			return
		}
	}
	if _, typed := schema["type"]; !typed {
		schema["type"] = "string"
	}
}

// mergeGeminiSchemaInto folds `src` into `dst` non-destructively:
// existing keys on `dst` win (so parent constraints aren't
// silently overwritten by a variant). `properties` maps are
// merged key-by-key; `required` slices are union-ed. That is the
// meaning of allOf; a union goes through schemaunion.Fold first.
//
// Type-conflict defense: if `dst` and `src` declare different
// `type` values (e.g. `object` vs `array`), only non-structural
// metadata from `src` is inherited. The structural fields —
// `properties`, `items`, `required` — describe the shape that
// goes WITH the type; folding them across a type boundary
// produces a schema that's MORE broken than the input (e.g.
// `type: array` with `properties: {...}` is malformed). dst's
// type wins, src's structural fields drop.
func mergeGeminiSchemaInto(dst, src map[string]any) {
	typesConflict := geminiTypesConflict(dst, src)
	structuralFields := map[string]bool{
		"properties": true,
		"items":      true,
		"required":   true,
	}
	for k, v := range src {
		if typesConflict && structuralFields[k] {
			continue
		}
		switch k {
		case "properties":
			if vmap, ok := v.(map[string]any); ok {
				dstProps, _ := dst["properties"].(map[string]any)
				if dstProps == nil {
					dstProps = map[string]any{}
					dst["properties"] = dstProps
				}
				for pk, pv := range vmap {
					if _, exists := dstProps[pk]; !exists {
						dstProps[pk] = pv
					}
				}
			}
		case "required":
			if varr, ok := v.([]any); ok {
				dstReq, _ := dst["required"].([]any)
				seen := map[string]bool{}
				for _, r := range dstReq {
					if s, ok := r.(string); ok {
						seen[s] = true
					}
				}
				for _, r := range varr {
					if s, ok := r.(string); ok && !seen[s] {
						dstReq = append(dstReq, s)
						seen[s] = true
					}
				}
				dst["required"] = dstReq
			}
		default:
			if _, exists := dst[k]; !exists {
				dst[k] = v
			}
		}
	}
}

// geminiTypesConflict reports two schemas that both have a type, and not the same
// one. A type that is not a string (the rare `type: [...]` union form) counts as
// conflicting: the schema is already in territory Gemini won't fully accept.
func geminiTypesConflict(dst, src map[string]any) bool {
	dstType, dstHas := dst["type"]
	srcType, srcHas := src["type"]
	if !dstHas || !srcHas {
		return false
	}
	ds, dok := dstType.(string)
	ss, sok := srcType.(string)
	return !dok || !sok || ds != ss
}

// deepCopyJSON returns a structural copy of a parsed JSON value
// so the inlined ref doesn't share state with the original
// definition (subsequent transforms would otherwise corrupt the
// def for any later $ref pointing at the same key). Each value copied
// is taken from budget; once that is below zero the copy is incomplete.
func deepCopyJSON(v any, budget *int) any {
	if *budget--; *budget < 0 {
		return nil
	}
	switch n := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(n))
		for k, vv := range n {
			out[k] = deepCopyJSON(vv, budget)
		}
		return out
	case []any:
		out := make([]any, len(n))
		for i, vv := range n {
			out[i] = deepCopyJSON(vv, budget)
		}
		return out
	}
	return v
}

// EnforcesStructuredOutput implements providers.ModelStructuredOutputEnforcer:
// a schema combines with function calling only on the Gemini 3 line; earlier
// models take one or the other, so a request with tools is not held there.
func (d *Driver) EnforcesStructuredOutput(model string, hasTools bool) bool {
	if !d.Capabilities().SupportsStructuredOutput {
		return false
	}
	return !hasTools || isGemini3(model)
}
