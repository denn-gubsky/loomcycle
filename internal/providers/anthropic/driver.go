// Package anthropic implements the Provider interface for Anthropic's Messages
// API. Streaming-only; we own SSE parsing so we can place cache_control
// breakpoints exactly where the loop wants them.
package anthropic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/ratelimit"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

const (
	defaultBaseURL = "https://api.anthropic.com"
	apiVersion     = "2023-06-01"
)

// Driver is the Anthropic Messages API implementation of providers.Provider.
type Driver struct {
	apiKey      string
	keySource   providers.KeySource // see providers.DriverOptions
	baseURL     string
	http        *http.Client
	idleTimeout time.Duration
	// id is the provider identity reported by ID(). Defaults to "anthropic" in
	// New(); the RFC BF driver registry sets it from DriverOptions.ID.
	id string
	// keyEnvName is the env-var NAME whose tenant/user credential overrides the
	// host key (RFC AR/AX). Defaults to "ANTHROPIC_API_KEY" in New(); a
	// config-declared api_key_env re-points it via SetKeyEnvName so a custom-id
	// anthropic provider resolves tenant overrides under its OWN var, matching
	// the var toDriverOptions already sourced the host key from.
	keyEnvName string
	// capsPatch is an optional operator override applied inside Capabilities()
	// (RFC BF). Nil = advertise the driver defaults.
	capsPatch *providers.CapabilityPatch
	// auth authenticates the operator's calls instead of apiKey (RFC EM). Nil
	// = apiKey.
	auth providers.RequestAuth
}

// setAPIKey sends k the way the Messages API takes a key; Bedrock's
// /anthropic route takes a Bedrock key the same way.
func setAPIKey(r *http.Request, k string) { r.Header.Set("x-api-key", k) }

// New constructs a Driver. baseURL may be empty for the default endpoint.
// streamOpts controls the per-stream timeouts; zero values resolve to
// streamhttp.Default*. When httpClient is nil, a fresh streaming client
// honoring streamOpts.HeaderTimeout is built.
func New(apiKey, baseURL string, streamOpts streamhttp.Options, httpClient *http.Client) *Driver {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	streamOpts = streamOpts.Resolve()
	if httpClient == nil {
		httpClient = streamhttp.NewClient(streamOpts.HeaderTimeout)
	}
	return &Driver{apiKey: apiKey, baseURL: baseURL, http: httpClient, idleTimeout: streamOpts.IdleTimeout, id: "anthropic", keyEnvName: "ANTHROPIC_API_KEY"}
}

func (d *Driver) ID() string { return d.id }

// SetKeyEnvName overrides the env-var name whose tenant/user credential shadows
// the host key (RFC AR). New() defaults it to ANTHROPIC_API_KEY; the RFC BF
// registry factory forwards a config-declared api_key_env through here so a
// custom-id anthropic provider's tenant overrides resolve under the SAME var the
// host key was read from.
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
// credential scope it came from. A tenant/user credential named
// ANTHROPIC_API_KEY overrides the operator's host key (RFC AR); source is
// "operator" when none did. The source/scopeID ride the per-call Usage so the
// server can attribute spend (RFC AV). RFC AX: a RESTRICTED run with no override
// gets ErrOperatorKeyForbidden instead of the host key — Call aborts on it.
// A model list (fetchModels) is read with the same key: the background probe's
// ctx names no caller, so it reads the operator's.
func (d *Driver) resolveKey(ctx context.Context) (key, source, scopeID string, err error) {
	return providers.ResolveKeyFrom(ctx, d.keySource, d.keyEnvName, d.apiKey)
}

// KeyEnvName reports the env-var name whose tenant/user credential can key this
// provider (RFC AX Layer-1 routing). Same var resolveKey resolves.
func (d *Driver) KeyEnvName() string { return d.keyEnvName }

func (d *Driver) Capabilities() providers.Capabilities {
	return d.capsPatch.Apply(providers.Capabilities{
		NativePromptCache: true,
		ParallelToolCalls: true,
		Streaming:         true,
		MaxContextTokens:  200_000,
		SupportsThinking:  true,
		SupportsEffort:    true,
		MaxTemperature:    1,
		SupportsVision:    true, // per-model refined by anthropicSupportsVision
		// Request.Documents as `document` blocks: the transcription path's
		// OCR call only (see buildRequestBody).
		SupportsDocumentInput: true,
		// Per-REQUEST refined in buildRequestBody: a forced choice is rejected
		// when an extended-thinking block rides along, which depends on the
		// call's effort hint and so cannot be answered here.
		SupportsToolChoice: true,
		// output_config.format: every current model (Fable, Mythos, Opus 5/5.5,
		// Opus 4.5-4.8, Sonnet 4.5+, Haiku 4.5). The grammar applies to the
		// final text only, so tools may ride along.
		SupportsStructuredOutput: true,
		StructuredOutputNative:   true,
	})
}

