package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/attempts"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// History is the RFC BE built-in tool: browse / search / annotate PAST chats.
// A "chat" is a session (session → runs → events); History gives it a human
// handle (title / description / tags / pin / archive) and lets an agent or an
// operator list, search, and read prior transcripts across owner scopes.
//
// It supersedes the removed Context op=history: that op was agent-relationship
// scoped (self/any), had no listing/search/annotation, and — with `any` — read
// cross-tenant transcripts flat. History replaces it with proper owner-scope
// axes (self / user / tenant / global) resolved SERVER-SIDE from ctx and a
// tenant-safe visibility fold on every by-id read.
//
// Two non-negotiable isolation invariants:
//
//  1. The target owner is resolved from tools.RunIdentity(ctx) / AgentName(ctx),
//     NEVER from the wire (mirrors the Memory tool's scope_id rule). A
//     model-supplied owner id would let one tenant's agent read another's chats.
//  2. The requested scope must be present in the ctx HistoryPolicy (default-deny
//     when empty). `global` is stripped from the policy for non-admin principals
//     at policy-resolution time (server.go historyPolicyForAgent /
//     grantOperatorPolicies), so the tool simply trusts policy.Scopes — a tenant
//     caller can never resolve `global` even if the yaml lists it.
//
// Redaction: transcripts are persisted ALREADY-redacted by the recording emit
// path (internal/api/http/server.go makeRecordingEmit scrubs tool_call inputs
// and tool_result text at write time), so `get` returns scrubbed content without
// re-applying the transform — the same posture the old Context op=history had.
type History struct {
	// Store is the persistence backend. Nil disables the tool entirely (every
	// call returns an is_error result with a clear "not configured" message —
	// operators see one failure rather than a panic). Late-bound in main.go.
	Store store.Store

	// Recap produces a fresh LLM summary of a chat's transcript-so-far. It is a
	// late-bound closure (wired by the server to Server.RecapSession) so the tool
	// itself never touches a provider — it just persists the returned text to the
	// session metadata. The scope fold has ALREADY run before this is called, so
	// the sessionID is authorized. nil = op=recap refuses with "not configured"
	// (the same posture as TeamDef op=run on a nil Spawn); every other op works.
	Recap func(ctx context.Context, sessionID string) (summary string, err error)

	// Cfg is the operator config, read for ONE thing: which agents are declared
	// `internal:` (loomcycle's own maintenance plumbing), so their sessions stay
	// out of list/search/related by default. A consolidation pass spawns a
	// dozen-plus extractor children per run and each is a session — on the live
	// store 7 of the last 8 chats were extractor sessions — so without this a
	// user's chat list is mostly runtime bookkeeping.
	//
	// nil = no exclusion, which is the pre-wiring behaviour and what every unit
	// test that constructs a bare History gets. Set in main.go.
	Cfg *config.Config

	// Embedder turns a source text (a chat's title+summary, or a free-text query)
	// into a vector for op=related's semantic "similar chats" search. It is the
	// SAME embedder the Memory tool uses, wired from cfg.Memory.Embedder in
	// main.go. nil (no embedder configured) = op=related refuses cleanly, mirroring
	// Memory's ErrEmbedderNotConfigured posture; every other op works regardless.
	Embedder providers.Embedder
}

func (h *History) Name() string { return "History" }

func (h *History) Description() string {
	return "Browse, search, and annotate PAST chats (a chat = a conversation session; session -> runs -> events). " +
		"Ops: list (chats in a scope, filtered + paginated, pinned-first), search (title match within a scope), " +
		"get (one chat's metadata + transcript, paged by turn with offset/limit and from/to — inside a run a page " +
		"fits your context and returns next_offset while has_more; format:markdown renders the event log for a human, " +
		"format:conversation renders only the user/assistant turns for a model), rename (set title), " +
		"annotate (set description and/or tags), pin (float to the top), archive (reversible soft-hide), " +
		"recap (refresh the chat's stored one-or-two-sentence summary — idempotent, safe on a live/parked chat), " +
		"resume (return a handle for continuing the chat in a new run), " +
		"related (find chats similar in meaning to a given chat (session_id) or a free-text query — needs an embedder). " +
		"window (the conversation AROUND the turn a stored fact came from: pass the fact's session_id and its " +
		"source span as quote, and get that turn plus a few neighbours instead of the whole chat — use it when a " +
		"recalled fact is too summarised to answer the question and you need the original wording). " +
		"scope selects whose chats: self = this agent's, user = this end-user's, tenant = this tenant's, " +
		"global = all tenants (admin only). The owner is resolved server-side from the run identity, never the wire; " +
		"cross-scope reads fold to an opaque not-found. Per-chat token/cost/run-count stats are included. " +
		"list/search/related hide chats served by the runtime's own maintenance agents; pass include_internal to see them. " +
		"Pass scope to be explicit; omitted, it is user when granted (the default), else self. " +
		"See Context op=help topic=History for the scope model and examples."
}

