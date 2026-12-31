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
	evictTriggerSelf     = "self"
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
	head := evictStubOpen + clipWords(toolName, evictToolNameMaxChars)
	if in := evictShownInput(toolName, input); in != "" {
		head += " " + in
	}
	return head + "."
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
	evicted    bool
}

// evictableResults lists the tool results in msgs an eviction can name, in
// order. An id used twice names its last result: Ollama issues no ids, and
// the loop's own restarted with every run of a session until evicting runs
// made theirs unique (synthToolUseID), so a stored session can hold both.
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
			refs = append(refs, toolResultRef{msg: i, block: j, id: c.ToolUseID,
				tool: call.ToolName, input: call.ToolInput, text: c.Text,
				evicted: isEvictStub(c, call)})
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
// returns the new history, the ids it replaced and the characters freed; an id
// that names no result here, or one already evicted, is left out. The live
// loop and a transcript replay both go through it.
//
// msgs is not changed — a prompt snapshot, a compaction's tail or a tool still
// reading the history may share it — and only the messages touched are copied.
func ApplyEviction(msgs []providers.Message, toolUseIDs []string, reason string) ([]providers.Message, []string, int) {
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
		b.Text = EvictStub(r.tool, r.input, reason)
		b.Images = nil
		// The stub is the runtime's text around the model's own words, and
		// what made the result untrusted is gone: fenced, it would read as
		// fetched content. NotRetained and NotCaptured stay: they only keep
		// text out of records, and erring that way costs nothing.
		b.Untrusted = ""
		done = append(done, id)
		freed += utf8.RuneCountInString(r.text) - utf8.RuneCountInString(b.Text)
	}
	if freed < 0 {
		freed = 0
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
		if msgs, ids, freed = ApplyEviction(msgs, ids, reason); len(ids) > 0 {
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
	// ReadCache: a call to Provider has read cached prompt tokens, which is
	// how an automatic cache (OpenAI, DeepSeek, Gemini) shows itself.
	ReadCache bool
}

// Then is the state after a further call.
func (l LastModelCall) Then(at time.Time, provider string, cacheReadTokens int) LastModelCall {
	return LastModelCall{At: at, Provider: provider,
		ReadCache: cacheReadTokens > 0 || (l.ReadCache && l.Provider == provider)}
}

// evictTiming is what evictionsDue decides on, for the provider that serves
// the next call.
type evictTiming struct {
	apply     string // context.evict.apply, "" when unset
	now       bool   // a pending request asked for when:"now"
	local     bool   // the provider runs on the operator's own hardware
	cached    bool   // the provider caches this conversation
	rewritten bool   // a compaction or recap rewrote the history at this boundary
	called    bool   // this provider has served the conversation
	idle      time.Duration
	lifetime  time.Duration // how long an unread cache lives
	saved     int           // tokens the evictions free
	tail      int           // tokens after the first one, written again if they are applied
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
	case t.rewritten:
		return true
	case !t.called || t.idle > t.lifetime:
		return true
	}
	return evictCacheReadPrice*float64(t.saved)*evictHorizonCalls > evictRewritePrice*float64(t.tail)
}

// weigh fills in what applying pending to msgs saves and costs.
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
	if first < len(msgs) {
		t.tail = estimateMessageTokens(msgs[first+1:])
	}
	after, _ := pending.apply(msgs)
	t.saved = estimateMessageTokens(msgs) - estimateMessageTokens(after)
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
	unsaid   []providers.ContextEvictEventInfo // requests not yet emitted
	results  int
	chars    int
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
	handles := evictHandles(refs)
	items := make([]tools.ContextItem, len(refs))
	for i, r := range refs {
		items[i] = tools.ContextItem{Handle: handles[i], Tool: r.tool, Input: evictShownInput(r.tool, r.input),
			Chars: utf8.RuneCountInString(r.text), CallsAgo: callsAfter[r.msg],
			Evicted: r.evicted, Pending: waiting[r.id]}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Chars > items[j].Chars })
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}