// Call sends the request and returns a channel of Events. The channel is
// closed when the stream ends (clean or error). Cancel ctx to abort.
//
// 429 retry: if Anthropic rate-limits the request, ratelimit.Do honours
// the Retry-After header (or the exponential fallback) and re-sends the
// same body bytes — preserving the full conversation history, tool
// definitions, system blocks, and cache_control breakpoints. The agent
// loop sees no failure on a transient rate-limit; it just observes a
// longer round-trip.
func (d *Driver) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	body, err := buildRequestBody(req)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	// streamCtx is a cancellable child of ctx. Its cancel is passed to
	// streamhttp.WrapBody so an idle body read can interrupt the
	// in-flight HTTP request. The streaming goroutine releases the ctx
	// via deferred cancel; the wrap may have called cancel earlier
	// (idempotent).
	streamCtx, cancelStream := context.WithCancelCause(ctx)

	// RFC AR/AV: resolve the key + its owning scope ONCE per call (not per retry
	// attempt) so the header uses it and the source rides the per-call Usage.
	// RFC AX: a restricted run with no override refuses here (never the host key).
	apiKey, credSource, credScopeID, err := d.resolveKey(ctx)
	if err != nil {
		cancelStream(nil)
		return nil, err
	}

	attempt := func(attemptCtx context.Context) (*http.Response, error) {
		// v0.10.0 OTEL: one loomcycle.provider.call span per attempt.
		// Retries surface as separate sibling spans so operators see
		// retry latency in the run timeline.
		spanCtx, span := lcotel.RecordProviderCall(attemptCtx, lcotel.ProviderCallAttrs{
			Provider: "anthropic",
			Model:    req.Model,
			Effort:   req.Effort,
		})
		defer span.End()
		// Build a fresh request each attempt — http.Request.Body is
		// consumed by Do, so a single Reader can't be reused.
		build := func() (*http.Request, error) {
			r, err := http.NewRequestWithContext(spanCtx, "POST", d.baseURL+"/v1/messages", bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "text/event-stream")
			r.Header.Set("anthropic-version", apiVersion)
			return r, nil
		}
		var resp *http.Response
		var err error
		if d.auth != nil && credSource == "operator" {
			// RFC EM: the operator's own call authenticates with AWS
			// credentials. A tenant's stored key (credSource is its scope)
			// is still sent as a key, below.
			resp, err = providers.DoWithAuth(d.http, d.auth, body, build, setAPIKey)
		} else {
			var httpReq *http.Request
			if httpReq, err = build(); err == nil {
				setAPIKey(httpReq, apiKey)
				resp, err = d.http.Do(httpReq)
			}
		}
		lcotel.SetProviderResponse(span, resp, err)
		return resp, err
	}

	resp, err := ratelimit.Do(streamCtx, ratelimit.Config{
		Provider:    "anthropic",
		ParseHeader: ratelimit.AnthropicRetryAfter,
		OnEvent:     req.OnEvent,
	}, attempt)
	if err != nil {
		cancelStream(nil)
		// ctx errors aren't HTTP errors — propagate as-is so the loop's
		// errors.Is(ctx.Err()) checks aren't masked by the "http:" prefix.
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
		return nil, providers.WithKeySource(fmt.Errorf("anthropic %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody))), credSource)
	}

	resp.Body = streamhttp.WrapBody(resp.Body, d.idleTimeout, cancelStream)

	out := make(chan providers.Event, 16)
	go func() {
		defer cancelStream(nil)
		defer close(out)
		stream := providers.NewEventStream(ctx, streamCtx, d.id, out)
		defer stream.Recover(req.Model)
		streamEvents(stream, resp.Body, credSource, credScopeID, req.OnPartialUsage)
	}()
	return out, nil
}

// --- request marshalling ---

type wireRequest struct {
	Model       string               `json:"model"`
	MaxTokens   int                  `json:"max_tokens"`
	System      []wireSystemBlock    `json:"system,omitempty"`
	Messages    []wireMessage        `json:"messages"`
	Tools       []providers.ToolSpec `json:"tools,omitempty"`
	Temperature *float64             `json:"temperature,omitempty"`
	// Sampling knobs Anthropic's Messages API accepts. top_k is Anthropic-
	// native; frequency/presence_penalty + seed are NOT Anthropic params, so
	// they're intentionally absent here (dropped). Temperature + top_p are also
	// dropped when Thinking is attached (the API rejects temperature!=1 then).
	TopP   *float64 `json:"top_p,omitempty"`
	TopK   *int     `json:"top_k,omitempty"`
	Stop   []string `json:"stop_sequences,omitempty"`
	Stream bool     `json:"stream"`
	// Thinking opts the request into Anthropic's extended-thinking
	// surface. Only sent when the agent declared an effort hint AND
	// the model is reasoning-capable (sonnet/opus, NOT haiku). When
	// the field is nil it's omitted from the wire — non-reasoning
	// models would 400 on its presence.
	Thinking *wireThinking `json:"thinking,omitempty"`
	// OutputConfig carries effort on models whose reasoning depth is set by
	// effort rather than by a thinking budget (see anthropicModelRules).
	OutputConfig *wireOutputConfig `json:"output_config,omitempty"`
	// ToolChoice constrains which tool the model may call (RFC DG). Omitted
	// unless the caller asked for it, so an unopted body is byte-identical.
	ToolChoice *wireToolChoice `json:"tool_choice,omitempty"`
}

type wireOutputConfig struct {
	Effort string `json:"effort,omitempty"`
	// Format constrains the final text to a JSON schema (RFC DI). It rides in
	// the same object as effort; there is no schema name on this API.
	Format *wireOutputFormat `json:"format,omitempty"`
}

type wireOutputFormat struct {
	Type   string          `json:"type"` // "json_schema"
	Schema json.RawMessage `json:"schema"`
}

// wireToolChoice is Anthropic's shape: {"type":"auto"|"any"|"tool"|"none"}
// with `name` only on "tool".
type wireToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

// anthropicToolChoice maps loomcycle's neutral vocabulary onto Anthropic's.
// nil = send nothing, which is the API's own default of "auto" when tools are
// present and "none" when they are not.
func anthropicToolChoice(tc providers.ToolChoice) *wireToolChoice {
	switch tc.Mode {
	case providers.ToolChoiceNone:
		return &wireToolChoice{Type: "none"}
	case providers.ToolChoiceRequired:
		return &wireToolChoice{Type: "any"}
	case providers.ToolChoiceTool:
		if tc.Name == "" {
			return nil
		}
		return &wireToolChoice{Type: "tool", Name: tc.Name}
	default:
		return nil
	}
}

// wireThinking is Anthropic's extended-thinking opt-in: either
// {"type":"enabled","budget_tokens":N} (budget ≥ 1024, < MaxTokens) on
// models that still take a budget, or {"type":"adaptive"} on those that
// only reason adaptively. We never send a disabled form; "no thinking" =
// field omitted entirely.
type wireThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type wireSystemBlock struct {
	Type         string            `json:"type"` // "text"
	Text         string            `json:"text"`
	CacheControl *wireCacheControl `json:"cache_control,omitempty"`
}

type wireCacheControl struct {
	Type string `json:"type"` // "ephemeral"
	// TTL is "1h" or omitted (the API's 5m default), so a 5m breakpoint is
	// the bytes it was before RFC IL.
	TTL string `json:"ttl,omitempty"`
}

type wireMessage struct {
	Role    string             `json:"role"`
	Content []wireContentBlock `json:"content"`
}

type wireContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	// Content is a tool_result's answer: a string, or — when the tool
	// returned pictures (RFC GW §5.8) — a []wireContentBlock of text and
	// image blocks. Nil (omitted) for an empty text answer, as before.
	Content any              `json:"content,omitempty"`
	IsError bool             `json:"is_error,omitempty"`
	Source  *wireImageSource `json:"source,omitempty"` // type == "image" (RFC AT) or "document" (out-of-band PDF)
	// Thinking + Signature carry an extended-thinking block replayed on a
	// tool-use continuation (type == "thinking"). Anthropic verifies Signature
	// against Thinking and 400s on a mismatch or a missing block, so both are
	// sent together and only when both are present.
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	// CacheControl is a prompt-cache breakpoint at the end of this block
	// (RFC IL §3.2); placeBreakpoints sets it, nothing else does.
	CacheControl *wireCacheControl `json:"cache_control,omitempty"`

	// callerCacheable is the caller's own Cacheable flag on the block it came
	// from, which placeBreakpoints honours when a slot is free. Never sent.
	callerCacheable bool
}

