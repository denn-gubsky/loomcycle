package loop

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// context_evict.go — taking tool results out of the context the model is sent
// (RFC JN). The agent asks through Context op=evict (tools.ContextEvictor);
// the loop replaces the text at an iteration boundary, at once or at a moment
// that does not waste the prompt cache. The transcript keeps the result, and a
// rebuilt history goes through the same ApplyEviction, so it equals the live
// one.

const (
	evictHandleHexChars   = 8
	evictItemsDefault     = 20
	evictItemsMax         = 100
	evictReasonMaxChars   = 200
	evictInputMaxChars    = 120
	evictToolNameMaxChars = 100

	evictStubOpen  = "[tool result evicted from context: "
	evictStubClose = " Call the tool again if you need this content.]"

	// Values of tools.EvictOutcome.Applied.
	evictAppliedNextCall = "next_call"
	evictAppliedDeferred = "deferred"
)

// Values of providers.ContextEvictEventInfo.Trigger: who chose the results.
const (
	evictTriggerSelf       = "self"       // the agent, with Context op=evict
	evictTriggerPolicy     = "policy"     // context.evict.tool_results, by age and size
	evictTriggerDuplicate  = "duplicate"  // a repeated call returned the same text
	evictTriggerSuperseded = "superseded" // a repeated read returned newer text
	evictTriggerUnload     = "unload"     // the agent, with Skill op=unload
)

// When a deferred eviction pays for itself. These are an ASSUMPTION, not a
// measurement: prices are multiples of the input price as Anthropic charges a
// 5-minute cache (a read 0.1, a write 1.25), and a run is taken to make about
// 20 more calls. Evicting S tokens saves a cached read of S on each of those
// calls; it costs writing again the T tokens that follow the first change,
// which would otherwise have been read (1.25 - 0.1 = 1.15).
const (
	evictCacheReadPrice = 0.1
	evictRewritePrice   = 1.15
	evictHorizonCalls   = 20
)

// evictImageTokens is what one picture in a tool result is taken to cost. An
// ASSUMPTION: about what Claude charges for one at the 1568-pixel edge tool
// pictures are scaled to (tools.MaxImageEdge); a smaller one costs less. Only
// the eviction arithmetic uses it: estimateMessageTokens counts text alone.
const evictImageTokens = 1600

// How long a provider keeps a cached prompt that is not read. Only Anthropic
// lets a run choose (prompt_cache.ttl); the others document minutes, so they
// are taken to keep it as long as Anthropic's default.
const (
	promptCacheLifetime     = 5 * time.Minute
	promptCacheLifetimeLong = time.Hour
)

// EvictHandle is the handle of a tool result in Context op=context_items: a
// function of its tool_use id alone, so it survives a resume.
func EvictHandle(toolUseID string) string {
	return evictHandleN(toolUseID, evictHandleHexChars)
}

func evictHandleN(toolUseID string, n int) string {
	sum := sha256.Sum256([]byte(toolUseID))
	return "r" + hex.EncodeToString(sum[:])[:n]
}

// EvictStub is the text that stands in for an evicted tool result. It is
// built from what the transcript holds — the call and the reason — so replay
// writes the same bytes.
func EvictStub(toolName string, input json.RawMessage, reason string) string {
	var b strings.Builder
	b.WriteString(evictStubHead(toolName, input))
	if r := strings.TrimRight(evictReason(reason), ". "); r != "" {
		b.WriteString(" Reason: " + r + ".")
	}
	b.WriteString(evictStubClose)
	return b.String()
}

func evictStubHead(toolName string, input json.RawMessage) string {
	return evictStubOpen + evictShownCall(toolName, input) + "."
}

// evictShownCall names a call in a stub: the tool, and its input where that
// may be shown.
func evictShownCall(toolName string, input json.RawMessage) string {
	call := clipWords(toolName, evictToolNameMaxChars)
	if in := evictShownInput(toolName, input); in != "" {
		call += " " + in
	}
	return call
}

// evictStubFor is the stub an eviction made by trigger leaves. One trigger has
// its own: a result that repeats an earlier one must not send the agent off to
// call the tool a third time.
func evictStubFor(trigger, toolName string, input json.RawMessage, reason string) string {
	switch trigger {
	case evictTriggerDuplicate:
		return evictSameStub(toolName, input)
	case evictTriggerUnload:
		if name, ok := invokedSkill(toolName, input); ok {
			return skillUnloadStub(name)
		}
	}
	return EvictStub(toolName, input, reason)
}