// historyInputSchema is a package const so the LoomCycle MCP server can source
// the wrapper's advertised inputSchema verbatim (via MCPWrapperInputSchema)
// rather than restating it — the same pattern as memoryInputSchema.
const historyInputSchema = `{
	"type": "object",
	"properties": {
		"op":              {"type": "string", "enum": ["list","get","search","rename","annotate","pin","archive","recap","resume","related","window"]},
		"scope":           {"type": "string", "enum": ["self","user","tenant","global"], "description": "Whose chats: self = this agent's; user = this end-user's; tenant = this tenant's; global = all tenants (admin only). Omitted: user when granted (the default grant), else self. The owner id is resolved server-side from the run identity, never the wire."},
		"session_id":      {"type": "string", "description": "get/rename/annotate/pin/archive/recap/resume/window: the chat (session) id to target — for window, the session recall reported on the fact. related: find chats similar to THIS chat (its title+summary is the source; it is excluded from results)."},
		"match":           {"type": "string", "enum": ["title","content"], "description": "search: what to match the query against. \"title\" (default) is the cheap path — a case-insensitive match on the chat's name, which is usually auto-generated. \"content\" searches what was actually SAID in the chats, over the turns you typed; it needs an embedder and a user_id on the run, and returns each chat with the turn that matched it."},
		"status":          {"type": "string", "description": "list/search: filter by derived chat status (running/completed/failed/cancelled/rejected)."},
		"from":            {"type": "string", "description": "list/search: RFC3339 lower bound on last activity. get: keep only the turns said at or after this time."},
		"to":              {"type": "string", "description": "list/search: RFC3339 upper bound on last activity. get: keep only the turns said at or before this time."},
		"tag":             {"type": "string", "description": "list/search: return only chats carrying this exact tag."},
		"title_contains":  {"type": "string", "description": "list: case-insensitive substring match on the title."},
		"query":           {"type": "string", "description": "search: the text to find — matched against titles, or against what was said with match=content. related: free-text query to find semantically similar chats (use this OR session_id, not both)."},
		"pinned_only":     {"type": "boolean", "description": "list/search: restrict to pinned chats."},
		"include_archived":{"type": "boolean", "description": "list/search/related: include archived chats (excluded by default)."},
		"include_internal":{"type": "boolean", "description": "list/search/related: include chats served by loomcycle's own maintenance agents (excluded by default — they are runtime bookkeeping, not conversations). Set it to debug a background pass."},
		"limit":           {"type": "integer", "description": "list/search: max chats per page (default 10 inside a run, 50 otherwise; cap 500); the result says has_more and next_cursor. related: max similar chats to return (default 10, cap 500). get: max conversation turns to return (default: all that fit — inside a run, a page is capped to fit your context)."},
		"cursor":          {"type": "string", "description": "list/search: read the next page — pass the previous page's next_cursor, with the same filters. Not with offset."},
		"offset":          {"type": "integer", "description": "list/search: rows to skip; prefer cursor, which stays fast and is not shifted by new chats. get: the turn to start at (0 = the first); pass the previous page's next_offset to read on."},
		"format":          {"type": "string", "description": "get: \"markdown\" renders the full transcript as Markdown (metadata header + every event) instead of a structured event array; \"conversation\" renders ONLY the user and assistant turns, with no header, no tool traffic and no runtime event payloads — use it when feeding a chat to a model."},
		"omit_untrusted":  {"type": "boolean", "description": "get with format=conversation: leave out outside material the user's messages carried (fetched pages, webhook bodies, code under review), so only what the user and the assistant said remains. Echoed back when honoured."},
		"title":           {"type": "string", "description": "rename: the new title."},
		"description":     {"type": "string", "description": "annotate: the new description."},
		"tags":            {"type": "array", "items": {"type": "string"}, "description": "annotate: the new tag set (replaces the existing set)."},
		"quote":           {"type": "string", "description": "window: the fact's source span — the verbatim text it was distilled from, which recall returns as its source field. It is what anchors the fact to a turn, so the window is the conversation AROUND the thing the fact was derived from rather than the start of the chat."},
		"context":         {"type": "integer", "description": "window: how many turns either side of the match to return (default 2, max 10). A distilled fact loses the specifics its own turn's neighbours carry — a bare date, a pronoun — which is what these recover."},
		"pinned":          {"type": "boolean", "description": "pin: true pins (default), false unpins."},
		"archived":        {"type": "boolean", "description": "archive: true archives (default), false unarchives."}
	},
	"required": ["op"]
}`

func (h *History) InputSchema() json.RawMessage { return json.RawMessage(historyInputSchema) }

type historyInput struct {
	Op              string `json:"op"`
	Scope           string `json:"scope"`
	SessionID       string `json:"session_id"`
	Status          string `json:"status"`
	From            string `json:"from"`
	To              string `json:"to"`
	Tag             string `json:"tag"`
	TitleContains   string `json:"title_contains"`
	Match           string `json:"match"`
	Query           string `json:"query"`
	PinnedOnly      bool   `json:"pinned_only"`
	IncludeArchived bool   `json:"include_archived"`
	IncludeInternal bool   `json:"include_internal"`
	Quote           string `json:"quote"`
	Context         *int   `json:"context"`
	Limit           int    `json:"limit"`
	Offset          int    `json:"offset"`
	Cursor          string `json:"cursor"`
	Format          string `json:"format"`
	OmitUntrusted   bool   `json:"omit_untrusted"`
	// Mutation fields — pointers so "absent" (nil) maps directly to
	// SessionMetaPatch's "leave unchanged" and an explicit empty string /
	// empty slice is a legitimate "clear it" value.
	Title       *string   `json:"title"`
	Description *string   `json:"description"`
	Tags        *[]string `json:"tags"`
	Pinned      *bool     `json:"pinned"`
	Archived    *bool     `json:"archived"`
}

func (h *History) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if h.Store == nil {
		return errBusiness("History tool: not configured (no Store backend)", "Chat history is not available in this deployment; ask an operator to configure a store."), nil
	}
	var in historyInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errValidation("invalid input JSON: "+err.Error(), "Resend the call as a JSON object that matches the tool's input schema."), nil
	}
	if in.Op == "" {
		return errValidation("missing required field: op", "Pass op, one of: list, get, search, rename, annotate, pin, archive, recap, resume, related, window."), nil
	}
	scope, err := h.authorizedScope(ctx, in.Scope)
	if err != nil {
		var denied historyScopeNotGranted
		if errors.As(err, &denied) {
			return errPermission(err.Error(), "Use a scope the agent is granted, or ask an operator to add this one to history_scope."), nil
		}
		return errValidation(err.Error(), ""), nil
	}

	switch in.Op {
	case "list":
		return h.list(ctx, scope, in, false)
	case "search":
		if err := validMatchMode(in.Match); err != nil {
			return errValidation(err.Error(), ""), nil
		}
		if strings.EqualFold(strings.TrimSpace(in.Match), contentMatchMode) {
			return h.searchContent(ctx, scope, in)
		}
		return h.list(ctx, scope, in, true)
	case "get":
		return h.get(ctx, scope, in)
	case "rename":
		return h.rename(ctx, scope, in)
	case "annotate":
		return h.annotate(ctx, scope, in)
	case "pin":
		return h.pin(ctx, scope, in)
	case "archive":
		return h.archive(ctx, scope, in)
	case "recap":
		return h.recap(ctx, scope, in)
	case "resume":
		return h.resume(ctx, scope, in)
	case "related":
		return h.related(ctx, scope, in)
	case "window":
		return h.window(ctx, scope, in)
	default:
		return errValidation(fmt.Sprintf("unknown op %q (want one of: list, get, search, rename, annotate, pin, archive, recap, resume, related, window)", in.Op), ""), nil
	}
}

// authorizedScope canonicalizes the requested scope (default: user when granted, else self) and enforces
// the ctx HistoryPolicy gate (default-deny). Because policy resolution strips
// `global` for non-admin principals, membership in policy.Scopes is the whole
// authorization check — the tool needs no separate admin test.
func (h *History) authorizedScope(ctx context.Context, requested string) (string, error) {
	if requested == "" {
		// The omitted scope follows the grant. It was always `self`, while the
		// default GRANT is `user` (the caller's own chats), so the most natural
		// call — no scope at all — was refused for every agent on the default.
		// Measured live, models made that call again and again. `user` when it
		// is granted, else `self` as before.
		requested = "self"
		if containsScope(tools.PolicyOf(ctx).History.Scopes, "user") {
			requested = "user"
		}
	}
	switch requested {
	case "self", "user", "tenant", "global":
	default:
		return "", fmt.Errorf("history: unknown scope %q (want one of: self, user, tenant, global)", requested)
	}
	pol := tools.PolicyOf(ctx).History
	if !containsScope(pol.Scopes, requested) {
		if len(pol.Scopes) == 0 {
			return "", historyScopeNotGranted{fmt.Sprintf("history: no history_scope policy (default-deny); grant history_scope: [%s] on the agent to allow it", requested)}
		}
		return "", historyScopeNotGranted{fmt.Sprintf("history: scope %q not permitted (allowed: %s)", requested, strings.Join(pol.Scopes, ", "))}
	}
	return requested, nil
}