// wireImageSource is Anthropic's inline base64 image source block:
// {"type":"base64","media_type":"image/png","data":"<base64>"}.
type wireImageSource struct {
	Type      string `json:"type"` // always "base64" (no URL form — RFC AT §6)
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

func buildRequestBody(req providers.Request) ([]byte, error) {
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		// 8192 picked over the previous 4096: haiku-4-5/sonnet-4-6
		// both support up to 64k output, and 4096 was empirically
		// truncating verdict-batch agents (~12k chars output ≈ 4k
		// tokens). 8k is still conservative — agents that need more
		// can set max_tokens: NN explicitly in their YAML.
		maxTokens = 8192
	}

	w := wireRequest{
		Model:     req.Model,
		MaxTokens: maxTokens,
		// Flatten any top-level oneOf/anyOf/allOf in a tool's input_schema
		// — Anthropic rejects those (e.g. a Zod discriminatedUnion at the
		// root of an MCP tool). No-op for schemas without a top-level
		// combinator. See schema.go.
		Tools:       sanitizeAnthropicTools(req.Tools),
		Temperature: req.Temperature,
		TopP:        req.TopP,
		TopK:        req.TopK,
		Stop:        req.Stop,
		Stream:      true, // we always stream
	}

	// Translate the agent's effort hint to Anthropic's extended-
	// thinking block when the model is reasoning-capable. haiku
	// models don't support extended thinking — sending the field
	// would 400 — so we gate on the model name. The decision table:
	//
	//   effort == ""     → no thinking field (driver default)
	//   model is haiku   → no thinking field (model can't think)
	//   effort == "low"  → no thinking field (low maps to "skip")
	//   effort == "med"  → thinking{enabled, budget=2048}
	//   effort == "high" → thinking{enabled, budget=8192}
	//
	// "low" intentionally maps to "no thinking" rather than "low
	// budget" because Anthropic's spec requires budget ≥ 1024 and
	// we want the operator's "low effort" intent to mean "answer
	// fast, don't reason" — the cheapest behaviour the wire
	// supports. Medium and high pick conservative budgets that
	// fit comfortably under the default 8192 max_tokens.
	rules := anthropicModelRules(req.Model)
	if rules.adaptiveOnly {
		applyAdaptiveEffort(&w, req.Effort)
	} else if budget := anthropicEffortBudget(req.Effort, req.Model); budget > 0 {
		// Anthropic requires budget < max_tokens. When the requested
		// budget would equal or exceed max_tokens, leave a 1024-token
		// response margin (matches Anthropic's stated 1024 minimum
		// for the budget itself — symmetric headroom on both sides
		// of the split). Floor the result at 1024; if max_tokens is
		// too small to satisfy that, skip thinking rather than send
		// an invalid request.
		if budget >= maxTokens {
			budget = maxTokens - 1024
		}
		if budget >= 1024 {
			w.Thinking = &wireThinking{Type: "enabled", BudgetTokens: budget}
		}
	}

	// Anthropic rejects temperature/top_p != default when an extended-thinking
	// block is attached (the API requires temperature=1 with thinking). An
	// agent that sets BOTH effort and a custom temperature would hard-400, so
	// drop the sampling overrides for this call and log the conflict (mirrors
	// the "effort dropped" signal) — thinking wins, since the operator opted
	// into reasoning. Only fires for the misconfigured both-set case.
	//
	// Models that reason adaptively reject non-default sampling outright,
	// thinking or not, so there the knobs never reach the wire.
	if rules.adaptiveOnly && (w.Temperature != nil || w.TopP != nil || w.TopK != nil) {
		slog.Warn("anthropic: dropped temperature/top_p/top_k — the model rejects non-default sampling; "+
			"tune it with effort instead", "model", req.Model)
		w.Temperature = nil
		w.TopP = nil
		w.TopK = nil
	}
	if w.Thinking != nil && (w.Temperature != nil || w.TopP != nil) {
		slog.Warn("anthropic: dropped temperature/top_p — incompatible with extended thinking (effort); "+
			"set effort OR temperature, not both", "model", req.Model)
		w.Temperature = nil
		w.TopP = nil
	}

	// RFC DI: the answer's schema, beside effort in output_config.
	if req.OutputFormat != nil && !anthropicModelRules(req.Model).noStructuredOutput {
		if w.OutputConfig == nil {
			w.OutputConfig = &wireOutputConfig{}
		}
		w.OutputConfig.Format = &wireOutputFormat{Type: "json_schema", Schema: anthropicSchema(req.OutputFormat.Schema)}
	}

	// RFC DG. Mapped here rather than at the call site so the "auto" case never
	// touches the body at all.
	w.ToolChoice = anthropicToolChoice(req.ToolChoice)
	// ⚠️ A FORCED CHOICE AND MANUAL EXTENDED THINKING CANNOT BOTH BE SENT.
	// Anthropic returns 400 for tool_choice any/tool when thinking is enabled,
	// and this driver attaches thinking whenever the agent declared an effort
	// hint on a reasoning-capable model — so the pair is reachable from
	// ordinary configuration, not just a mistake.
	//
	// Thinking wins, for the same reason it wins over temperature above: the
	// operator opted into reasoning explicitly, while a forced choice is an
	// optimisation of a contract the prompt already carries. Dropped and
	// logged rather than errored, so an effort-bearing agent keeps running.
	// "none" survives — the API accepts it under thinking.
	//
	// Only MANUAL (budgeted) thinking conflicts: adaptive thinking accepts a
	// forced choice on the Claude API.
	if w.Thinking != nil && w.Thinking.Type == "enabled" && w.ToolChoice != nil && w.ToolChoice.Type != "none" {
		slog.Warn("anthropic: dropped tool_choice — incompatible with extended thinking (effort); "+
			"the model is asked for the tool in the prompt instead", "tool_choice", w.ToolChoice.Type, "model", req.Model)
		w.ToolChoice = nil
	}
	// Some models refuse a forced choice under any configuration. Same
	// treatment: drop it and let the prompt carry the instruction, so a run
	// that forces a tool (the stateful loop's emit_state) keeps working on
	// them instead of failing every call with a 400.
	if rules.noForcedChoice && w.ToolChoice != nil && w.ToolChoice.Type != "none" {
		slog.Warn("anthropic: dropped tool_choice — the model does not accept a forced tool choice; "+
			"the model is asked for the tool in the prompt instead", "tool_choice", w.ToolChoice.Type, "model", req.Model)
		w.ToolChoice = nil
	}
	// The forced choice is kept here (the run asked for that tool) and thinking
	// is turned off for this call only; a call that does not force a tool keeps
	// its adaptive thinking and effort.
	if rules.forcedChoiceNeedsThinkingOff && w.ToolChoice != nil && w.ToolChoice.Type != "none" {
		if w.Thinking != nil {
			slog.Warn("anthropic: dropped thinking (effort) — this model accepts a forced tool_choice only with thinking disabled",
				"tool_choice", w.ToolChoice.Type, "model", req.Model)
		}
		w.Thinking = &wireThinking{Type: "disabled"}
	}

	// Which system blocks are cacheable is recorded here; placeBreakpoints
	// marks the last of them once the messages are built.
	var cacheableSystem []bool
	for _, sb := range req.System {
		if sb.Type != "text" && sb.Type != "" {
			continue // unsupported system block type
		}
		w.System = append(w.System, wireSystemBlock{Type: "text", Text: sb.Text})
		cacheableSystem = append(cacheableSystem, sb.Cacheable)
	}

	// Refuse an image to a text-only Claude model before the call — a clear
	// error beats Anthropic's opaque 400 (RFC AT §4.4/§5.1). The loop's coarse
	// gate only knows the provider supports vision; per-model nuance lives here.
	if providers.RequestHasImage(req) && !anthropicSupportsVision(req.Model) {
		return nil, fmt.Errorf("anthropic model %q does not support image input", req.Model)
	}

	// A PDF reaches the model only through Request.Documents, which the
	// transcription path sets and the loop never does. A document block inside
	// a message is refused rather than serialised: no content path that feeds
	// messages (a user turn, a replayed transcript, a tool result) may carry
	// one, so one here is a bug or an injection, never an intended PDF.
	for _, m := range req.Messages {
		for _, c := range m.Content {
			if c.Type == "document" {
				return nil, errors.New("anthropic: a document block is not accepted in a conversation message")
			}
		}
	}
	docs, err := documentBlocks(req.Documents)
	if err != nil {
		return nil, err
	}

	for _, m := range req.Messages {
		wm := wireMessage{Role: m.Role}
		if len(docs) > 0 && m.Role == "user" {
			// Before the instruction, as the Messages API recommends for a
			// document the prompt is about. Only the first user message.
			wm.Content = append(wm.Content, docs...)
			docs = nil
		}
		// Replay the assistant turn's extended-thinking block FIRST. When
		// extended thinking is enabled and the turn used tools, Anthropic
		// requires the prior assistant message to start with its thinking
		// block, seal included — else the tool-use continuation 400s with "a
		// final assistant message must start with a thinking block". The loop
		// stamps Reasoning (thinking text) + ReasoningSignature onto the
		// Message from EventDone; both must be present to reconstruct a block
		// the API will accept (a bare/unsigned block 400s differently).
		if m.Role == "assistant" && m.Reasoning != "" && m.ReasoningSignature != "" {
			wm.Content = append(wm.Content, wireContentBlock{
				Type:      "thinking",
				Thinking:  m.Reasoning,
				Signature: m.ReasoningSignature,
			})
		}
		for _, c := range m.Content {
			wb := toWireBlock(c)
			wb.callerCacheable = c.Cacheable
			wm.Content = append(wm.Content, wb)
		}
		w.Messages = append(w.Messages, wm)
	}

	if len(docs) > 0 {
		return nil, errors.New("anthropic: request documents need a user message to carry them")
	}

	placeBreakpoints(&w, cacheableSystem, req.PromptCache)
	return json.Marshal(w)
}