// evictReason bounds the agent's reason to one short line. The stub stays in
// the context for the rest of the run, and the event is stored and streamed.
//
// Only its first line is kept. The redactors match a secret whole, and
// clipWords joins lines with spaces: a secret that spans lines (a PEM key)
// would reach the stub and the stored event in a form neither of them knows.
func evictReason(reason string) string {
	reason = strings.TrimLeft(reason, " \t\r\n")
	if i := strings.IndexAny(reason, "\r\n"); i >= 0 {
		reason = reason[:i]
	}
	return clipWords(reason, evictReasonMaxChars)
}

// evictShownInput is the input summary of a call to tool, "" for a tool whose
// input carries a secret (a credential's value, a passphrase, plaintext to
// encrypt). The transcript stores those inputs masked; a summary of the live
// one would put the secret into the stub and into a Context op=context_items
// result, both of which are stored, and a replay building its stub from the
// masked copy would no longer write the live run's bytes.
func evictShownInput(tool string, input json.RawMessage) string {
	switch strings.ToLower(tool) {
	case "credentialdef", "crypto":
		return ""
	}
	return evictInputSummary(input)
}

// evictInputSummary is a tool call's input on one short line, "" when there is
// none to show.
//
// The input is decoded and written again, not compacted: the stored copy of a
// call may have been rewritten the same way (redact.Redactor.Bytes sorts its
// keys, json.Marshal escapes <, > and &), and the live stub must equal the
// one a replay builds from that copy. op leads when there is one, because it
// says more about a call than whichever key sorts first.
func evictInputSummary(input json.RawMessage) string {
	var v any
	if len(input) == 0 || json.Unmarshal(input, &v) != nil || v == nil {
		return ""
	}
	m, isObject := v.(map[string]any)
	if isObject && len(m) == 0 {
		return ""
	}
	lead := ""
	if op, ok := m["op"].(string); ok {
		lead = `{"op":` + compactJSON(op)
		delete(m, "op")
		if len(m) == 0 {
			return clipWords(lead+"}", evictInputMaxChars)
		}
		lead += ","
	}
	s := compactJSON(v)
	if lead != "" {
		s = lead + strings.TrimPrefix(s, "{")
	}
	return clipWords(s, evictInputMaxChars)
}

