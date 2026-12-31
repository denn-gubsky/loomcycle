package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// fakeEvictor stands in for the loop. It records what the tool asked for.
type fakeEvictor struct {
	items   []tools.ContextItem
	outcome tools.EvictOutcome
	stats   tools.EvictStats

	calls   int
	limit   int
	handles []string
	reason  string
	now     bool
}

func (f *fakeEvictor) Items(limit int) []tools.ContextItem {
	f.calls++
	f.limit = limit
	return f.items
}

func (f *fakeEvictor) Request(handles []string, reason string, now bool) tools.EvictOutcome {
	f.calls++
	f.handles, f.reason, f.now = handles, reason, now
	return f.outcome
}

func (f *fakeEvictor) Stats() tools.EvictStats { return f.stats }

func evictCtx(f *fakeEvictor) context.Context { return tools.WithContextEvictor(waitCtx(), f) }

func TestContextItems_ListsTheRunsResultsWithStats(t *testing.T) {
	f := &fakeEvictor{
		items: []tools.ContextItem{
			{Handle: "r00000001", Tool: "Read", Input: `{"path":"a.txt"}`, Chars: 900, Images: 2, CallsAgo: 3},
			{Handle: "r00000002", Tool: "Grep", Chars: 40, CallsAgo: 1, Pending: true},
		},
		stats: tools.EvictStats{EvictedResults: 2, EvictedChars: 70, PendingResults: 1, EvictableChars: 940},
	}
	out, res := callContext(t, &Context{}, evictCtx(f), `{"op":"context_items"}`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	if f.limit != 20 {
		t.Errorf("limit = %d, want the default 20", f.limit)
	}
	want := []any{
		map[string]any{"handle": "r00000001", "tool": "Read", "input": `{"path":"a.txt"}`, "chars": 900.0, "images": 2.0, "calls_ago": 3.0},
		map[string]any{"handle": "r00000002", "tool": "Grep", "chars": 40.0, "calls_ago": 1.0, "pending": true},
	}
	if !reflect.DeepEqual(out["items"], want) {
		t.Errorf("items = %v, want %v", out["items"], want)
	}
	if want := map[string]any{"evicted_results": 2.0, "evicted_chars": 70.0, "pending_results": 1.0, "evictable_chars": 940.0}; !reflect.DeepEqual(out["stats"], want) {
		t.Errorf("stats = %v, want %v", out["stats"], want)
	}
	if note, _ := out["note"].(string); !strings.Contains(note, "op=evict") {
		t.Errorf("note = %q, want it to say how to evict", note)
	}
}

func TestContextItems_BoundsTheLimit(t *testing.T) {
	for _, limit := range []int{1, 100} {
		f := &fakeEvictor{}
		if _, res := callContext(t, &Context{}, evictCtx(f), fmt.Sprintf(`{"op":"context_items","limit":%d}`, limit)); res.IsError || f.limit != limit {
			t.Errorf("limit %d: asked the loop for %d, result %s", limit, f.limit, res.Text)
		}
	}
	for _, limit := range []int{-1, 0, 101} {
		f := &fakeEvictor{}
		_, res := callContext(t, &Context{}, evictCtx(f), fmt.Sprintf(`{"op":"context_items","limit":%d}`, limit))
		if !res.IsError || !strings.Contains(res.Text, "limit must be 1 to 100") || f.calls != 0 {
			t.Errorf("limit %d: %s (loop asked %d times), want a refusal", limit, res.Text, f.calls)
		}
	}
}

func TestContextItems_EmptyContextAnswersAnEmptyList(t *testing.T) {
	_, res := callContext(t, &Context{}, evictCtx(&fakeEvictor{}), `{"op":"context_items"}`)
	if !strings.Contains(res.Text, `"items":[]`) || !strings.Contains(res.Text, "no tool results") {
		t.Errorf("answer = %s, want an empty array and a note that says so", res.Text)
	}
}

func TestContextEvict_PassesTheRequestAndReportsTheOutcome(t *testing.T) {
	f := &fakeEvictor{outcome: tools.EvictOutcome{Accepted: []string{"r00000001"}, Applied: "deferred", AlreadyEvicted: []string{"r00000002"}, Unknown: []string{"r00000009"}, Chars: 900}}
	out, res := callContext(t, &Context{}, evictCtx(f), `{"op":"evict","handles":["r00000001","r00000002","r00000009"],"reason":"read it"}`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	if !reflect.DeepEqual(f.handles, []string{"r00000001", "r00000002", "r00000009"}) || f.reason != "read it" || f.now {
		t.Errorf("the loop was asked for %v %q now=%v", f.handles, f.reason, f.now)
	}
	note, _ := out["note"].(string)
	delete(out, "note")
	if want := map[string]any{"accepted": []any{"r00000001"}, "applied": "deferred", "already_evicted": []any{"r00000002"}, "unknown": []any{"r00000009"}, "chars": 900.0}; !reflect.DeepEqual(out, want) {
		t.Errorf("outcome = %v, want %v", out, want)
	}
	if !strings.Contains(note, "spares the prompt cache") || !strings.Contains(note, "stays in the run's record") {
		t.Errorf("deferred note = %q", note)
	}

	f.outcome.Applied = "next_call"
	out, _ = callContext(t, &Context{}, evictCtx(f), `{"op":"evict","handles":["r00000001"],"when":"now"}`)
	if note, _ := out["note"].(string); !f.now || !strings.Contains(note, "before your next model call") {
		t.Errorf("when=now: now=%v note=%q", f.now, note)
	}
}

func TestContextEvict_NothingAcceptedSaysSo(t *testing.T) {
	f := &fakeEvictor{outcome: tools.EvictOutcome{Unknown: []string{"r00000009"}}}
	_, res := callContext(t, &Context{}, evictCtx(f), `{"op":"evict","handles":["r00000009"]}`)
	if !strings.Contains(res.Text, `"accepted":[]`) || !strings.Contains(res.Text, "Nothing to evict") {
		t.Errorf("answer = %s", res.Text)
	}
}

func TestContextEvict_SaysWhatWasTooSmallAndWhatIsFreed(t *testing.T) {
	const small = "2 not evicted (too_small): the result is no longer than the stub"
	for _, tc := range []struct {
		name     string
		outcome  tools.EvictOutcome
		contains []string
		absent   string
	}{
		{"beside an accepted one", tools.EvictOutcome{Accepted: []string{"r00000001"}, Applied: "next_call", TooSmall: []string{"r00000002", "r00000003"}, Chars: 840},
			[]string{"Accepted 1, freeing 840 characters net of the stubs", small, `"too_small":["r00000002","r00000003"]`}, "Nothing"},
		{"alone", tools.EvictOutcome{TooSmall: []string{"r00000002", "r00000003"}},
			[]string{"Nothing was evicted.", small}, "already evicted or names no tool result"},
		{"none", tools.EvictOutcome{Accepted: []string{"r00000001"}, Applied: "next_call", Chars: 840},
			[]string{"Accepted 1"}, "too_small"},
	} {
		_, res := callContext(t, &Context{}, evictCtx(&fakeEvictor{outcome: tc.outcome}), `{"op":"evict","handles":["r00000001"]}`)
		for _, want := range tc.contains {
			if !strings.Contains(res.Text, want) {
				t.Errorf("%s: answer lacks %q: %s", tc.name, want, res.Text)
			}
		}
		if strings.Contains(res.Text, tc.absent) {
			t.Errorf("%s: answer holds %q: %s", tc.name, tc.absent, res.Text)
		}
	}
}

func TestContextEvict_RefusesBadInput(t *testing.T) {
	many := `["` + strings.Repeat(`r","`, 50) + `r"]` // 51
	for name, tc := range map[string]struct{ in, want string }{
		"no handles":    {`{"op":"evict"}`, "handles"},
		"empty handles": {`{"op":"evict","handles":[]}`, "handles"},
		"51 handles":    {`{"op":"evict","handles":` + many + `}`, "more than 50"},
		"blank handle":  {`{"op":"evict","handles":["r00000001",""]}`, "empty string"},
		"when later":    {`{"op":"evict","handles":["r00000001"],"when":"later"}`, "when"},
	} {
		f := &fakeEvictor{}
		_, res := callContext(t, &Context{}, evictCtx(f), tc.in)
		if !res.IsError || res.Error == nil || res.Error.Category != tools.CategoryValidation || !strings.Contains(res.Text, tc.want) || f.calls != 0 {
			t.Errorf("%s: %+v (loop asked %d times), want a validation refusal naming %q", name, res, f.calls, tc.want)
		}
	}
}

// The loop redacts the reason and then caps it. A cut here could split a
// secret, and neither redactor would recognise what is left.
func TestContextEvict_PassesALongReasonWhole(t *testing.T) {
	f := &fakeEvictor{}
	reason := strings.Repeat("é", 250)
	callContext(t, &Context{}, evictCtx(f), `{"op":"evict","handles":["r1a2b3c4d"],"reason":"`+reason+`"}`)
	if f.reason != reason {
		t.Errorf("reason reached the loop with %d bytes, want all %d", len(f.reason), len(reason))
	}
}

func TestContextEviction_RefusedWithoutAnEvictorOrARun(t *testing.T) {
	f := &fakeEvictor{}
	for _, in := range []string{`{"op":"context_items"}`, `{"op":"evict","handles":["r00000001"]}`} {
		if _, res := callContext(t, &Context{}, waitCtx(), in); !res.IsError || !strings.Contains(res.Text, "no context.evict block") {
			t.Errorf("%s with no evictor = %s, want the missing-grant refusal", in, res.Text)
		}
		offRun := tools.WithContextEvictor(context.Background(), f)
		if _, res := callContext(t, &Context{}, offRun, in); !res.IsError || !strings.Contains(res.Text, "only inside an agent run") {
			t.Errorf("%s outside a run = %s, want it refused as wait is", in, res.Text)
		}
	}
	if f.calls != 0 {
		t.Errorf("the loop was asked %d times by refused calls", f.calls)
	}
}

func TestContextSelf_ReportsEvictionGrantAndStats(t *testing.T) {
	f := &fakeEvictor{stats: tools.EvictStats{EvictedResults: 1, EvictedChars: 500, EvictableChars: 20}}
	// The empty block: held, with nothing chosen.
	ctx := tools.UpdateRunPolicy(evictCtx(f), func(rp *tools.RunPolicy) {
		rp.Context = &config.Context{Evict: &config.ContextEvict{}}
	})
	out, _ := callContext(t, &Context{}, ctx, `{"op":"self"}`)
	if cp, _ := out["context_policy"].(map[string]any); !reflect.DeepEqual(cp["evict"], map[string]any{}) {
		t.Errorf("context_policy = %v, want an empty evict block", out["context_policy"])
	}
	if want := map[string]any{"evicted_results": 1.0, "evicted_chars": 500.0, "pending_results": 0.0, "evictable_chars": 20.0}; !reflect.DeepEqual(out["eviction"], want) {
		t.Errorf("eviction = %v, want %v", out["eviction"], want)
	}

	now := config.ContextEvictApplyNow
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Context = &config.Context{Evict: &config.ContextEvict{Apply: &now}}
	})
	out, _ = callContext(t, &Context{}, ctx, `{"op":"self"}`)
	if cp, _ := out["context_policy"].(map[string]any); !reflect.DeepEqual(cp["evict"], map[string]any{"apply": "now"}) {
		t.Errorf("context_policy = %v, want evict.apply now", out["context_policy"])
	}

	out, _ = callContext(t, &Context{}, waitCtx(), `{"op":"self"}`)
	if _, has := out["eviction"]; has {
		t.Error("self reports eviction on a run that cannot evict")
	}
}