// documentBlocks is Request.Documents as `document` blocks with a base64
// source. Only a PDF: the block's other source types (text, content, URL) are
// not ones the transcription path produces, and a URL would have the provider
// fetch on the runtime's behalf.
func documentBlocks(in []providers.DocumentInput) ([]wireContentBlock, error) {
	var out []wireContentBlock
	for i, d := range in {
		if d.MediaType != "application/pdf" {
			return nil, fmt.Errorf("anthropic: request document %d is %q; only application/pdf is sent", i, d.MediaType)
		}
		if d.Data == "" {
			return nil, fmt.Errorf("anthropic: request document %d is empty", i)
		}
		out = append(out, wireContentBlock{Type: "document", Source: &wireImageSource{
			Type: "base64", MediaType: d.MediaType, Data: d.Data,
		}})
	}
	return out, nil
}

func toWireBlock(c providers.ContentBlock) wireContentBlock {
	switch c.Type {
	case "tool_use":
		return wireContentBlock{
			Type:  "tool_use",
			ID:    c.ToolUseID,
			Name:  c.ToolName,
			Input: c.ToolInput,
		}
	case "tool_result":
		return wireContentBlock{
			Type:      "tool_result",
			ToolUseID: c.ToolUseID,
			Content:   toolResultContent(c),
			IsError:   c.IsError,
		}
	case "image":
		return wireContentBlock{Type: "image", Source: &wireImageSource{
			Type:      "base64",
			MediaType: c.MediaType,
			Data:      c.Data,
		}}
	default: // "text"
		return wireContentBlock{Type: "text", Text: c.Text}
	}
}