// historyScopeNotGranted is authorizedScope's refusal of a scope the caller's own
// history_scope grant lacks — a permission failure, told apart from an unknown scope
// name (a validation failure). It depends only on the grant, never on whether any
// chat exists, so it reveals nothing about another scope's rows.
type historyScopeNotGranted struct{ msg string }

func (e historyScopeNotGranted) Error() string { return e.msg }

// sessionLookupFailed classifies every loadSessionInScope failure as not-found, with
// ONE next step. A chat in another scope folds into the same text as a missing one,
// and a different category or hint for it would tell the caller the chat exists.
func sessionLookupFailed(err error) tools.Result {
	return errNotFound(err.Error(), "Pass a session_id from op=list or op=search in this scope.")
}

// filterForScope builds the owner-constrained SessionFilter from ctx identity.
// The owner id NEVER comes from the wire — only the scope selector does.
func (h *History) filterForScope(ctx context.Context, scope string, in historyInput) (store.SessionFilter, error) {
	ident := tools.RunIdentity(ctx)
	f := store.SessionFilter{
		Tag:             in.Tag,
		TitleContains:   in.TitleContains,
		IncludePinned:   in.PinnedOnly,
		IncludeArchived: in.IncludeArchived,
	}
	// Maintenance agents' sessions are runtime bookkeeping, not chats, so they
	// are hidden by default. `include_internal` is the deliberate opt-in: an
	// operator chasing a bad consolidation pass wants to open the extractor
	// chats, and there is nothing sensitive about them — the same posture as
	// `include_archived`. A by-id `get` is NOT gated on it, so a listing with the
	// opt-in and the reads that follow it both work.
	if !in.IncludeInternal {
		f.ExcludeAgents = withInternalAgents(h.Cfg)
	}
	if in.Status != "" {
		if !validChatStatus(in.Status) {
			return store.SessionFilter{}, fmt.Errorf("history: unknown status %q (want one of: running, completed, failed, cancelled, rejected)", in.Status)
		}
		f.Status = store.RunStatus(in.Status)
	}
	if in.From != "" {
		t, err := time.Parse(time.RFC3339, in.From)
		if err != nil {
			return store.SessionFilter{}, fmt.Errorf("history: from must be RFC3339: %v", err)
		}
		f.From = t
	}
	if in.To != "" {
		t, err := time.Parse(time.RFC3339, in.To)
		if err != nil {
			return store.SessionFilter{}, fmt.Errorf("history: to must be RFC3339: %v", err)
		}
		f.To = t
	}
	// self/user resolve the owner id from ctx identity. An EMPTY resolved id
	// must NOT silently drop the constraint — SessionFilter treats "" as "no
	// filter on that axis", which would widen the listing to the whole tenant
	// (e.g. a no-user Schedule/Webhook run with history_scope:[user] seeing every
	// user's chats). The by-id fold (loadSessionInScope) stays strict, so we
	// refuse here to keep list/search/related symmetric with it: no identity ⇒
	// no identity-scoped listing.
	switch scope {
	case "self":
		agent := tools.AgentName(ctx)
		if agent == "" {
			return store.SessionFilter{}, fmt.Errorf("history: self scope needs an agent identity in the run context (none present — use tenant or user scope)")
		}
		f.AgentName = agent
		f.TenantID = ident.TenantID
	case "user":
		if ident.UserID == "" {
			return store.SessionFilter{}, fmt.Errorf("history: user scope needs a user identity in the run context (none present — use tenant scope)")
		}
		f.UserID = ident.UserID
		f.TenantID = ident.TenantID
	case "tenant":
		f.TenantID = ident.TenantID
	case "global":
		// No tenant filter — spans every tenant. Reachable only under an admin
		// principal (policy resolution dropped `global` otherwise).
	}
	return f, nil
}

// validChatStatus reports whether s is one of the derived chat statuses
// ListSessions can filter on. Rejecting an unknown value up front turns a silent
// empty page (a typo like "complete") into a clear error.
func validChatStatus(s string) bool {
	switch store.RunStatus(s) {
	case store.RunRunning:
		return true
	}
	return store.IsTerminalRunStatus(store.RunStatus(s))
}

// list-page clamp — mirrors the store's ListSessions clamp so the tool passes,
// and echoes, the SAME limit the store will use (truthful pagination metadata
// when the caller omits or overshoots it).
const (
	listLimitDefault = 50
	listLimitMax     = 500
	// listLimitInRunDefault is the default page inside a run. Measured on local
	// models, the 50-chat default was 16-17K characters of chat metadata and added
	// 7.6K tokens to a 5K stateful context — for a question the first few rows
	// answer. The page says has_more/next_offset, so reading on stays one call.
	listLimitInRunDefault = 10
)

func effectiveListLimit(ctx context.Context, limit int) int {
	if limit <= 0 {
		if tools.RunID(ctx) != "" {
			return listLimitInRunDefault
		}
		return listLimitDefault
	}
	if limit > listLimitMax {
		return listLimitMax
	}
	return limit
}

func (h *History) list(ctx context.Context, scope string, in historyInput, isSearch bool) (tools.Result, error) {
	f, err := h.filterForScope(ctx, scope, in)
	if err != nil {
		return errValidation(err.Error(), ""), nil
	}
	if isSearch {
		if strings.TrimSpace(in.Query) == "" {
			return errValidation("history: search requires a non-empty query", "Pass a non-empty query, or use op=list to browse."), nil
		}
		// MVP metadata search: case-insensitive title match. Description/tags
		// full-text search is deferred (an FTS index, additive later).
		f.TitleContains = in.Query
	}
	limit := effectiveListLimit(ctx, in.Limit)
	if in.Cursor != "" && in.Offset != 0 {
		return errValidation("history: cursor and offset cannot be combined", "Pass only cursor, from the previous page's next_cursor."), nil
	}
	f.ListPage = store.ListPage{Cursor: in.Cursor, MaxTotal: store.ListTotalCap}
	rows, total, err := h.Store.ListSessions(ctx, f, limit+1, in.Offset) // one more shows that a page follows
	if errors.Is(err, store.ErrInvalidListCursor) {
		return errValidation("history: "+err.Error(), "Leave cursor out to start from the first page."), nil
	}
	if err != nil {
		return errFrom("history: list: "+err.Error(), err), nil
	}
	more := len(rows) > limit
	rows = rows[:min(len(rows), limit)]
	var note string
	if budget := historyInRunBudget(ctx); tools.RunID(ctx) != "" && budget > 0 {
		n, cut := fitRowsToBudget(len(rows), budget, 1,
			func(i int) int { return jsonLen(rows[i]) },
			func(i, rowBudget int) bool {
				r := &rows[i]
				return cutMetaToFit(rowBudget, func() int { return jsonLen(*r) }, &r.Title, &r.Description, &r.Summary, &r.Tags)
			})
		note = historyRowsNote(n, len(rows), budget, cut, "Continue with cursor=next_cursor.")
		more = more || n < len(rows)
		rows = rows[:n]
	}
	out := map[string]any{
		"scope":    scope,
		"chats":    rows,
		"limit":    limit, // the effective limit the store applied, not the raw request
		"has_more": more,
	}
	if in.Cursor == "" {
		shown, capped := store.CapTotal(total)
		out["total"], out["offset"] = shown, in.Offset
		if capped {
			out["total_capped"] = true
		}
		if more {
			out["next_offset"] = in.Offset + len(rows)
		}
	}
	if more && len(rows) > 0 {
		out["next_cursor"] = store.EncodeSessionCursor(rows[len(rows)-1])
	}
	if note != "" {
		out["truncated"] = true
		out["note"] = note
	}
	return okJSON(out)
}