// compactJSON is v, a value json.Unmarshal produced, on one line without
// HTML escapes.
func compactJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// clipWords is s on one line, at most max characters. A longer text is cut
// before the word (up to a space or a quote) the limit falls in: secrets are
// masked by matching them whole (the redact context plugin, the transcript's
// redactor), and half of one would pass both.
func clipWords(s string, max int) string {
	s = strings.Join(strings.FieldsFunc(strings.ToValidUTF8(s, "\uFFFD"), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	cut := max - 1 // room for the ellipsis
	for cut > 0 && !isWordBreak(r[cut]) && !isWordBreak(r[cut-1]) {
		cut--
	}
	return strings.TrimRight(string(r[:cut]), " ") + "…"
}

func isWordBreak(r rune) bool { return r == ' ' || r == '"' }

// toolResultRef is one tool result in a history, with the call it answers.
type toolResultRef struct {
	msg, block int
	id         string
	tool       string
	input      json.RawMessage
	text       string
	images     int
	evicted    bool
	// same: the stub says the result repeated an earlier one (evicted is set
	// too).
	same bool
	// failed: the tool answered with an error.
	failed bool
}

// weight is what the result takes of the context, in characters.
func (r toolResultRef) weight() int {
	return utf8.RuneCountInString(r.text) + r.images*evictImageTokens*4
}

// frees is the text an eviction for reason takes out, less its stub. ok is
// false when that would not shrink the context, which counts the pictures too.
func (r toolResultRef) frees(reason string) (chars int, ok bool) {
	return r.freesWith(EvictStub(r.tool, r.input, reason))
}

func (r toolResultRef) freesWith(stub string) (chars int, ok bool) {
	chars = utf8.RuneCountInString(r.text) - utf8.RuneCountInString(stub)
	return max(chars, 0), chars > 0 || r.images > 0
}

// evictTokens estimates msgs for the eviction arithmetic, pictures included.
func evictTokens(msgs []providers.Message) int {
	n := estimateMessageTokens(msgs)
	for _, m := range msgs {
		for _, c := range m.Content {
			n += len(c.Images) * evictImageTokens
		}
	}
	return n
}

// evictableResults lists the tool results in msgs an eviction can name, in
// order. An id used twice names its last result, and none from the later call
// until that one is answered: Ollama and Gemini issue no ids, and the loop's
// own restart with every run of a session (synthToolUseID makes them unique in
// evicting runs only), so a history can hold both.
//
// Left out: a result with no call in the history (no stub can be built for
// it), and one the loop wrote itself for a call that never ran — it is not in
// the transcript, so a replay could not evict it, and it is shorter than its
// stub.
func evictableResults(msgs []providers.Message) []toolResultRef {
	calls := map[string]providers.ContentBlock{}
	var refs []toolResultRef
	at := map[string]int{}
	for i, m := range msgs {
		for j, c := range m.Content {
			if c.Type == "tool_use" {
				calls[c.ToolUseID] = c
				if k, reused := at[c.ToolUseID]; reused {
					refs[k].msg = -1
				}
			}
			if c.Type != "tool_result" {
				continue
			}
			call, ok := calls[c.ToolUseID]
			if !ok || isRuntimeToolResult(c) {
				continue
			}
			if k, dup := at[c.ToolUseID]; dup {
				refs[k].msg = -1
			}
			at[c.ToolUseID] = len(refs)
			same := isSameStub(c, call)
			refs = append(refs, toolResultRef{msg: i, block: j, id: c.ToolUseID,
				tool: call.ToolName, input: call.ToolInput, text: c.Text, images: len(c.Images),
				evicted: same || isEvictStub(c, call) || isSkillUnloadStub(c, call), same: same, failed: c.IsError})
		}
	}
	out := refs[:0]
	for _, r := range refs {
		if r.msg >= 0 {
			out = append(out, r)
		}
	}
	return out
}

// isEvictStub reports whether a tool_result is already a stub. It must match
// the stub of its own call, so a page that merely quotes one is not taken for
// evicted.
func isEvictStub(c, call providers.ContentBlock) bool {
	return strings.HasPrefix(c.Text, evictStubOpen) && strings.HasSuffix(c.Text, evictStubClose) &&
		strings.HasPrefix(c.Text, evictStubHead(call.ToolName, call.ToolInput))
}

func isRuntimeToolResult(c providers.ContentBlock) bool {
	return c.IsError && (c.Text == orphanToolResultText || c.Text == cancelledToolResultText || c.Text == notRunToolResultText)
}

// evictHandles names refs, index for index. Handles that collide are all
// lengthened until they differ: which one a short handle meant would depend on
// what else is in the history, so it stops naming either.
func evictHandles(refs []toolResultRef) []string {
	n := make([]int, len(refs))
	for i := range n {
		n[i] = evictHandleHexChars
	}
	for {
		out := make([]string, len(refs))
		seen := map[string]int{}
		for i, r := range refs {
			out[i] = evictHandleN(r.id, n[i])
			seen[out[i]]++
		}
		clash := false
		for i, h := range out {
			if seen[h] > 1 && n[i] < 2*sha256.Size {
				n[i]++
				clash = true
			}
		}
		if !clash {
			return out
		}
	}
}

// ApplyEviction replaces the named tool results in msgs with their stubs. It
// returns the new history, the ids it replaced and the characters freed. An id
// is left out when it names no result here, one already evicted, or one its
// stub would not shrink.
//
// msgs is not changed — a prompt snapshot, a compaction's tail or a tool still
// reading the history may share it — and only the messages touched are copied.
func ApplyEviction(msgs []providers.Message, toolUseIDs []string, reason string) ([]providers.Message, []string, int) {
	return applyEviction(msgs, toolUseIDs, reason, evictTriggerSelf, false)
}

// ReplayEviction carries out a stored "applied" event on a rebuilt history. It
// replaces every result the event names without weighing it again: the live
// loop did, on text the stored copy may hold masked, which has another length.
func ReplayEviction(msgs []providers.Message, applied providers.ContextEvictEventInfo) []providers.Message {
	out, _, _ := applyEviction(msgs, applied.ToolUseIDs, applied.Reason, applied.Trigger, true)
	return out
}

func applyEviction(msgs []providers.Message, toolUseIDs []string, reason, trigger string, weighed bool) ([]providers.Message, []string, int) {
	refs := map[string]toolResultRef{}
	for _, r := range evictableResults(msgs) {
		refs[r.id] = r
	}
	out, copied, freed := msgs, map[int]bool{}, 0
	var done []string
	for _, id := range toolUseIDs {
		r, ok := refs[id]
		if !ok || r.evicted {
			continue
		}
		stub := evictStubFor(trigger, r.tool, r.input, reason)
		chars, shrinks := r.freesWith(stub)
		if !shrinks && !weighed {
			continue
		}
		r.evicted = true
		refs[id] = r
		if len(copied) == 0 {
			out = append([]providers.Message(nil), msgs...)
		}
		if !copied[r.msg] {
			copied[r.msg] = true
			out[r.msg].Content = append([]providers.ContentBlock(nil), out[r.msg].Content...)
		}
		b := &out[r.msg].Content[r.block]
		b.Text = stub
		b.Images = nil
		// The stub is the runtime's text around the model's own words, and
		// what made the result untrusted is gone: fenced, it would read as
		// fetched content. NotRetained and NotCaptured stay: they only keep
		// text out of records, and erring that way costs nothing.
		b.Untrusted = ""
		done = append(done, id)
		freed += chars
	}
	return out, done, freed
}

// PendingEviction is an eviction asked for and not yet applied.
type PendingEviction struct {
	ToolUseID string
	Reason    string
	Trigger   string
	Now       bool
}

// PendingEvictions are a run's, in the order they were asked for. The live
// loop and a transcript replay keep them with the same methods.
type PendingEvictions []PendingEviction

// Add returns p with a request's evictions. One asked for again keeps its
// place; a wish for "now" is never taken back, and a later reason wins.
func (p PendingEvictions) Add(req providers.ContextEvictEventInfo) PendingEvictions {
	out := append(PendingEvictions(nil), p...)
next:
	for _, id := range req.ToolUseIDs {
		for i := range out {
			if out[i].ToolUseID == id {
				out[i].Now = out[i].Now || req.Now
				if req.Reason != "" {
					out[i].Reason = req.Reason
				}
				continue next
			}
		}
		out = append(out, PendingEviction{ToolUseID: id, Reason: req.Reason, Trigger: req.Trigger, Now: req.Now})
	}
	return out
}

// Without returns p less the evictions of ids.
func (p PendingEvictions) Without(ids []string) PendingEvictions {
	return p.keep(func(id string) bool {
		for _, x := range ids {
			if x == id {
				return false
			}
		}
		return true
	})
}

// In returns the evictions whose result is still in msgs in full. A result a
// compaction removed must be forgotten, not kept: its id may be used again.
func (p PendingEvictions) In(msgs []providers.Message) PendingEvictions {
	if len(p) == 0 {
		return nil
	}
	full := map[string]bool{}
	for _, r := range evictableResults(msgs) {
		full[r.id] = !r.evicted
	}
	return p.keep(func(id string) bool { return full[id] })
}

func (p PendingEvictions) keep(ok func(id string) bool) PendingEvictions {
	var out PendingEvictions
	for _, e := range p {
		if ok(e.ToolUseID) {
			out = append(out, e)
		}
	}
	return out
}

func (p PendingEvictions) now() bool {
	for _, e := range p {
		if e.Now {
			return true
		}
	}
	return false
}

// apply carries out all of p, one event per reason, and returns the new
// history with those events.
func (p PendingEvictions) apply(msgs []providers.Message) ([]providers.Message, []providers.ContextEvictEventInfo) {
	var infos []providers.ContextEvictEventInfo
	for len(p) > 0 {
		reason, trigger := p[0].Reason, p[0].Trigger
		var ids []string
		var rest PendingEvictions
		for _, e := range p {
			if e.Reason == reason && e.Trigger == trigger {
				ids = append(ids, e.ToolUseID)
			} else {
				rest = append(rest, e)
			}
		}
		p = rest
		var freed int
		if msgs, ids, freed = applyEviction(msgs, ids, reason, trigger, false); len(ids) > 0 {
			infos = append(infos, providers.ContextEvictEventInfo{Phase: providers.ContextEvictApplied,
				ToolUseIDs: ids, Reason: reason, Trigger: trigger, FreedChars: freed})
		}
	}
	return msgs, infos
}

// EvictionCarry is what a run that continues a stored conversation takes over
// about evictions: those still pending, and the last model call made on that
// conversation, which says whether its prompt may still be cached.
type EvictionCarry struct {
	Pending  PendingEvictions
	LastCall LastModelCall
}

// LastModelCall is the last model call made on a conversation. The zero value
// means none is known.
type LastModelCall struct {
	At       time.Time
	Provider string
	// Model is the one asked for; in a transcript, the one the provider
	// reported.
	Model string
	// ReadCache: a call to the pair has read cached prompt tokens, which is
	// how an automatic cache (OpenAI, DeepSeek, Gemini) shows itself.
	ReadCache bool
}

// Then is the state after a further call.
func (l LastModelCall) Then(at time.Time, provider, model string, cacheReadTokens int) LastModelCall {
	return LastModelCall{At: at, Provider: provider, Model: model,
		ReadCache: cacheReadTokens > 0 || (l.ReadCache && l.servedBy(provider, model))}
}

// servedBy reports whether the call went to this provider and model, so that
// its cache is the one the next call would read. A provider may report the
// dated version of the model asked for ("m" as "m-2026-05-01"), so a longer
// name passes; taking two such models for one only makes an eviction wait.
func (l LastModelCall) servedBy(provider, model string) bool {
	return !l.At.IsZero() && l.Provider == provider && (l.Model == "" || strings.HasPrefix(l.Model, model))
}

// evictTiming is what evictionsDue decides on, for the provider that serves
// the next call.
type evictTiming struct {
	apply     string // context.evict.apply, "" when unset
	now       bool   // a pending request asked for when:"now"
	local     bool   // the provider runs on the operator's own hardware
	cached    bool   // the provider caches this conversation
	rewritten bool   // a compaction or recap rewrote the history at this boundary
	pressure  bool   // the window is as full as when the run would distil it
	called    bool   // this provider and model made the last call
	idle      time.Duration
	lifetime  time.Duration // how long an unread cache lives
	saved     int           // tokens the evictions free
	tail      int           // cached tokens that are written again if they are applied
}

// evictionsDue reports whether pending evictions are applied at this boundary.
// A hosted provider charges a tenth for what it reads from its cache, and
// changing an early message makes it write everything after it again, so there
// an eviction waits until it is free or pays for itself. A local model has a
// small window and no per-token price: its context size matters more.
func evictionsDue(t evictTiming) bool {
	switch {
	case t.now || t.apply == config.ContextEvictApplyNow:
		return true
	case t.apply != config.ContextEvictApplyDeferred && (t.local || !t.cached):
		return true
	case t.rewritten || t.pressure:
		return true
	case !t.called || t.idle > t.lifetime:
		return true
	}
	return evictCacheReadPrice*float64(t.saved)*evictHorizonCalls >= evictRewritePrice*float64(t.tail)
}

// weigh fills in what applying pending to msgs saves and costs. The last call's
// prompt ended before its answer, so nothing from the last assistant turn on is
// in the cache yet, and changing it costs nothing.
func (t evictTiming) weigh(msgs []providers.Message, pending PendingEvictions) evictTiming {
	t.now = pending.now()
	want := map[string]bool{}
	for _, e := range pending {
		want[e.ToolUseID] = true
	}
	first := len(msgs)
	for _, r := range evictableResults(msgs) {
		if want[r.id] && r.msg < first {
			first = r.msg
		}
	}
	cachedEnd := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			cachedEnd = i
			break
		}
	}
	after, _ := pending.apply(msgs) // the same turns, index for index
	t.tail = 0
	if first < cachedEnd {
		t.tail = evictTokens(after[first:cachedEnd])
	}
	t.saved = evictTokens(msgs) - evictTokens(after)
	return t
}