// toolResultContent is a tool_result's content: its text as a string, as it
// always was, or — when the tool returned pictures — an array of a text block
// and one image block per picture, the form Anthropic takes images in a tool
// result. An empty text gets no block: Anthropic refuses an empty text block.
func toolResultContent(c providers.ContentBlock) any {
	if len(c.Images) == 0 {
		if c.Text == "" {
			return nil
		}
		return c.Text
	}
	blocks := make([]wireContentBlock, 0, len(c.Images)+1)
	if c.Text != "" {
		blocks = append(blocks, wireContentBlock{Type: "text", Text: c.Text})
	}
	for _, im := range c.Images {
		blocks = append(blocks, wireContentBlock{Type: "image", Source: &wireImageSource{
			Type: "base64", MediaType: im.MediaType, Data: im.Data,
		}})
	}
	return blocks
}

// anthropicSupportsVision reports whether the named Claude model accepts image
// input. Every modern Claude family (3 / 3.5 / 3.7 / 4.x) is multimodal; the
// genuinely text-only legacy families are claude-2 and claude-instant. An
// unknown model defaults to supported — a wrong guess surfaces as a provider
// 400, not a silent drop (RFC AT §7). Capabilities() takes no model arg, so
// this is the per-model affordance (mirrors anthropicEffortBudget).
func anthropicSupportsVision(model string) bool {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "claude-2"), strings.Contains(m, "claude-instant"):
		return false
	default:
		return true
	}
}

// SupportsVisionFor implements providers.VisionModelChecker with the same
// per-model rule the call-time refusal uses.
func (d *Driver) SupportsVisionFor(model string) bool {
	return anthropicSupportsVision(model)
}

// --- SSE parsing ---
//
// Anthropic streams a sequence of events. We care about:
//   - message_start          : carries the resolved model alias (e.g.
//                              `claude-haiku-4-5-20251001`); needed so
//                              the SSE Usage event can carry model and
//                              the consumer can price the run.
//   - content_block_start    : begins a text or tool_use block
//   - content_block_delta    : text_delta or input_json_delta
//   - content_block_stop     : finalize current block (emit tool_call if tool_use)
//   - message_delta          : carries stop_reason + cumulative usage
//   - message_stop           : end of stream
//   - error                  : provider-side error
//
// Other event types are ignored.

type sseFrame struct {
	event string
	data  []byte
}

func streamEvents(stream *providers.EventStream, body io.ReadCloser, credSource, credScopeID string, onPartial func(providers.Usage)) {
	defer body.Close()

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	var current pendingBlock
	var stopReason string
	var usage *providers.Usage
	// Accumulate the extended-thinking block (text + its signature_delta seal)
	// so EventDone can carry them for the next-turn replay Anthropic requires
	// on tool-use continuations. Standard (non-interleaved) thinking emits one
	// block per assistant turn, so a single text buffer + signature suffices.
	var reasoning strings.Builder
	var signature string
	// Resolved model alias from message_start. Anthropic sometimes
	// returns a date-suffixed alias (`claude-haiku-4-5-20251001`)
	// distinct from the request alias (`claude-haiku-4-5`); capture
	// the wire value so downstream pricing matches what was billed.
	var model string

	var end streamEnd
	var frame sseFrame
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			// dispatch frame
			if frame.event != "" || len(frame.data) > 0 {
				if frame.event == "message_start" && onPartial != nil {
					reportStartUsage(frame.data, onPartial)
				}
				if !processFrame(stream, frame, &current, &stopReason, &model, &usage, &reasoning, &signature, &end) {
					return
				}
			}
			frame = sseFrame{}
			continue
		}
		if bytes.HasPrefix(line, []byte("event:")) {
			frame.event = strings.TrimSpace(string(line[len("event:"):]))
		} else if bytes.HasPrefix(line, []byte("data:")) {
			frame.data = bytes.TrimSpace(line[len("data:"):])
		}
	}
	if err := scanner.Err(); err != nil {
		stream.ReadFailed(err)
		return
	}
	// A clean end of the body before either finish marker: the connection was
	// closed on an unfinished answer. Reported as done, the run completed on a
	// part of it.
	if stopReason == "" && !end.stopped {
		stream.Truncated("anthropic: the response stream ended without a stop_reason or message_stop (the model did not finish)")
		return
	}
	// message_stop alone, from a gateway that leaves the reason out.
	if stopReason == "" {
		stopReason = "end_turn"
		if end.toolCall {
			stopReason = "tool_use"
		}
	}
	// Final done event with stop_reason + usage + the accumulated thinking
	// block (Reasoning text + Signature) for the loop to stamp onto the
	// assistant Message — Anthropic replays it on the tool-use continuation.
	// RFC AV: tag the per-call usage with which credential scope paid.
	if usage != nil {
		usage.CredentialSource = credSource
		usage.CredentialScopeID = credScopeID
	}
	stream.Send(providers.Event{
		Type:               providers.EventDone,
		StopReason:         stopReason,
		Usage:              usage,
		Reasoning:          reasoning.String(),
		ReasoningSignature: signature,
	})
}

type pendingBlock struct {
	kind      string // "text" | "tool_use"
	toolID    string
	toolName  string
	toolInput strings.Builder
}