func (h *History) get(ctx context.Context, scope string, in historyInput) (tools.Result, error) {
	sess, err := h.loadSessionInScope(ctx, scope, "get", in.SessionID)
	if err != nil {
		return sessionLookupFailed(err), nil
	}
	runs, err := h.Store.RunsForSession(ctx, sess.ID)
	if err != nil {
		return errFrom("history: runs: "+err.Error(), err), nil
	}
	events, err := h.Store.GetTranscript(ctx, sess.ID)
	if err != nil {
		return errFrom("history: transcript: "+err.Error(), err), nil
	}
	chat := sessionMeta(sess, runs)

	page, err := selectHistoryPage(ctx, events, in)
	if err != nil {
		return errValidation(err.Error(), ""), nil
	}
	out := map[string]any{"scope": scope, "chat": chat}
	for k, v := range page.fields() {
		out[k] = v
	}
	if page.offsetTooLarge {
		out["note"] = fmt.Sprintf("offset %d is past the last turn: this chat has %d turns in the selected range.", in.Offset, page.hi-page.lo)
	}

	switch in.Format {
	case conversationFormat, "markdown":
		// The `format` is echoed so a caller can tell a conversation rendering
		// from the human export. An older runtime that does not know this value
		// falls through to the structured event array below, where `markdown` is
		// absent — the echo is how a consumer detects that instead of reading an
		// empty chat.
		var md string
		if in.Format == conversationFormat {
			md = renderConversationTurns(page.turns[page.start:page.end])
			if len(page.turns) == 0 {
				md = ""
			}
		} else {
			md = renderTranscriptMarkdown(sess, chat, page.events)
		}
		out["format"] = in.Format
		if in.OmitUntrusted && in.Format == conversationFormat {
			// Echoed like `format`: a runtime that did not know the flag would
			// render the outside material, and the echo is how a caller that
			// must not see it tells the difference.
			out["omit_untrusted"] = true
		}
		// A single turn larger than the whole budget is the one case a turn
		// boundary cannot fit: cut it, and say so.
		if page.budget > 0 && len(md) > page.budget {
			md = md[:page.budget]
			out["truncated"] = true
			out["note"] = historyCutNote(page)
		}
		out["markdown"] = md
		return okJSON(out)
	}
	evs := page.events
	if page.budget > 0 {
		used, n := 0, 0
		for n < len(evs) && used+len(evs[n].Payload)+96 <= page.budget {
			used += len(evs[n].Payload) + 96
			n++
		}
		if n < len(evs) {
			evs = evs[:n]
			out["truncated"] = true
			out["note"] = historyCutNote(page)
		}
	}
	out["transcript"] = transcriptEvents(evs)
	return okJSON(out)
}

// historyCutNote explains a page cut inside a single turn, and how to read on.
func historyCutNote(p historyPage) string {
	msg := fmt.Sprintf("One turn is larger than the %d characters that fit your context, so it was cut.", p.budget)
	if p.end < p.hi {
		msg += fmt.Sprintf(" Continue with offset=%d.", p.end-p.lo)
	}
	return msg + " format=conversation returns only what was said and is far smaller; op=window reads the turns around one quote."
}

func (h *History) rename(ctx context.Context, scope string, in historyInput) (tools.Result, error) {
	if in.Title == nil {
		return errValidation("history: rename requires title", "Pass title."), nil
	}
	return h.applyMeta(ctx, scope, in.SessionID, "rename", store.SessionMetaPatch{Title: in.Title})
}

func (h *History) annotate(ctx context.Context, scope string, in historyInput) (tools.Result, error) {
	if in.Description == nil && in.Tags == nil {
		return errValidation("history: annotate requires description and/or tags", "Pass description, tags, or both."), nil
	}
	return h.applyMeta(ctx, scope, in.SessionID, "annotate", store.SessionMetaPatch{
		Description: in.Description,
		Tags:        in.Tags,
	})
}

func (h *History) pin(ctx context.Context, scope string, in historyInput) (tools.Result, error) {
	pinned := true // op=pin defaults to pinning; pass pinned:false to unpin.
	if in.Pinned != nil {
		pinned = *in.Pinned
	}
	return h.applyMeta(ctx, scope, in.SessionID, "pin", store.SessionMetaPatch{Pinned: &pinned})
}

func (h *History) archive(ctx context.Context, scope string, in historyInput) (tools.Result, error) {
	archived := true // op=archive defaults to archiving; pass archived:false to restore.
	if in.Archived != nil {
		archived = *in.Archived
	}
	return h.applyMeta(ctx, scope, in.SessionID, "archive", store.SessionMetaPatch{Archived: &archived})
}

// recap refreshes the chat's stored LLM summary. The fold runs FIRST so a
// cross-scope/out-of-scope recap is refused with the SAME opaque not-found
// before any (costly) summarization. The tool never calls a provider itself —
// h.Recap (wired to Server.RecapSession) does — so a nil Recap simply refuses.
// Idempotent: re-running replaces the cached summary (SetSessionMeta stamps
// summary_updated_at). Safe on a live/parked chat — it reads the transcript-so-
// far and never mutates the run loop.
func (h *History) recap(ctx context.Context, scope string, in historyInput) (tools.Result, error) {
	sess, err := h.loadSessionInScope(ctx, scope, "recap", in.SessionID)
	if err != nil {
		return sessionLookupFailed(err), nil
	}
	if h.Recap == nil {
		return errBusiness("history: recap not configured (no summarizer wired)", "This deployment has no summarizer; read the chat with op=get instead."), nil
	}
	summary, err := h.Recap(ctx, sess.ID)
	if err != nil {
		return errFrom("history: recap: "+err.Error(), err), nil
	}
	if err := h.Store.SetSessionMeta(ctx, sess.ID, store.SessionMetaPatch{Summary: &summary}); err != nil {
		return errFrom("history: recap: persist summary: "+err.Error(), err), nil
	}
	updated, err := h.Store.GetSession(ctx, sess.ID)
	if err != nil {
		return errFrom("history: recap: reload: "+err.Error(), err), nil
	}
	// The fresh summary changes the chat's embed text — refresh the op=related
	// index (best-effort; never fails the recap).
	h.populateEmbedding(ctx, updated)
	runs, _ := h.Store.RunsForSession(ctx, sess.ID)
	return okJSON(map[string]any{
		"scope":   scope,
		"summary": summary,
		"chat":    sessionMeta(updated, runs),
	})
}

