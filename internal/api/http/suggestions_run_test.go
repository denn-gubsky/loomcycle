package http

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IS: the suggested next message, as the server carries it.

func suggestionsTestBool(b bool) *bool { return &b }

// suggestionProvider answers a turn "ok" and a suggestion request "Run the
// tests now", counting the suggestion calls.
type suggestionProvider struct {
	mu          sync.Mutex
	suggestions int
	last        *providers.Request
}

func (p *suggestionProvider) ID() string                                   { return "suggestion-stub" }
func (p *suggestionProvider) Probe(context.Context) error                  { return nil }
func (p *suggestionProvider) ListModels(context.Context) ([]string, error) { return nil, nil }
func (p *suggestionProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}

func (p *suggestionProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	text := "ok"
	p.mu.Lock()
	if providers.CallPurpose(ctx) == "suggest" {
		p.suggestions++
		text = "Run the tests now"
	} else {
		r := req
		p.last = &r
	}
	p.mu.Unlock()
	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Type: providers.EventText, Text: text}
	ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
	close(ch)
	return ch, nil
}

func (p *suggestionProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.suggestions
}

func suggestionsServer(t *testing.T) (*httptest.Server, *suggestionProvider, *storesqlite.Store) {
	t.Helper()
	srv, prov, st := newSuggestionsServer(t)
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)
	return ts, prov, st
}

// newSuggestionsServer is the fixture's Server, for a test that drives it over
// another transport (gRPC) as well.
func newSuggestionsServer(t *testing.T) (*Server, *suggestionProvider, *storesqlite.Store) {
	t.Helper()
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"suggesting": {Model: "stub-model", SystemPrompt: "hi", UnboundedIterations: true,
				Suggestions: &config.Suggestions{Enabled: suggestionsTestBool(true), MaxWords: 8}},
			// Has the block, switched off: a run may turn it on.
			"offbydefault": {Model: "stub-model", SystemPrompt: "hi",
				Suggestions: &config.Suggestions{Enabled: suggestionsTestBool(false)}},
			// Has no block: a run may not turn it on.
			"plain": {Model: "stub-model", SystemPrompt: "hi"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	cfg.Env.AuthToken = ""
	cfg.Env.SuggestionTimeoutMS = 5000
	prov := &suggestionProvider{}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "suggestions.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(4, 4, 100*time.Millisecond), st)
	srv.SetSteerRegistry(steer.NewRegistry(0))
	return srv, prov, st
}

const suggestionsSegs = `"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]`

// Q2: a run may turn suggestions on only for an agent that has the block,
// and may always turn them off; a bad max_words is refused at intake.
func TestHandleRuns_SuggestionsOnOnlyForAnAgentWithTheBlock(t *testing.T) {
	ts, _, _ := suggestionsServer(t)
	for _, tc := range []struct {
		name, body string
		want       int
		says       string
	}{
		{"on for an agent without the block", `{"agent":"plain","suggestions":{"enabled":true},` + suggestionsSegs + `}`, 400, "suggestions"},
		{"on for an agent whose block is off", `{"agent":"offbydefault","suggestions":{"enabled":true},` + suggestionsSegs + `}`, 200, ""},
		{"off for an agent without the block", `{"agent":"plain","suggestions":{"enabled":false},` + suggestionsSegs + `}`, 200, ""},
		{"max_words out of range", `{"agent":"suggesting","suggestions":{"max_words":1},` + suggestionsSegs + `}`, 400, "suggestions.max_words"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.want || !strings.Contains(string(body), tc.says) {
				t.Errorf("status = %d %s, want %d naming %q", resp.StatusCode, body, tc.want, tc.says)
			}
		})
	}
}

// The run's choice is merged per field over the agent's block and kept on
// the run's record, so a resume runs on what the run started with.
func TestHandleRuns_PerRunSuggestionsAreMergedAndRecorded(t *testing.T) {
	ts, _, st := suggestionsServer(t)
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"suggesting","suggestions":{"enabled":false},`+suggestionsSegs+`}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	rec, ok := decodeRunConfig(onlyRun(t, st, extractSessionID(string(body))).RunConfig)
	if !ok || rec.Suggestions == nil || rec.Suggestions.On() || rec.Suggestions.MaxWords != 8 {
		t.Errorf("recorded suggestions = %+v, want the run's enabled:false over the agent's max_words 8", rec.Suggestions)
	}
}