// contextEvictor is the run's tools.ContextEvictor. Tools of one round run in
// parallel while the loop waits for them, and one the loop stopped waiting
// for may still be running, so tools only ever see what the loop published
// here under mu, and never change it: they queue requests, and the loop
// carries them out.
type contextEvictor struct {
	mu       sync.Mutex
	messages []providers.Message // replaced as a whole, never written through
	timing   evictTiming         // for telling the agent when, not for deciding
	pending  PendingEvictions
	results  int
	chars    int

	// emit records an event on the run, nil outside one. It is set before the
	// first tool runs and, like the background table's, called from theirs.
	emit func(providers.Event)
}

var _ tools.ContextEvictor = (*contextEvictor)(nil)

func newContextEvictor(msgs []providers.Message, pending PendingEvictions) *contextEvictor {
	e := &contextEvictor{messages: msgs, pending: pending.In(msgs)}
	for _, r := range evictableResults(msgs) {
		if r.evicted {
			e.results++
		}
	}
	return e
}

// Items implements tools.ContextEvictor.
func (e *contextEvictor) Items(limit int) []tools.ContextItem {
	if limit <= 0 {
		limit = evictItemsDefault
	}
	if limit > evictItemsMax {
		limit = evictItemsMax
	}
	e.mu.Lock()
	msgs, pending := e.messages, e.pending
	e.mu.Unlock()

	waiting := map[string]bool{}
	for _, p := range pending {
		waiting[p.ToolUseID] = true
	}
	// callsAfter[i] is how many model calls were answered after message i.
	callsAfter, n := make([]int, len(msgs)), 0
	for i := len(msgs) - 1; i >= 0; i-- {
		callsAfter[i] = n
		if msgs[i].Role == "assistant" {
			n++
		}
	}
	refs := evictableResults(msgs)
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].weight() > refs[j].weight() })
	handles := evictHandles(refs)
	items := make([]tools.ContextItem, len(refs))
	for i, r := range refs {
		items[i] = tools.ContextItem{Handle: handles[i], Tool: r.tool, Input: evictShownInput(r.tool, r.input),
			Chars: utf8.RuneCountInString(r.text), Images: r.images, CallsAgo: callsAfter[r.msg],
			Evicted: r.evicted, Pending: waiting[r.id]}
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}