// Request implements tools.ContextEvictor. Outcome.Applied is a forecast: a
// provider switch or a long wait before the next call can only bring the
// moment forward. It is empty when nothing was accepted.
func (e *contextEvictor) Request(handles []string, reason string, now bool) tools.EvictOutcome {
	out := tools.EvictOutcome{Accepted: []string{}}
	req := providers.ContextEvictEventInfo{Phase: providers.ContextEvictRequested,
		Reason: evictReason(reason), Trigger: evictTriggerSelf, Now: now}

	e.mu.Lock()
	defer e.mu.Unlock()
	refs := evictableResults(e.messages)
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
		switch r, ok := byHandle[h]; {
		case !ok:
			out.Unknown = append(out.Unknown, h)
		case r.evicted:
			out.AlreadyEvicted = append(out.AlreadyEvicted, h)
		default:
			out.Accepted = append(out.Accepted, h)
			out.Chars += utf8.RuneCountInString(r.text)
			req.ToolUseIDs = append(req.ToolUseIDs, r.id)
		}
	}
	if len(req.ToolUseIDs) == 0 {
		return out
	}
	e.pending = e.pending.Add(req)
	e.unsaid = append(e.unsaid, req)
	out.Applied = evictAppliedDeferred
	if evictionsDue(e.timing.weigh(e.messages, e.pending)) {
		out.Applied = evictAppliedNextCall
	}
	return out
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

// publish shows tools the history as the loop holds it now.
func (e *contextEvictor) publish(msgs []providers.Message, t evictTiming) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.messages, e.timing = msgs, t
}

// takeUnsaid hands over the requests not yet emitted.
func (e *contextEvictor) takeUnsaid() []providers.ContextEvictEventInfo {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.unsaid
	e.unsaid = nil
	return out
}

// pendingIn drops the evictions whose result left msgs and returns the rest.
func (e *contextEvictor) pendingIn(msgs []providers.Message) PendingEvictions {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pending = e.pending.In(msgs)
	return e.pending
}

// applied records evictions carried out, and the history they left.
func (e *contextEvictor) applied(msgs []providers.Message, infos []providers.ContextEvictEventInfo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.messages = msgs
	for _, in := range infos {
		e.pending = e.pending.Without(in.ToolUseIDs)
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

// startEvictor gives a run that holds the grant its evictor.
func (s *runState) startEvictor() {
	if !evictionGranted(s.opts) {
		return
	}
	s.evictor = newContextEvictor(s.messages, s.opts.Evictions.Pending)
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
	t := evictTiming{
		local:    caps.Local,
		cached:   s.lastCall.ReadCache && s.lastCall.Provider == prov.ID(),
		called:   !s.lastCall.At.IsZero() && s.lastCall.Provider == prov.ID(),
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
	if a := s.opts.Context.Evict.Apply; a != nil {
		t.apply = *a
	}
	return t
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
	s.lastCall = s.lastCall.Then(s.now(), s.opts.Provider.ID(), read)
}

// publishHistory shows the evictor the history the tools about to run may ask
// about.
func (s *runState) publishHistory() {
	if s.evictor != nil {
		s.evictor.publish(s.messages, s.evictTiming())
	}
}

// emitEvictRequests records the evictions asked for since the last time. From
// the loop's goroutine, so the row lands after its round's tool results.
func (s *runState) emitEvictRequests() {
	if s.evictor == nil {
		return
	}
	for _, info := range s.evictor.takeUnsaid() {
		s.emit(providers.Event{Type: providers.EventContextEvict, ContextEvict: &info})
	}
}

// evictAtBoundary carries out pending evictions when their moment has come.
// After the distillation gate, so an eviction rides a rewrite that wastes the
// cache anyway.
func (s *runState) evictAtBoundary() {
	if s.evictor == nil {
		return
	}
	s.emitEvictRequests()
	t := s.evictTiming()
	t.rewritten, s.historyRewritten = s.historyRewritten, false
	pending := s.evictor.pendingIn(s.messages)
	if len(pending) == 0 || s.opts.Provider.ID() == codeJSProviderID {
		return
	}
	if !evictionsDue(t.weigh(s.messages, pending)) {
		return
	}
	msgs, infos := pending.apply(s.messages)
	s.messages = msgs
	s.evictor.applied(msgs, infos)
	s.lastCtxTokens = estimatePromptTokens(s.preambleTokens, s.messages)
	for _, info := range infos {
		s.emit(providers.Event{Type: providers.EventContextEvict, ContextEvict: &info})
	}
}

// synthToolUseID names a tool call whose provider gave it no id (Ollama), by
// its iteration and slot. Iterations count from 0 again in every run of a
// session and after a resume, so a run that can evict makes the id differ
// from those already in its history: an eviction names a result by it.
func (s *runState) synthToolUseID(iter, slot int) string {
	base := fmt.Sprintf("lc-%d-%d", iter, slot)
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