type sugFrame struct{ typ, data string }

func readSugSSE(t *testing.T, body io.Reader) <-chan sugFrame {
	t.Helper()
	frames := make(chan sugFrame, 128)
	go func() {
		defer close(frames)
		sc := bufio.NewScanner(body)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		var typ, data string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if typ != "" {
					frames <- sugFrame{typ, data}
				}
				typ, data = "", ""
			case strings.HasPrefix(line, "event:"):
				typ = strings.TrimSpace(line[len("event:"):])
			case strings.HasPrefix(line, "data:"):
				data = strings.TrimSpace(line[len("data:"):])
			}
		}
	}()
	return frames
}

// waitFrame reads frames until one of type typ, returning it and the types
// seen before it.
func waitSugFrame(t *testing.T, frames <-chan sugFrame, typ string) (sugFrame, []string) {
	t.Helper()
	var seen []string
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatalf("stream closed before %s (saw %v)", typ, seen)
			}
			if f.typ == typ {
				return f, seen
			}
			if f.typ == "done" || f.typ == "error" {
				t.Fatalf("run ended (%s: %s) before %s", f.typ, f.data, typ)
			}
			seen = append(seen, f.typ)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s (saw %v)", typ, seen)
		}
	}
}

// The whole server path: the suggestion reaches the live stream right after
// awaiting_input, is never stored, reaches a stream that re-attaches while
// the run waits, and an operator turn that says skip_suggestion makes the
// next park make no call.
func TestInteractiveRun_SuggestionIsLiveOnlyAndReachesAReattach(t *testing.T) {
	ts, prov, st := suggestionsServer(t)
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"suggesting","interactive":true,`+suggestionsSegs+`}`))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	frames := readSugSSE(t, resp.Body)

	agent, _ := waitSugFrame(t, frames, "agent")
	var a struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal([]byte(agent.data), &a)
	waitSugFrame(t, frames, "awaiting_input")
	sg, between := waitSugFrame(t, frames, "prompt_suggestion")
	if len(between) != 0 {
		t.Errorf("frames between awaiting_input and prompt_suggestion: %v", between)
	}
	var ev providers.Event
	if err := json.Unmarshal([]byte(sg.data), &ev); err != nil || ev.PromptSuggestion == nil || ev.PromptSuggestion.Text != "Run the tests now" {
		t.Fatalf("prompt_suggestion frame = %s (%v)", sg.data, err)
	}

	// D6: not in the run's stored events.
	evs, err := st.GetRunEventsSince(context.Background(), a.RunID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Type == string(providers.EventPromptSuggestion) || strings.Contains(string(e.Payload), "Run the tests now") {
			t.Errorf("the suggestion is in the stored events: %s %s", e.Type, e.Payload)
		}
	}

	// A stream that re-attaches while the run waits gets it from the live
	// state, after the stored awaiting_input.
	re, err := http.Get(ts.URL + "/v1/runs/" + a.RunID + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	// Closed on every exit: an open tail of a parked run would hold the
	// test server's Close forever.
	t.Cleanup(func() { _ = re.Body.Close() })
	reFrames := readSugSSE(t, re.Body)
	_, before := waitSugFrame(t, reFrames, "prompt_suggestion")
	if len(before) == 0 || before[len(before)-1] != "awaiting_input" {
		t.Errorf("re-attach frames before the suggestion = %v, want awaiting_input last", before)
	}
	re.Body.Close()

	// The operator takes the suggestion and asks for none at the next park.
	postInput := func(body string) {
		t.Helper()
		in, err := http.Post(ts.URL+"/v1/runs/"+a.RunID+"/input", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(in.Body)
		in.Body.Close()
		if in.StatusCode != 200 {
			t.Fatalf("input = %d: %s", in.StatusCode, b)
		}
	}
	postInput(`{"text":"Run the tests now","suggestion_used":true,"skip_suggestion":true}`)
	waitSugFrame(t, frames, "awaiting_input")
	postInput(`{"text":"and again"}`)
	waitSugFrame(t, frames, "awaiting_input")
	waitSugFrame(t, frames, "prompt_suggestion")
	if n := prov.calls(); n != 2 {
		t.Errorf("suggestion calls = %d, want 2: none at the park after skip_suggestion", n)
	}
}