// Request implements tools.ContextEvictor. Outcome.Applied is a forecast: a
// provider switch or a long wait before the next call can only bring the
// moment forward. It is empty when nothing was accepted.
//
// The request is recorded here, not when the round ends: the answer "accepted"
// is stored as soon as this tool returns, and a process that stopped while a
// tool beside it still ran would have promised an eviction no record holds.
// Recorded before it is pending, so its "applied" can never come first.
func (e *contextEvictor) Request(handles []string, reason string, now bool) tools.EvictOutcome {
	out := tools.EvictOutcome{Accepted: []string{}}
	req := providers.ContextEvictEventInfo{Phase: providers.ContextEvictRequested,
		Reason: evictReason(reason), Trigger: evictTriggerSelf, Now: now}

	e.mu.Lock()
	msgs, timing, pending := e.messages, e.timing, e.pending
	e.mu.Unlock()
	refs := evictableResults(msgs)
	byHandle := map[string]toolResultRef{}
	for i, h := range evictHandles(refs) {
		byHandle[h] = refs[i]
	}
	seen := map[string]bool{}
	for _, h := range handles {
		if seen[h] {
			continue
		}
		seen[h] = true
		r, ok := byHandle[h]
		if !ok {
			out.Unknown = append(out.Unknown, h)
			continue
		}
		if r.evicted {
			out.AlreadyEvicted = append(out.AlreadyEvicted, h)
			continue
		}
		chars, shrinks := r.frees(req.Reason)
		if !shrinks {
			out.TooSmall = append(out.TooSmall, h)
			continue
		}
		out.Accepted = append(out.Accepted, h)
		out.Chars += chars
		req.ToolUseIDs = append(req.ToolUseIDs, r.id)
	}
	if len(req.ToolUseIDs) == 0 {
		return out
	}
	out.Applied = e.ask(req, msgs, timing, pending)
	return out
}