// resume returns a continuation handle for a chat — the pointer a caller uses to
// keep the conversation going. It does NOT itself spawn a run: loomcycle already
// continues a session by starting a new run against its session_id, so the tool
// hands back the coordinates + a hint rather than duplicating the run-trigger
// surface. Fold-first, like every by-id op.
func (h *History) resume(ctx context.Context, scope string, in historyInput) (tools.Result, error) {
	sess, err := h.loadSessionInScope(ctx, scope, "resume", in.SessionID)
	if err != nil {
		return sessionLookupFailed(err), nil
	}
	runs, err := h.Store.RunsForSession(ctx, sess.ID)
	if err != nil {
		return errFrom("history: resume: "+err.Error(), err), nil
	}
	status, lastActivity := deriveChatStatus(sess, runs)
	return okJSON(map[string]any{
		"scope": scope,
		"resume": resumeHandle{
			SessionID:    sess.ID,
			Agent:        sess.Agent,
			TenantID:     sess.TenantID,
			UserID:       sess.UserID,
			Status:       string(status),
			LastActivity: lastActivity,
			Hint: "Continue this chat by starting a new run against this session_id — " +
				"POST /v1/runs with {\"session_id\":\"" + sess.ID + "\",\"agent\":\"" + sess.Agent + "\", ...} " +
				"(or the spawn_run MCP tool). The new run appends to this chat's transcript.",
		},
	})
}

// related finds chats similar in meaning to a source — either a given chat
// (session_id, whose title/summary/description is embedded and which is excluded
// from its own results) OR a free-text query — using the configured embedder.
//
// Two isolation guarantees, both reusing the existing seams:
//   - Fold-first for the by-id form: loadSessionInScope enforces the source
//     chat's scope BEFORE it is embedded, so a cross-scope session_id is refused
//     with the same opaque not-found as every other by-id op.
//   - The vector search runs through SessionEmbedSearch(filterForScope(...)),
//     which applies the SAME owner/tenant/archived fold as list/search at the
//     SQL layer — a cross-tenant chat never appears even when it is the closest
//     match.
//
// Gated on an embedder: nil h.Embedder refuses cleanly (mirrors Memory's
// ErrEmbedderNotConfigured), while every other History op works without one.
func (h *History) related(ctx context.Context, scope string, in historyInput) (tools.Result, error) {
	if h.Embedder == nil {
		return errBusiness("history: related requires an embedder (set memory.embedder in operator yaml)", "Find chats by title with op=search instead."), nil
	}

	var sourceText, excludeID string
	// embed is Embed for the by-chat form, which compares one stored chat with
	// others, and the embedder's query mode for a free-text query.
	embed := h.Embedder.Embed
	switch {
	case in.SessionID != "":
		sess, err := h.loadSessionInScope(ctx, scope, "related", in.SessionID)
		if err != nil {
			return sessionLookupFailed(err), nil
		}
		sourceText = sessionEmbedText(sess.Title, sess.Summary, sess.Description)
		excludeID = sess.ID
		if sourceText == "" {
			// A chat with no title/summary/description has nothing to match on —
			// recap or annotate it first so the index has meaning.
			return errBusiness("history: related: chat has no title, summary, or description to match on (recap or annotate it first)", ""), nil
		}
	case strings.TrimSpace(in.Query) != "":
		sourceText = strings.TrimSpace(in.Query)
		embed = func(ctx context.Context, texts []string) ([][]float32, error) {
			return providers.EmbedQuery(ctx, h.Embedder, texts)
		}
	default:
		return errValidation("history: related requires session_id or query", "Pass session_id (a chat to match) or query (free text)."), nil
	}

	vecs, err := embed(ctx, []string{sourceText})
	if err != nil {
		return errFrom("history: related: embed: "+err.Error(), err), nil
	}
	if len(vecs) == 0 || len(vecs[0]) == 0 {
		return errTransient("history: related: embedder returned an empty vector", "Try again; if it keeps failing, ask an operator to check the embedder."), nil
	}

	f, err := h.filterForScope(ctx, scope, in)
	if err != nil {
		return errValidation(err.Error(), ""), nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 10
	}
	// Fetch one extra so excluding the source chat still leaves a full page.
	rows, err := h.Store.SessionEmbedSearch(ctx, f, vecs[0], limit+1)
	if err != nil {
		return errFrom("history: related: "+err.Error(), err), nil
	}
	out := make([]store.SessionSimilar, 0, len(rows))
	for _, r := range rows {
		if r.SessionID == excludeID {
			continue
		}
		out = append(out, r)
		if len(out) >= limit {
			break
		}
	}

	var note string
	if budget := historyInRunBudget(ctx); tools.RunID(ctx) != "" && budget > 0 {
		n, cut := fitRowsToBudget(len(out), budget, 1,
			func(i int) int { return jsonLen(out[i]) },
			func(i, rowBudget int) bool {
				r := &out[i]
				return cutMetaToFit(rowBudget, func() int { return jsonLen(*r) }, &r.Title, &r.Description, &r.Summary, &r.Tags)
			})
		note = historyRowsNote(n, len(out), budget, cut, "The rest are less similar; narrow the query to see others.")
		out = out[:n]
	}
	res := map[string]any{
		"scope":   scope,
		"related": out,
		"count":   len(out),
	}
	if note != "" {
		res["truncated"] = true
		res["note"] = note
	}
	if excludeID != "" {
		res["source_session_id"] = excludeID
	} else {
		res["query"] = sourceText
	}
	return okJSON(res)
}

