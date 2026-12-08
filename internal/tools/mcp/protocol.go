package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Caller is the minimum surface a transport must expose to drive the MCP
// protocol. Both stdio.Client and http.Client satisfy this so the
// protocol-layer helpers below stay transport-agnostic.
type Caller interface {
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
	// Notify sends a fire-and-forget notification. The ctx caps the time
	// the implementation may spend writing — needed for stdio, where a
	// stuck pipe could otherwise block past the caller's deadline.
	Notify(ctx context.Context, method string, params any) error
	// Healthy reports whether the underlying transport is still able to
	// serve calls. For stdio: true while the child is alive. For HTTP:
	// effectively always true (stateless), unless a session has been
	// invalidated and we know about it. The Pool uses this to decide
	// whether to evict + respawn before returning a cached entry.
	Healthy() bool
}

// ProtocolVersion is what we advertise to MCP servers. 2024-11-05 is the
// current widely-supported version; 2025-06-18 added structured content but
// is server-side-optional. Bumping requires adjusting any tools/list result
// shape we depend on.
const ProtocolVersion = "2024-11-05"

// ClientInfo is the "we are loomcycle" advert sent in initialize.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// InitializeParams is the body of the `initialize` request.
type InitializeParams struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ClientInfo      ClientInfo     `json:"clientInfo"`
}

// InitializeResult is the server's reply.
type InitializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      ServerInfo     `json:"serverInfo"`
}

// ServerInfo is the server's identification.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ToolsListResult is the body of `tools/list` responses.
type ToolsListResult struct {
	Tools []ToolDescriptor `json:"tools"`
}

// ToolDescriptor is one tool the server exposes.
type ToolDescriptor struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	// Annotations are the hints the server gives about the tool. They are
	// the server's word, never binding: loomcycle reads one of them,
	// destructiveHint, to refuse a FluidUI feed on a tool that says it
	// destroys (RFC HR D16). nil when the server sent none.
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// ToolAnnotations are a tool's hints (MCP 2025-03-26). Each is a pointer:
// unset is not false.
type ToolAnnotations struct {
	ReadOnlyHint    *bool `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool `json:"openWorldHint,omitempty"`
}

// DeclaresDestructive reports whether the tool's server says it destroys:
// destructiveHint true, as sent. A tool with no hint does not count (RFC HR
// D16 refuses only the declared case; the author's list is the authority).
func (d ToolDescriptor) DeclaresDestructive() bool {
	return d.Annotations != nil && d.Annotations.DestructiveHint != nil && *d.Annotations.DestructiveHint
}

// CallToolParams is the body of `tools/call`.
type CallToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// CallToolResult is the body of `tools/call` responses. MCP servers return
// `content` as a heterogeneous array of typed blocks; for now we only handle
// text blocks (the dominant case for jobs-search-agent's brave-search use).
// Future: image, resource, audio.
type CallToolResult struct {
	Content []ContentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`

	// StructuredContent is the machine-readable sibling of Content. On a
	// failure we put the error's category, retryability and next step here,
	// so a caller decides what to do without parsing English out of a text
	// block.
	//
	// json.RawMessage in both directions on purpose. Emitting: we control the
	// shape (StructuredError). DECODING: this arrives from someone else's
	// server and is their claim, not ours — keeping it raw means we retain it
	// for the model without the struct implying we validated or trusted it.
	//
	// omitempty is what keeps this additive: absent when we have nothing to
	// say, so a client that has never heard of the key sees byte-identical
	// JSON to what it saw before.
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
}

// StructuredError is the failure payload carried in StructuredContent. The
// first three fields follow the MCP structured-error convention; the fourth is
// ours, and mirrors the Retry-After the HTTP surface already emits for the same
// conditions so the two surfaces say one thing about how long to wait.
type StructuredError struct {
	ErrorCategory string `json:"errorCategory"`
	IsRetryable   bool   `json:"isRetryable"`
	Description   string `json:"description"`

	// RetryAfterSeconds is omitted rather than zeroed when there is no hint:
	// "wait as you judge best" and "retry immediately" are opposite
	// instructions, and 0 would silently mean the second.
	RetryAfterSeconds *int `json:"retryAfterSeconds,omitempty"`

	// CorrectCallFormat is what a correct call to the tool looks like, on a
	// failure whose shape may be the cause. Omitted otherwise.
	CorrectCallFormat *tools.CallFormat `json:"correctCallFormat,omitempty"`

	// Code and SQLState name a SQL Memory failure (RFC HN §3.5); omitted on
	// every other failure.
	Code     string `json:"code,omitempty"`
	SQLState string `json:"sqlstate,omitempty"`
}