// ask records a request and makes it pending. It returns the forecast of when
// the text is replaced.
func (e *contextEvictor) ask(req providers.ContextEvictEventInfo, msgs []providers.Message, timing evictTiming, pending PendingEvictions) string {
	applied := evictAppliedDeferred
	if evictionsDue(timing.weigh(msgs, pending.Add(req))) {
		applied = evictAppliedNextCall
	}
	if e.emit != nil {
		e.emit(providers.Event{Type: providers.EventContextEvict, ContextEvict: &req})
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pending = e.pending.Add(req)
	return applied
}

// Stats implements tools.ContextEvictor. EvictedResults counts the stubs the
// run started with too; EvictedChars counts from where this process took the
// run up, because a stub does not say how much it replaced.
func (e *contextEvictor) Stats() tools.EvictStats {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := tools.EvictStats{EvictedResults: e.results, EvictedChars: e.chars, PendingResults: len(e.pending)}
	for _, r := range evictableResults(e.messages) {
		if !r.evicted {
			st.EvictableChars += utf8.RuneCountInString(r.text)
		}
	}
	return st
}

// publish shows tools the history as the loop holds it now, the calls about to
// run included. What was pending on an id one of them uses again is dropped: an
// eviction names the result that was there when it was asked for.
func (e *contextEvictor) publish(msgs []providers.Message, t evictTiming) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.messages, e.timing, e.pending = msgs, t, e.pending.In(msgs)
}