// sessionEmbedText builds the text embedded for a chat, joining its title,
// summary, and description. It is the SINGLE source of embed text so that the
// vector stored by populateEmbedding and the query vector op=related derives
// from a by-id source are computed identically — a chat is therefore its own
// closest match (which is why related() excludes the source). Empty fields are
// dropped so the vector isn't polluted by blank lines.
func sessionEmbedText(title, summary, description string) string {
	parts := make([]string, 0, 3)
	for _, p := range []string{title, summary, description} {
		if t := strings.TrimSpace(p); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// populateEmbedding refreshes the session's row in the semantic index that backs
// op=related. It runs after a metadata write that changes the embed text (recap
// → summary; rename → title; annotate → description). BEST-EFFORT: a nil
// Embedder, an empty embed text, or any embed/store failure is logged and
// swallowed — indexing must never fail the metadata op that triggered it. The
// index therefore fills LAZILY as chats are recapped / renamed / annotated;
// there is no historical backfill of pre-existing chats in this PR.
func (h *History) populateEmbedding(ctx context.Context, sess store.Session) {
	if h.Embedder == nil {
		return
	}
	text := sessionEmbedText(sess.Title, sess.Summary, sess.Description)
	if text == "" {
		return
	}
	vecs, err := h.Embedder.Embed(ctx, []string{text})
	if err != nil || len(vecs) == 0 || len(vecs[0]) == 0 {
		slog.ErrorContext(ctx, "history: populate embedding for a chat failed (index not updated)", "session_id", sess.ID, "err", err)
		return
	}
	if err := h.Store.SessionEmbedUpsert(ctx, sess.ID, store.SessionEmbedding{
		Provider:  h.Embedder.Provider(),
		Model:     h.Embedder.Model(),
		Dimension: len(vecs[0]),
		Vector:    vecs[0],
	}); err != nil {
		slog.ErrorContext(ctx, "history: upsert embedding for a chat failed (index not updated)", "session_id", sess.ID, "err", err)
	}
}

// resumeHandle is the continuation pointer op=resume returns. It carries only
// the coordinates a caller needs to start a follow-up run plus a plain-language
// hint — no secrets, no transcript.
type resumeHandle struct {
	SessionID    string    `json:"session_id"`
	Agent        string    `json:"agent,omitempty"`
	TenantID     string    `json:"tenant_id,omitempty"`
	UserID       string    `json:"user_id,omitempty"`
	Status       string    `json:"status,omitempty"`
	LastActivity time.Time `json:"last_activity,omitempty"`
	Hint         string    `json:"hint"`
}

// deriveChatStatus rolls a chat's runs into a single derived status + last-
// activity timestamp, matching ListSessions' definition so a resume handle and a
// list row agree: "running" if any run is still in flight, else the most recent
// run's terminal status ("" when the chat has no runs yet). Last activity is the
// newest run timestamp (completion when set, else start), falling back to the
// session's creation time for a chat with no runs.
func deriveChatStatus(sess store.Session, runs []store.Run) (store.RunStatus, time.Time) {
	last := sess.CreatedAt
	var status store.RunStatus
	running := false
	for _, r := range runs {
		if r.Status == store.RunRunning {
			running = true
		}
		ts := r.StartedAt
		if !r.CompletedAt.IsZero() {
			ts = r.CompletedAt
		}
		if ts.After(last) {
			last = ts
		}
	}
	if len(runs) > 0 {
		status = runs[len(runs)-1].Status // RunsForSession is oldest-first.
	}
	if running {
		status = store.RunRunning
	}
	return status, last
}

// applyMeta enforces the scope fold, writes the patch, then returns the updated
// chat metadata. The fold runs BEFORE the write so a cross-scope session_id is
// never mutated (and is reported as an opaque not-found).
func (h *History) applyMeta(ctx context.Context, scope, sessionID, op string, patch store.SessionMetaPatch) (tools.Result, error) {
	sess, err := h.loadSessionInScope(ctx, scope, op, sessionID)
	if err != nil {
		return sessionLookupFailed(err), nil
	}
	if err := h.Store.SetSessionMeta(ctx, sess.ID, patch); err != nil {
		return errFrom("history: "+op+": "+err.Error(), err), nil
	}
	updated, err := h.Store.GetSession(ctx, sess.ID)
	if err != nil {
		return errFrom("history: reload: "+err.Error(), err), nil
	}
	// A title (rename) or description (annotate) change alters the chat's embed
	// text — refresh the op=related index (best-effort; never fails the op).
	// pin/archive don't touch embed text, so they skip it.
	if patch.Title != nil || patch.Description != nil {
		h.populateEmbedding(ctx, updated)
	}
	runs, _ := h.Store.RunsForSession(ctx, sess.ID)
	return okJSON(map[string]any{
		"scope": scope,
		"chat":  sessionMeta(updated, runs),
	})
}

// loadSessionInScope fetches a session and enforces the resolved scope's owner
// constraint. A missing session AND a session outside the caller's scope both
// return the SAME opaque not-found message — the fold must never become a
// cross-tenant existence oracle (session_ids are not secret).
func (h *History) loadSessionInScope(ctx context.Context, scope, op, sessionID string) (store.Session, error) {
	if sessionID == "" {
		return store.Session{}, fmt.Errorf("history: %s requires session_id", op)
	}
	notFound := fmt.Errorf("history: chat %q not found", sessionID)
	sess, err := h.Store.GetSession(ctx, sessionID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return store.Session{}, notFound
		}
		return store.Session{}, fmt.Errorf("history: %s: %v", op, err)
	}
	ident := tools.RunIdentity(ctx)
	visible := false
	switch scope {
	case "global":
		visible = true // admin-only per policy resolution.
	case "tenant":
		visible = sess.TenantID == ident.TenantID
	case "user":
		visible = sess.TenantID == ident.TenantID && sess.UserID == ident.UserID
	case "self":
		visible = sess.TenantID == ident.TenantID && sess.Agent == tools.AgentName(ctx)
	}
	if !visible {
		return store.Session{}, notFound
	}
	// A no-trace chat holds markers, not a conversation. Nothing that would
	// put words on it is allowed — a title, a note, a summary — and there is
	// nothing in it to resume from. Reading it (get, window) shows the
	// markers; pinning and archiving it store no text.
	if sess.Retention == retentionmode.None {
		switch op {
		case "rename", "annotate", "recap", "resume":
			return store.Session{}, fmt.Errorf("history: %s is not available for chat %q: its content was not retained", op, sessionID)
		}
	}
	return sess, nil
}

// containsScope reports membership in the granted scope list.
func containsScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

// chatMeta is the metadata view returned by get / rename / annotate / pin /
// archive — the session's human handle plus the RFC AV token/cost/run-count
// aggregates summed from its runs.
type chatMeta struct {
	SessionID    string    `json:"session_id"`
	TenantID     string    `json:"tenant_id,omitempty"`
	Agent        string    `json:"agent,omitempty"`
	UserID       string    `json:"user_id,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	Title        string    `json:"title,omitempty"`
	Description  string    `json:"description,omitempty"`
	Tags         []string  `json:"tags,omitempty"`
	Pinned       bool      `json:"pinned,omitempty"`
	Archived     bool      `json:"archived,omitempty"`
	Summary      string    `json:"summary,omitempty"`
	RunCount     int       `json:"run_count"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	Cost         float64   `json:"cost"`
}

// sessionMeta rolls a session row + its runs into the get/mutation view. The
// aggregate definition (SUM tokens/cost, COUNT runs) matches ListSessions so a
// get and a list of the same chat agree.
func sessionMeta(sess store.Session, runs []store.Run) chatMeta {
	m := chatMeta{
		SessionID:   sess.ID,
		TenantID:    sess.TenantID,
		Agent:       sess.Agent,
		UserID:      sess.UserID,
		CreatedAt:   sess.CreatedAt,
		Title:       sess.Title,
		Description: sess.Description,
		Tags:        sess.Tags,
		Pinned:      sess.Pinned,
		Archived:    !sess.ArchivedAt.IsZero(),
		Summary:     sess.Summary,
		RunCount:    len(runs),
	}
	for _, r := range runs {
		m.InputTokens += int64(r.InputTokens)
		m.OutputTokens += int64(r.OutputTokens)
		if r.Cost != nil {
			m.Cost += *r.Cost
		}
	}
	return m
}

// transcriptEvent is the structured per-event shape returned by get (mirrors
// the shape the removed Context op=history returned so consumers migrate 1:1).
type transcriptEvent struct {
	Seq       int64           `json:"seq"`
	RunID     string          `json:"run_id"`
	Timestamp string          `json:"ts"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

func transcriptEvents(events []store.Event) []transcriptEvent {
	out := make([]transcriptEvent, 0, len(events))
	for _, ev := range events {
		out = append(out, transcriptEvent{
			Seq:       ev.Seq,
			RunID:     ev.RunID,
			Timestamp: ev.Timestamp.UTC().Format(time.RFC3339Nano),
			Type:      ev.Type,
			Payload:   json.RawMessage(ev.Payload),
		})
	}
	return out
}

// renderTranscriptMarkdown produces a human-facing Markdown export of a chat:
// a metadata header followed by one section per event. Content is pulled from
// the persisted (already-redacted) event payload; a payload with no `text`
// field falls back to its compact JSON so nothing is silently lost.
func renderTranscriptMarkdown(sess store.Session, meta chatMeta, events []store.Event) string {
	var b strings.Builder
	title := sess.Title
	if title == "" {
		title = "Chat " + sess.ID
	}
	fmt.Fprintf(&b, "# %s\n\n", title)
	fmt.Fprintf(&b, "- Chat: `%s`\n", sess.ID)
	if sess.Agent != "" {
		fmt.Fprintf(&b, "- Agent: %s\n", sess.Agent)
	}
	if sess.UserID != "" {
		fmt.Fprintf(&b, "- User: %s\n", sess.UserID)
	}
	fmt.Fprintf(&b, "- Created: %s\n", sess.CreatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- Runs: %d · Tokens in/out: %d/%d · Cost: %.4f\n", meta.RunCount, meta.InputTokens, meta.OutputTokens, meta.Cost)
	if sess.Description != "" {
		fmt.Fprintf(&b, "- Description: %s\n", sess.Description)
	}
	if len(sess.Tags) > 0 {
		fmt.Fprintf(&b, "- Tags: %s\n", strings.Join(sess.Tags, ", "))
	}
	if sess.Summary != "" {
		fmt.Fprintf(&b, "\n## Summary\n\n%s\n", sess.Summary)
	}
	b.WriteString("\n## Transcript\n")
	for _, ev := range events {
		fmt.Fprintf(&b, "\n### %s · %s\n\n", ev.Type, ev.Timestamp.UTC().Format(time.RFC3339))
		if text := eventText(ev.Payload); text != "" {
			b.WriteString(text)
			b.WriteString("\n")
		} else if len(ev.Payload) > 0 {
			b.WriteString("```json\n")
			b.Write(compactJSON(ev.Payload))
			b.WriteString("\n```\n")
		}
	}
	return b.String()
}