// reportStartUsage hands message_start's usage to onPartial: the prompt's
// token counts, known before any output. A call cut off before message_delta
// (a cancel, a mid-stream error) reports nothing else, and its caller counts
// it by estimate from these (Request.OnPartialUsage). Never the final report:
// message_delta's cumulative usage still rides on EventDone.
func reportStartUsage(data []byte, onPartial func(providers.Usage)) {
	var ev struct {
		Message struct {
			Model string `json:"model"`
			Usage struct {
				InputTokens         int `json:"input_tokens"`
				OutputTokens        int `json:"output_tokens"`
				CacheCreationTokens int `json:"cache_creation_input_tokens"`
				CacheReadTokens     int `json:"cache_read_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return
	}
	u := ev.Message.Usage
	if u.InputTokens+u.CacheCreationTokens+u.CacheReadTokens == 0 {
		return
	}
	onPartial(providers.Usage{
		InputTokens:         u.InputTokens,
		OutputTokens:        u.OutputTokens,
		CacheCreationTokens: u.CacheCreationTokens,
		CacheReadTokens:     u.CacheReadTokens,
		Model:               ev.Message.Model,
	})
}

// wireUsage is a message's usage as message_start and message_delta carry
// it. Every field is a pointer so a merge tells "absent" from 0.
type wireUsage struct {
	InputTokens         *int `json:"input_tokens"`
	OutputTokens        *int `json:"output_tokens"`
	CacheCreationTokens *int `json:"cache_creation_input_tokens"`
	CacheReadTokens     *int `json:"cache_read_input_tokens"`
	// CacheCreation splits the write by TTL; the two are priced differently.
	CacheCreation *struct {
		Ephemeral5m *int `json:"ephemeral_5m_input_tokens"`
		Ephemeral1h *int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

// mergeInto overwrites dst's fields with the ones w carries. The TTL split is
// kept consistent with CacheCreationTokens: without a reported split the
// whole write is the 5-minute kind (the default TTL).
func (w *wireUsage) mergeInto(dst *providers.Usage) {
	set := func(dst *int, v *int) {
		if v != nil {
			*dst = *v
		}
	}
	set(&dst.InputTokens, w.InputTokens)
	set(&dst.OutputTokens, w.OutputTokens)
	set(&dst.CacheCreationTokens, w.CacheCreationTokens)
	set(&dst.CacheReadTokens, w.CacheReadTokens)
	if cc := w.CacheCreation; cc != nil {
		set(&dst.CacheCreation5m, cc.Ephemeral5m)
		set(&dst.CacheCreationLong, cc.Ephemeral1h)
	}
	if dst.CacheCreation5m+dst.CacheCreationLong != dst.CacheCreationTokens {
		dst.CacheCreationLong = min(dst.CacheCreationLong, dst.CacheCreationTokens)
		dst.CacheCreation5m = dst.CacheCreationTokens - dst.CacheCreationLong
	}
}

// errorTypeStatus is the HTTP status each error type stands for
// (platform.claude.com/docs/en/api/errors). An error frame inside a 200 stream
// carries only the type. A type that is not listed has status 0: unknown.
var errorTypeStatus = map[string]int{
	"invalid_request_error": 400,
	"authentication_error":  401,
	"billing_error":         402,
	"permission_error":      403,
	"not_found_error":       404,
	"conflict_error":        409,
	"request_too_large":     413,
	"rate_limit_error":      429,
	"api_error":             500,
	"timeout_error":         504,
	"overloaded_error":      529,
}

// streamEnd is what processFrame saw that says how the message ended.
type streamEnd struct {
	stopped  bool // message_stop arrived
	toolCall bool // a tool call was sent
}

// processFrame returns false when the stream is over: the caller is gone, or
// the provider reported an error, which is the terminal event. All other paths
// return true.
func processFrame(
	stream *providers.EventStream,
	f sseFrame,
	current *pendingBlock,
	stopReason *string,
	model *string,
	usage **providers.Usage,
	reasoning *strings.Builder,
	signature *string,
	end *streamEnd,
) bool {
	send := stream.Send
	switch f.event {
	case "message_start":
		// Anthropic's message_start carries the full Message object:
		// the resolved model alias and the usage message_delta later
		// merges into (below).
		var ev struct {
			Message struct {
				Model string     `json:"model"`
				Usage *wireUsage `json:"usage"`
			} `json:"message"`
		}
		if err := json.Unmarshal(f.data, &ev); err != nil {
			return true
		}
		if ev.Message.Model != "" {
			*model = ev.Message.Model
		}
		// message_start's usage holds the prompt's counts (input and cache).
		// It is the base message_delta merges into, so a delta that reports
		// only output_tokens keeps them (RFC IL §3.1).
		if ev.Message.Usage != nil {
			base := &providers.Usage{Model: *model}
			ev.Message.Usage.mergeInto(base)
			*usage = base
		}

	case "content_block_start":
		var ev struct {
			ContentBlock struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			} `json:"content_block"`
		}
		if err := json.Unmarshal(f.data, &ev); err != nil {
			return true
		}
		current.kind = ev.ContentBlock.Type
		current.toolID = ev.ContentBlock.ID
		current.toolName = ev.ContentBlock.Name
		current.toolInput.Reset()
		// tool_use can ship initial input bytes inline (rare for streaming)
		if len(ev.ContentBlock.Input) > 0 && string(ev.ContentBlock.Input) != "{}" {
			current.toolInput.Write(ev.ContentBlock.Input)
		}

	case "content_block_delta":
		var ev struct {
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		if err := json.Unmarshal(f.data, &ev); err != nil {
			return true
		}
		switch ev.Delta.Type {
		case "text_delta":
			if !send(providers.Event{Type: providers.EventText, Text: ev.Delta.Text}) {
				return false
			}
		case "thinking_delta":
			// Anthropic extended-thinking chunks. Surfaced live as
			// EventThinking so consumers can render the trace independently of
			// EventText, AND accumulated so EventDone can carry the full
			// thinking text for the next-turn replay (below).
			reasoning.WriteString(ev.Delta.Thinking)
			if !send(providers.Event{Type: providers.EventThinking, Text: ev.Delta.Thinking}) {
				return false
			}
		case "signature_delta":
			// The cryptographic seal of the thinking block. Not user-visible
			// content, but REQUIRED to replay the block on a tool-use
			// continuation — Anthropic 400s without it. Captured for EventDone.
			*signature = ev.Delta.Signature
		case "input_json_delta":
			current.toolInput.WriteString(ev.Delta.PartialJSON)
		}

	case "content_block_stop":
		if current.kind == "tool_use" {
			input := json.RawMessage(current.toolInput.String())
			if len(input) == 0 {
				input = json.RawMessage("{}")
			}
			if !send(providers.Event{
				Type: providers.EventToolCall,
				ToolUse: &providers.ToolUse{
					ID:    current.toolID,
					Name:  current.toolName,
					Input: input,
				},
			}) {
				return false
			}
			end.toolCall = true
		}
		current.kind = ""
		current.toolInput.Reset()

	case "message_delta":
		var ev struct {
			Delta struct {
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
			Usage wireUsage `json:"usage"`
		}
		if err := json.Unmarshal(f.data, &ev); err != nil {
			return true
		}
		if ev.Delta.StopReason != "" {
			*stopReason = ev.Delta.StopReason
		}
		// usage in message_delta is final cumulative, but a field it leaves
		// out (older API versions and some proxies send only output_tokens)
		// keeps message_start's value instead of reading as 0.
		// Model comes from message_start (captured into *model above);
		// without it the consumer can't price the run.
		merged := &providers.Usage{}
		if *usage != nil {
			*merged = **usage
		}
		ev.Usage.mergeInto(merged)
		merged.Model = *model
		*usage = merged

	case "message_stop":
		end.stopped = true

	case "error":
		var ev struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(f.data, &ev); err != nil {
			stream.ProviderFailed(0, "anthropic stream error (unparseable)")
			return false
		}
		stream.ProviderFailed(errorTypeStatus[ev.Error.Type], ev.Error.Type+": "+ev.Error.Message)
		return false
	}
	return true
}

// Probe checks reachability + auth by hitting GET /v1/models with a short
// deadline. Returns nil iff the response is 200 OK. The shared
// implementation with ListModels does the same round-trip; we keep them
// separate so callers that only need health-check don't pay the JSON
// decode cost.
func (d *Driver) Probe(ctx context.Context) error {
	_, err := d.fetchModels(ctx)
	return err
}

// ListModels returns the wire aliases Anthropic currently exposes (the
// `data[].id` array from /v1/models). Used by the resolver's startup
// + periodic probe to populate the Listed flag in ModelStatus.
func (d *Driver) ListModels(ctx context.Context) ([]string, error) {
	return d.fetchModels(ctx)
}

// anthropicRules is what a model family refuses on the wire. Each field
// names a parameter the API answers with a 400, so getting one wrong is a
// failed call rather than a quality difference.
type anthropicRules struct {
	// adaptiveOnly: thinking is adaptive or nothing — a thinking budget
	// ({"type":"enabled","budget_tokens":N}) is refused, as are non-default
	// temperature / top_p / top_k. Reasoning depth is output_config.effort.
	adaptiveOnly bool
	// noForcedChoice: tool_choice "any" / "tool" is refused ("auto" and
	// "none" are fine).
	noForcedChoice bool
	// noStructuredOutput: output_config.format is refused — the families that
	// predate structured outputs (Claude 3.x and older, Sonnet 4 / Opus 4.0).
	noStructuredOutput bool
	// forcedChoiceNeedsThinkingOff: a forced tool_choice is accepted only with
	// thinking explicitly disabled. Claude Sonnet 5 on Bedrock, which thinks
	// adaptively when the field is omitted; its direct-API and Vertex ids
	// accept a forced choice under thinking.
	forcedChoiceNeedsThinkingOff bool
}

// bedrockSonnet5 matches Claude Sonnet 5's Bedrock ids — only Bedrock ids
// carry the "anthropic." prefix, optionally behind a geography profile
// (eu./us./global.), then an optional date and -vN:M version. Sonnet 5.5
// ("claude-sonnet-5-5") does not match: the next token after "sonnet-5"
// must be the end, a date or a version.
var bedrockSonnet5 = regexp.MustCompile(`(^|\.)anthropic\.claude-sonnet-5(-\d{8})?(-v\d+(:\d+)?)?$`)

// anthropicModelRules classifies a model id by family, matching on the name
// the way anthropicEffortBudget does (ids may carry a date suffix or a
// platform prefix). Unknown ids get the permissive zero value — the legacy
// behaviour — so a model this table predates keeps working as it did.
//
// Families (from Anthropic's model documentation):
//   - adaptive only: Opus 4.7, Opus 4.8, Opus 5 and 5.5, Sonnet 5 and 5.5,
//     Haiku 5.x, and the Fable and Mythos lines. Opus 4.6 / Sonnet 4.6 still
//     accept a budget, and Haiku 4.5 still accepts sampling. Matching
//     "haiku-5" (not "haiku") keeps Haiku 4.5 and the claude-3-*-haiku ids out.
//   - no forced choice: Opus 5.5, Sonnet 5.5, Fable 5.1, Mythos 5.1, Mythos
//     Preview. Sonnet 5, Opus 5, Fable 5 and Haiku 5.5 still accept it.
//   - no structured output: Claude 3.x and older, Sonnet 4 and Opus 4.0
//     (Opus 4.1 and every later family accept it).
//   - forced choice needs thinking off: Sonnet 5 on Bedrock only.
func anthropicModelRules(model string) anthropicRules {
	m := strings.ToLower(model)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(m, s) {
				return true
			}
		}
		return false
	}
	return anthropicRules{
		adaptiveOnly:   has("opus-4-7", "opus-4-8", "opus-5", "sonnet-5", "haiku-5", "fable-", "mythos-"),
		noForcedChoice: has("opus-5-5", "sonnet-5-5", "fable-5-1", "mythos-5-1", "mythos-preview"),
		noStructuredOutput: has("claude-2", "claude-instant", "claude-3",
			"sonnet-4-0", "sonnet-4-2025", "opus-4-0", "opus-4-2025"),
		forcedChoiceNeedsThinkingOff: bedrockSonnet5.MatchString(m),
	}
}

// EnforcesToolChoice implements providers.ModelToolChoiceEnforcer: the same
// rules buildRequestBody applies when it decides to drop a forced choice, asked
// ahead of time so the loop can report it instead of the choice vanishing.
func (d *Driver) EnforcesToolChoice(model, effort string, tc providers.ToolChoice) bool {
	if tc.Mode == providers.ToolChoiceNone {
		return true // accepted under every thinking mode and by every model
	}
	rules := anthropicModelRules(model)
	if rules.noForcedChoice {
		return false
	}
	// Budgeted (manual) thinking drops a forced choice; adaptive thinking
	// keeps it. Only the budgeted models reach anthropicEffortBudget.
	if !rules.adaptiveOnly && anthropicEffortBudget(effort, model) > 0 {
		return false
	}
	return true
}

// EnforcesStructuredOutput implements providers.ModelStructuredOutputEnforcer.
// Tools do not matter here: the grammar applies to the final text only.
func (d *Driver) EnforcesStructuredOutput(model string, _ bool) bool {
	return !anthropicModelRules(model).noStructuredOutput
}

// applyAdaptiveEffort maps the effort hint for an adaptive-only model.
// Effort is sent as-is (the API takes low/medium/high directly). medium and
// high also switch adaptive thinking on — some of these models run without
// thinking when the field is omitted — while low leaves it off, keeping the
// "answer fast, don't reason" meaning low has on the budgeted models. Models
// that always think ignore the omission and simply think less.
func applyAdaptiveEffort(w *wireRequest, effort string) {
	switch effort {
	case "low":
		w.OutputConfig = &wireOutputConfig{Effort: effort}
	case "medium", "high":
		w.Thinking = &wireThinking{Type: "adaptive"}
		w.OutputConfig = &wireOutputConfig{Effort: effort}
	}
}

// anthropicEffortBudget translates the operator's effort hint into a
// concrete thinking budget for Anthropic's extended-thinking surface.
// Returns 0 to mean "skip the thinking block entirely" (either effort
// is unset, the model isn't reasoning-capable, or low maps to skip).
//
// Model gating: only opus and sonnet support extended thinking on the
// 4.x line. Haiku 4.5 doesn't, and sending the field would 400. We
// pattern-match the model name rather than maintain an explicit list
// — Anthropic's naming convention (claude-{family}-{version}) is
// stable enough that "haiku in name" is reliable. If a future model
// changes the convention, this gate is the one place to update.
func anthropicEffortBudget(effort, model string) int {
	if effort == "" {
		return 0
	}
	if strings.Contains(model, "haiku") {
		return 0
	}
	switch effort {
	case "low":
		// Low effort = "answer fast, don't reason." Map to "skip
		// thinking" rather than "minimum budget" — the cheapest
		// behaviour at the wire is no thinking at all.
		return 0
	case "medium":
		return 2048
	case "high":
		return 8192
	default:
		return 0 // unknown effort string; defensive
	}
}

// fetchModels is the shared GET /v1/models round-trip. Anthropic's
// response shape:
//
//	{"data": [{"id": "claude-haiku-4-5", "type": "model", ...}, ...],
//	 "first_id": "...", "last_id": "...", "has_more": false}
//
// We surface only the IDs and ignore pagination — the response is
// small enough (handful of models) that one page is enough for the
// resolver's purposes.
func (d *Driver) fetchModels(ctx context.Context) ([]string, error) {
	apiKey, source, _, err := d.resolveKey(ctx)
	if err != nil {
		return nil, err
	}
	if d.auth != nil {
		// Bedrock serves no /v1/models on its Anthropic route.
		if source != "operator" {
			// Its own listing is signed with the operator's credentials, which
			// are not this caller's to use.
			return nil, errors.New("this provider lists its models only for the operator's own credentials, and the caller uses a key of its own")
		}
		return d.auth.ListModels(ctx)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", apiVersion)
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("anthropic /v1/models: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("anthropic /v1/models: status %d (%s)", resp.StatusCode, string(body))
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, fmt.Errorf("anthropic /v1/models decode: %w", err)
	}
	out := make([]string, 0, len(doc.Data))
	for _, m := range doc.Data {
		out = append(out, m.ID)
	}
	return out, nil
}

// anthropicUnsupportedKeywords are the JSON Schema keywords the structured-
// output grammar refuses with a 400 (numeric and string-length bounds, array
// maximums). They are stripped the way Anthropic's own SDKs strip them, so a
// schema written once works across providers; the shape and every required
// field are still enforced, only these bounds are not.
var anthropicUnsupportedKeywords = []string{
	"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
	"minLength", "maxLength", "maxItems",
}

// anthropicSchema rewrites a schema into what output_config.format accepts:
// unsupported bounds removed, minItems kept only at 0/1, and every object that
// does not say otherwise closed with additionalProperties:false (required on
// this API). An object that explicitly allows extra properties is left alone,
// and the API's 400 then says why — narrowing a stated true would change what
// the author asked for.
func anthropicSchema(raw json.RawMessage) json.RawMessage {
	var node any
	if err := json.Unmarshal(raw, &node); err != nil {
		return raw
	}
	var walk func(any)
	walk = func(n any) {
		switch v := n.(type) {
		case map[string]any:
			for _, k := range anthropicUnsupportedKeywords {
				delete(v, k)
			}
			if mi, ok := v["minItems"].(float64); ok && mi > 1 {
				delete(v, "minItems")
			}
			if v["type"] == "object" || v["properties"] != nil {
				if _, set := v["additionalProperties"]; !set {
					v["additionalProperties"] = false
				}
			}
			for _, child := range v {
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(node)
	out, err := json.Marshal(node)
	if err != nil {
		return raw
	}
	return out
}