// pendingIn drops the evictions whose result left msgs and returns the rest.
func (e *contextEvictor) pendingIn(msgs []providers.Message) PendingEvictions {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pending = e.pending.In(msgs)
	return e.pending
}

// applied records evictions carried out, and the history they left. All of
// done are settled, also one a longer reason has since made too small.
func (e *contextEvictor) applied(msgs []providers.Message, done PendingEvictions, infos []providers.ContextEvictEventInfo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.messages = msgs
	for _, p := range done {
		e.pending = e.pending.Without([]string{p.ToolUseID})
	}
	for _, in := range infos {
		e.results += len(in.ToolUseIDs)
		e.chars += in.FreedChars
	}
}

// evictionGranted reports whether the run gets an evictor: its agent holds the
// grant, and its results are what the model is sent. code-js replays its
// script from the start against the tool results in the history, so a stub in
// place of one would change what the script already read and fail the run.
func evictionGranted(opts *RunOptions) bool {
	return opts.Context != nil && opts.Context.Evict != nil && opts.Provider.ID() != codeJSProviderID
}

// evictBlock is the run's context.evict block, nil without the grant.
func (s *runState) evictBlock() *config.ContextEvict {
	if s.opts.Context == nil {
		return nil
	}
	return s.opts.Context.Evict
}

// startEvictor gives a run its evictor: one that holds the grant, and one that
// holds the Skill tool, which can unload a skill without it.
func (s *runState) startEvictor() {
	if !evictionGranted(s.opts) && !s.canUnloadSkills() {
		return
	}
	s.evictor = newContextEvictor(s.messages, s.opts.Evictions.Pending)
	s.evictor.emit = s.emit
	s.lastCall = s.opts.Evictions.LastCall
	// Every rewrite of the history says so with an event, wherever it is
	// made — at a boundary, by the operator, while the run is parked.
	emit := s.emit
	s.emit = func(ev providers.Event) {
		if ev.Type == providers.EventContextCompaction || ev.Type == providers.EventContextRecap {
			s.historyRewritten = true
		}
		emit(ev)
	}
}

// evictTiming is what the loop knows about when to evict, for the provider the
// run is on now: a fallback changes the answer.
func (s *runState) evictTiming() evictTiming {
	prov := s.opts.Provider
	caps, cache := prov.Capabilities(), promptCacheFor(s.opts.PromptCache)
	called := s.lastCall.servedBy(prov.ID(), s.opts.Model)
	t := evictTiming{
		local:    caps.Local,
		cached:   s.lastCall.ReadCache && called,
		called:   called,
		pressure: s.windowPressed(),
		idle:     s.now().Sub(s.lastCall.At),
		lifetime: promptCacheLifetime,
	}
	if caps.NativePromptCache {
		// The run places the breakpoints here, so its settings say what is
		// cached; tokens read from cache may be the system prompt alone.
		t.cached = cache.Conversation
		if cache.TTL == config.PromptCacheTTL1h {
			t.lifetime = promptCacheLifetimeLong
		}
	}
	if e := s.evictBlock(); e != nil && e.Apply != nil {
		t.apply = *e.Apply
	}
	return t
}