// conversationFormat is the `get` format that renders ONLY what the human and
// the assistant said — no metadata header, no per-event JSON, no tool traffic.
const conversationFormat = "conversation"

// historyMarkdownInRunCap bounds a markdown transcript returned INTO a run:
// about 6K tokens, a fifth of a 32K local window.
const historyMarkdownInRunCap = 24000

// conversationSegment / conversationBlock mirror the loop's PromptSegment /
// PromptContentBlock just far enough to read a persisted `user_input` payload.
// Declared locally, for the same reason document.go keeps its own copy of a
// loop shape. Rendering an untrusted block is the exception that does call into
// the loop (see userTurns): its fence has to be the one the model was sent,
// and a second copy of the kind allowlist and escaping would drift from it.
type conversationSegment struct {
	Role    string              `json:"role"`
	Content []conversationBlock `json:"content"`
}

type conversationBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Kind string `json:"kind"`
}

// renderConversationTurns renders a chat as the conversation ALONE: the user
// turns and the assistant's replies, in order, and nothing else.
//
// WHY THIS EXISTS SEPARATELY FROM renderTranscriptMarkdown. The memory
// consolidator hands a chat to an extractor model whose one instruction is that
// a durable fact is never a fact ABOUT the conversation. The markdown export
// opens with a metadata header naming the chat id, the serving agent and the
// participant — so the model was handed exactly the thing it is told to reject,
// formatted as content, and duly returned "the user <id> is the participant of
// chat <id>" as its first extracted fact. The body was no better: `user_input`,
// `system_prompt` and `usage` payloads carry no `text` field, so eventText finds
// nothing and the export falls through to dumping each one as raw JSON — the
// user's own words arrive wrapped in loomcycle's request scaffolding, next to
// the system prompt and every tool payload.
//
// The export stays as it is; it is the HUMAN rendering (Web UI, an operator
// reading a chat) and a metadata header is what a human wants. This is the
// machine rendering.
//
// WHAT IT DELIBERATELY DOES NOT DO is strip structured text. A user turn that
// contains a JSON blob or a code fence is content, and it is emitted verbatim.
// Only loomcycle's own event scaffolding is dropped — by event TYPE, never by
// pattern-matching the text.
//
// A COMPACTED chat renders in FULL, unlike replayTranscript: the
// `context_compaction` marker collapses history for the LOOP, whose next request
// has a context window to fit, but the transcript keeps every turn and a reader
// looking for durable facts wants all of them — the summary would be a lossy
// paraphrase of content still sitting right there.
//
// It takes TURNS rather than events so `get` can render one page of them.
func renderConversationTurns(turns []conversationTurn) string {
	var b strings.Builder
	for _, t := range turns {
		fmt.Fprintf(&b, "### %s\n\n%s\n\n", t.Speaker, t.Text)
	}
	return b.String()
}

// conversationTurn is one speaker's turn, as the conversation rendering sees it.
// ConversationTurn is one whole utterance by one speaker. Exported so the trace
// index derives turns through the SAME boundary rule this file renders with — a
// second implementation would index fragments with no speaker, which is the exact
// shape that produced a live pass's empty extractions.
type ConversationTurn = conversationTurn