func TestContextCapabilities_ReportsEviction(t *testing.T) {
	if !available(t, capabilitiesOut(t, &Context{}, waitCtx()), "context_evict") {
		t.Error("capabilities does not report context_evict")
	}
}

// The schema's bounds are what the ops enforce, and every value they accept
// is one the schema offers.
func TestContextEviction_SchemaMatchesTheOps(t *testing.T) {
	var schema struct {
		Properties map[string]struct {
			Enum     []string `json:"enum"`
			MaxItems int      `json:"maxItems"`
			Maximum  int      `json:"maximum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(contextInputSchema), &schema); err != nil {
		t.Fatal(err)
	}
	p := schema.Properties
	if p["handles"].MaxItems != contextEvictMaxHandles || p["limit"].Maximum != contextItemsMaxLimit || !reflect.DeepEqual(p["when"].Enum, []string{contextEvictWhenNow}) {
		t.Errorf("schema bounds: handles %+v, limit %+v, when %+v", p["handles"], p["limit"], p["when"])
	}
	for _, op := range []string{"context_items", "evict"} {
		if !strings.Contains(contextDescription, op) {
			t.Errorf("the description does not list %s", op)
		}
	}
}

// Every agent holds Context, so a byte added to its definition is sent on
// every model call of every agent, and costs each cached prompt one miss. An
// agent that may not evict must be shown the definition from before the
// eviction ops existed. The lengths and hashes are that definition's; change
// them only with a change meant for every agent.
func TestContextTool_DefinitionWithoutTheEvictGrantIsUnchanged(t *testing.T) {
	tool := &Context{}
	for name, cx := range map[string]*config.Context{"no context block": nil, "a block without evict": {}} {
		shown := ContextToolForRun([]tools.Tool{&Read{}, tool}, cx)[1]
		for part, tc := range map[string]struct {
			got  string
			size int
			sum  string
		}{
			"description": {shown.Description(), 2128, "2480ee27397a7dc103d6b5e270021eb0410c784c6ece720f2079d92160b4a66e"},
			"schema":      {string(shown.InputSchema()), 3159, "cddd9e6fe32d39e870e5401c66a7f2b4f4f2b4d4e04c9062a0b2e2a87afb5146"},
		} {
			if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(tc.got))); len(tc.got) != tc.size || sum != tc.sum {
				t.Errorf("%s: the %s is %d bytes (%s), want %d (%s)", name, part, len(tc.got), sum, tc.size, tc.sum)
			}
		}
		if _, ok := shown.(tools.HelpIndex); !ok {
			t.Errorf("%s: the tool shown no longer serves help, so no tool gets a help pointer", name)
		}
	}
}

func TestContextToolForRun_GrantShowsTheEvictOpsAndKeepsTheCallersList(t *testing.T) {
	tool := &Context{}
	in := []tools.Tool{tool}
	if got := ContextToolForRun(in, &config.Context{Evict: &config.ContextEvict{}})[0]; got != tools.Tool(tool) {
		t.Errorf("a granted run is shown %T", got)
	}
	ContextToolForRun(in, nil)
	if in[0] != tools.Tool(tool) {
		t.Error("the caller's list, which the dispatcher is built from, was changed")
	}
}

// op=doc, op=tools and op=guide answer about the tool the model holds.
func TestContextDoc_DescribesEvictionOnlyToARunWithTheGrant(t *testing.T) {
	c := &Context{}
	c.Tools = []tools.Tool{c}
	for _, granted := range []bool{false, true} {
		cx := &config.Context{}
		if granted {
			cx.Evict = &config.ContextEvict{}
		}
		ctx := tools.UpdateRunPolicy(waitCtx(), func(p *tools.RunPolicy) { p.Tools, p.Context = []string{"Context"}, cx })
		for _, call := range []string{`{"op":"doc","name":"Context"}`, `{"op":"tools"}`, `{"op":"guide"}`} {
			out, res := callContext(t, c, ctx, call)
			if res.IsError {
				t.Fatal(res.Text)
			}
			if got := strings.Contains(res.Text, "context_items"); got != granted {
				t.Errorf("granted=%v: %s mentions the eviction ops = %v: %v", granted, call, got, out)
			}
		}
	}
}