// StructuredErrorJSON renders info as the StructuredContent payload. A failure
// that is not classified emits no category at all — inventing one would claim
// something nobody decided — so it is nil, or, when it carries the correct
// call format, only that.
func StructuredErrorJSON(info tools.ErrorInfo) json.RawMessage {
	if info.Category == "" {
		if info.CallFormat == nil {
			return nil
		}
		b, err := json.Marshal(struct {
			CorrectCallFormat *tools.CallFormat `json:"correctCallFormat"`
		}{info.CallFormat})
		if err != nil {
			return nil
		}
		return b
	}
	se := StructuredError{
		ErrorCategory:     string(info.Category),
		IsRetryable:       info.Retryable,
		Description:       info.Description,
		CorrectCallFormat: info.CallFormat,
		Code:              info.Code,
		SQLState:          info.SQLState,
	}
	// A backoff hint on a non-retryable failure would tell a caller to wait
	// and then retry something that can never succeed. Drop it rather than
	// trust every construction site to have got the pairing right.
	if info.Retryable && info.RetryAfter != nil {
		secs := int((*info.RetryAfter + time.Second - 1) / time.Second) // round up: 0s would read as "retry now"
		se.RetryAfterSeconds = &secs
	}
	b, err := json.Marshal(se)
	if err != nil {
		return nil
	}
	return b
}

// ContentBlock is one piece of tool output. v0.3 supports type=="text"; other
// kinds round-trip as opaque raw JSON in the Raw field for callers that want
// to inspect them.
type ContentBlock struct {
	Type string          `json:"type"`
	Text string          `json:"text,omitempty"`
	Raw  json.RawMessage `json:"-"` // entire block JSON, set by UnmarshalJSON
}

// UnmarshalJSON preserves the raw block JSON in Raw so non-text blocks
// (image, resource, …) survive the round-trip even though we only typed-decode
// the text branch.
func (b *ContentBlock) UnmarshalJSON(data []byte) error {
	type wire struct {
		Type string `json:"type"`
		Text string `json:"text,omitempty"`
	}
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	b.Type = w.Type
	b.Text = w.Text
	b.Raw = make(json.RawMessage, len(data))
	copy(b.Raw, data)
	return nil
}

// Initialize performs the MCP handshake: send `initialize`, receive the
// server's capabilities, send the `notifications/initialized` notification.
// After this call the connection is ready for `tools/list` and `tools/call`.
func Initialize(ctx context.Context, c Caller, clientName, clientVersion string) (*InitializeResult, error) {
	params := InitializeParams{
		ProtocolVersion: ProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo:      ClientInfo{Name: clientName, Version: clientVersion},
	}
	raw, err := c.Call(ctx, "initialize", params)
	if err != nil {
		return nil, fmt.Errorf("initialize: %w", err)
	}
	var res InitializeResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("initialize result: %w", err)
	}
	if err := c.Notify(ctx, "notifications/initialized", nil); err != nil {
		return nil, fmt.Errorf("initialized notify: %w", err)
	}
	return &res, nil
}

// ListTools fetches the server's tool descriptors via `tools/list`.
func ListTools(ctx context.Context, c Caller) ([]ToolDescriptor, error) {
	raw, err := c.Call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("tools/list: %w", err)
	}
	var res ToolsListResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("tools/list result: %w", err)
	}
	return res.Tools, nil
}

// CallTool invokes a tool via `tools/call`. Arguments must be a JSON object
// matching the tool's input schema; encode it ahead of time and pass as
// json.RawMessage. Returns the typed CallToolResult; the server's `isError`
// flag is preserved.
func CallTool(ctx context.Context, c Caller, name string, args json.RawMessage) (*CallToolResult, error) {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	raw, err := c.Call(ctx, "tools/call", CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, fmt.Errorf("tools/call %s: %w", name, err)
	}
	var res CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("tools/call %s result: %w", name, err)
	}
	return &res, nil
}

// JoinTextContent concatenates all text blocks in a tool result, separating
// with newlines. Callers that need the raw structured content should walk
// res.Content directly.
func JoinTextContent(res *CallToolResult) string {
	if res == nil {
		return ""
	}
	var out string
	for i, b := range res.Content {
		if b.Type != "text" {
			continue
		}
		if i > 0 && out != "" {
			out += "\n"
		}
		out += b.Text
	}
	return out
}