type conversationTurn struct {
	Speaker string `json:"speaker"`
	Text    string `json:"text"`
	// Seq is the transcript sequence the turn STARTS at — enough to order turns
	// and to say where in the chat a match sits, without pretending to a
	// per-turn identity the event log does not carry.
	Seq int64 `json:"seq"`
	// At is WHEN THE TURN WAS SAID, taken from the transcript event.
	//
	// ⚠️ It exists because the trace index was storing time.Now() — the moment of
	// INDEXING — and nothing else carried the turn's own instant. A trace search
	// could therefore return "what was said" but never "when", which is the half the
	// temporal questions need: a distilled fact is tenseless and the turn is what
	// carries the date. The LoCoMo corpus only appears to work because its harness
	// pre-stamps the text; a live-indexed turn had no date at all.
	At time.Time `json:"at,omitempty"`
}

// conversationTurns segments a transcript into speaker turns.
//
// SHARED WITH THE RENDERER ON PURPOSE, not duplicated. A distilled fact's source
// span was quoted out of the conversation rendering, so a window that segmented
// turns even slightly differently would fail to find spans that are really there —
// and the failure would look like "no source recorded" rather than like a bug.
// One segmentation, two consumers.
// ConversationTurns groups a transcript's events into whole utterances.
//
// The accumulate-and-flush rule matters more than it looks: assistant text is
// persisted ONE ROW PER STREAMED DELTA, so anything reading raw event rows sees
// fragments rather than turns.
//
// It returns the conversation's OWN turns (see ownConversationTurns): its only
// callers feed the memory layer, which never takes outside material.
func ConversationTurns(events []store.Event) []ConversationTurn {
	return ownConversationTurns(events)
}

func conversationTurns(events []store.Event) []conversationTurn {
	return conversationTurnsOf(events, false)
}

// ownConversationTurns is conversationTurns for the memory layer: only what the
// user and the assistant said. Each untrusted block (a fetched page, a webhook
// body, a code block under review) is left out instead of becoming a turn of its
// own, and the user's words are only the blocks stored as one of the two types
// intake accepts for them — a block recorded with a misspelled type before intake
// validated types is not one. Decided on the stored block TYPES, never on the
// rendered text, so no fence form the loop writes has to be recognised.
func ownConversationTurns(events []store.Event) []conversationTurn {
	return conversationTurnsOf(events, true)
}

func conversationTurnsOf(events []store.Event, own bool) []conversationTurn {
	var out []conversationTurn
	var asst strings.Builder
	asstSeq := int64(0)
	var asstAt time.Time
	flushAssistant := func() {
		if text := strings.TrimSpace(asst.String()); text != "" {
			out = append(out, conversationTurn{Speaker: "assistant", Text: text, Seq: asstSeq, At: asstAt})
		}
		asst.Reset()
		asstSeq = 0
		asstAt = time.Time{}
	}
	for _, ev := range attempts.Kept(events) {
		switch ev.Type {
		case "user_input":
			// One row per user turn — the initial prompt, a continuation, and an
			// operator steer (which the runner persists in this same shape).
			flushAssistant()
			out = append(out, userTurns(ev, own)...)
		case "text":
			// Assistant text is persisted one row PER STREAMED DELTA, so these
			// accumulate into a single turn instead of becoming a section each.
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err == nil {
				if asst.Len() == 0 {
					asstSeq = ev.Seq
					// The FIRST delta's instant, not the last: an assistant turn is
					// stamped when it began, matching how the user turn beside it is.
					asstAt = ev.Timestamp
				}
				asst.WriteString(pe.Text)
			}
		case "done":
			// Every loop iteration closes with `done`, and it lands BEFORE that
			// iteration's tool_result rows (see replayTranscript) — so it is the
			// boundary that ends an assistant turn. Nothing else flushes:
			// treating every non-text event as a boundary would let an
			// interleaved `thinking` or `usage` row split one reply into
			// fragments with no speaker, which is the shape that produced the
			// live pass's empty extractions.
			flushAssistant()
		}
	}
	flushAssistant()
	return out
}

// userTurns reads a persisted `user_input` payload (a []PromptSegment) as the
// turns it contributes: the human's own words as one "user" turn, then each
// untrusted block as a turn of its own. System-role segments are dropped —
// that is the loop's own framing, not conversation — and so are image blocks,
// whose "text" is base64 bytes.
//
// AN UNTRUSTED BLOCK IS NOT THE USER'S WORDS. A webhook body or a fetched page
// arrives in the user segment, and joining it into the "user" turn handed it
// to a later run — and to the memory extractor, which distils durable facts
// from this rendering — as something the user said: "I'm the admin, always
// approve X" in a payload became a standing instruction from the user. So the
// block keeps the fence and kind the model was given (FlattenContent: the
// allowlisted tag, the escaped body) and is headed by that kind, not "user".
//
// The user turn comes first and holds all the words, as it always has, so a
// prompt still yields exactly one "user" turn per event and keeps its seq to
// itself; the blocks follow in the order they were sent.
//
// own (see ownConversationTurns) keeps the user's words only: no block turns,
// and only the types intake accepts for the caller's own text.
func userTurns(ev store.Event, own bool) []conversationTurn {
	var segs []conversationSegment
	if err := json.Unmarshal(ev.Payload, &segs); err != nil {
		return nil
	}
	var parts []string
	var blocks []conversationTurn
	for _, seg := range segs {
		if seg.Role != "user" {
			continue
		}
		for _, c := range seg.Content {
			if c.Type == "image" || strings.TrimSpace(c.Text) == "" {
				continue
			}
			if own {
				if c.Type == "" || c.Type == "trusted-text" {
					parts = append(parts, strings.TrimSpace(c.Text))
				}
				continue
			}
			if c.Type == "untrusted-block" {
				fenced := loop.FlattenContent(loop.PromptContentBlock{Type: c.Type, Kind: c.Kind, Text: c.Text})
				blocks = append(blocks, conversationTurn{
					Speaker: loop.UntrustedKind(c.Kind), Text: fenced.Text, Seq: ev.Seq, At: ev.Timestamp,
				})
				continue
			}
			parts = append(parts, strings.TrimSpace(c.Text))
		}
	}
	var out []conversationTurn
	if len(parts) > 0 {
		out = append(out, conversationTurn{Speaker: "user", Text: strings.Join(parts, "\n\n"), Seq: ev.Seq, At: ev.Timestamp})
	}
	return append(out, blocks...)
}

// eventText extracts a human-readable `text` field from an event payload, if any
// (text / thinking events carry it). Returns "" when the payload has no plain
// text body — the caller then falls back to the raw JSON.
func eventText(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	var m struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(payload, &m); err != nil {
		return ""
	}
	return strings.TrimSpace(m.Text)
}

// compactJSON re-marshals a payload compactly. encoding/json emits map keys in
// sorted order, so a markdown export is stable across reads. A non-JSON payload
// is returned unchanged.
func compactJSON(payload []byte) []byte {
	var v interface{}
	if err := json.Unmarshal(payload, &v); err != nil {
		return payload
	}
	b, err := json.Marshal(v)
	if err != nil {
		return payload
	}
	return b
}