// windowPressed reports whether the footprint is where distillAtBoundary would
// recap or compact: the same thresholds, whether or not the run may do either.
// A run that may not has nothing but its evictions to keep it off the limit.
func (s *runState) windowPressed() bool {
	used := s.lastCtxTokens + s.pendingTokens
	return aboveBackstop(s.opts.Compaction, used, s.lastWindow) ||
		(s.recapMode && shouldAutoRecap(s.opts.Context, used, s.lastWindow, 0, -2))
}

func (s *runState) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

// noteModelCall records a finished model call for the timing above.
func (s *runState) noteModelCall(u *providers.Usage) {
	if s.evictor == nil {
		return
	}
	read := 0
	if u != nil {
		read = u.CacheReadTokens
	}
	s.lastCall = s.lastCall.Then(s.now(), s.opts.Provider.ID(), s.opts.Model, read)
}

// publishHistory shows the evictor the history the tools about to run may ask
// about.
func (s *runState) publishHistory() {
	if s.evictor != nil {
		s.evictor.publish(s.messages, s.evictTiming())
	}
}

// evictAtBoundary carries out pending evictions when their moment has come. It
// runs on both sides of the distillation gate: before it, so what is due frees
// the window first and the gate does not pay to summarise text the agent has
// let go; after it, so what still waits rides a rewrite that wastes the cache
// anyway.
func (s *runState) evictAtBoundary() {
	if s.evictor == nil {
		return
	}
	t := s.evictTiming()
	t.rewritten, s.historyRewritten = s.historyRewritten, false
	pending := s.evictor.pendingIn(s.messages)
	policy := s.evictBlock() // nil in a run that can only unload skills
	// A result that repeats an earlier one goes first and never waits: it
	// arrived after the last model call, so no cache holds it yet.
	if policy.DedupeSame() {
		if same := sameResultEvictions(s.messages, pending); len(same) > 0 {
			s.carryOutEvictions(same, nil)
		}
	}
	// What the policy picks is worked out again at every boundary, from the
	// history alone, so it needs no record until it is applied.
	all := append(append(PendingEvictions(nil), pending...), policyEvictions(s.messages, policy, s.callReadsOnly, pending)...)
	if len(all) == 0 {
		return
	}
	if !evictionsDue(t.weigh(s.messages, all)) {
		return
	}
	s.carryOutEvictions(all, pending)
}

// carryOutEvictions replaces the results of all in the history and records
// it. asked are those of all the agent asked for, now settled.
func (s *runState) carryOutEvictions(all, asked PendingEvictions) {
	before := evictTokens(s.messages)
	msgs, infos := all.apply(s.messages)
	saved := before - evictTokens(msgs)
	s.messages = msgs
	s.evictor.applied(msgs, asked, infos)
	// What the provider measured less what left, not a new estimate: chars/4
	// runs low on code and JSON, and the gate that follows decides on this.
	used := s.lastCtxTokens + s.pendingTokens
	s.lastCtxTokens = min(used, max(used-saved, estimatePromptTokens(s.preambleTokens, msgs)))
	s.pendingTokens = 0 // counted in now
	for _, info := range infos {
		s.emit(providers.Event{Type: providers.EventContextEvict, ContextEvict: &info})
	}
}

// synthToolUseID names a tool call whose provider gave it no id (Ollama), by
// its iteration and slot. Iterations count from 0 again in every run of a
// session and after a resume, so a run that can evict makes the id differ
// from those already in its history: an eviction names a result by it. A turn
// asked for again after its call failed gets ids of its own too: the calls the
// failed attempt streamed stay in the transcript.
func (s *runState) synthToolUseID(iter, slot int) string {
	base := fmt.Sprintf("lc-%d-%d", iter, slot)
	if s.attempt > 0 {
		base = fmt.Sprintf("%s-r%d", base, s.attempt)
	}
	if s.evictor == nil {
		return base
	}
	used := map[string]bool{}
	for _, m := range s.messages {
		for _, c := range m.Content {
			if c.Type == "tool_use" {
				used[c.ToolUseID] = true
			}
		}
	}
	id := base
	for n := 2; used[id]; n++ {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	return id
}
