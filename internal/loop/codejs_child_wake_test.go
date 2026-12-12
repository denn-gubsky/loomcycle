package loop_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/codejs"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// bgSpawn starts one notify background child per call and keeps the table,
// so the test can end the child when it chooses.
type bgSpawn struct {
	mu sync.Mutex
	bg *tools.Background
}

func (s *bgSpawn) Name() string                 { return "mcp__test__spawn" }
func (s *bgSpawn) Description() string          { return "starts a background child" }
func (s *bgSpawn) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (s *bgSpawn) Execute(ctx context.Context, input json.RawMessage) (tools.Result, error) {
	var in struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return tools.Result{}, err
	}
	bg := tools.BackgroundOf(ctx)
	if bg == nil {
		return tools.Result{Text: "no table", IsError: true}, nil
	}
	if _, err := bg.Start(ctx, tools.ChildSpec{RunID: in.ID, Agent: "worker", Index: -1, Notify: true}); err != nil {
		return tools.Result{}, err
	}
	bg.SetState(in.ID, tools.ChildRunning)
	s.mu.Lock()
	s.bg = bg
	s.mu.Unlock()
	return tools.Result{Text: `{"started":true}`}, nil
}

func (s *bgSpawn) table() *tools.Background {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bg
}

// RFC IA: a code-js agent gets the wake through the same park. Its program
// sees the children note as its turn's prompt.
func TestInteractivePark_CodeAgentWakesOnChildEnd(t *testing.T) {
	js := `
function run(input) {
  if (input.prompt.indexOf("r_kid") >= 0) {
    return { final_text: "woken by the child" };
  }
  mcp__test__spawn({id: "r_kid"});
  return { final_text: "started the child" };
}`
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "orch"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "orch", "index.js"), []byte(js), 0o644); err != nil {
		t.Fatal(err)
	}
	spawn := &bgSpawn{}
	ts := []tools.Tool{spawn}
	var mu sync.Mutex
	var texts []string
	var asked int
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = loop.Run(ctx, loop.RunOptions{
			Provider:       codejs.New(codejs.Config{CodeRoot: root, RunTimeout: 10 * time.Second}),
			Model:          "code-js",
			AgentName:      "orch",
			Tools:          ts,
			Dispatcher:     tools.NewDispatcher(ts),
			Segments:       []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
			Interactive:    true,
			SteerQueue:     make(chan steer.Message, 4),
			WakeOnChildEnd: true,
			ChildWakeAllowed: func(context.Context, []string) error {
				mu.Lock()
				asked++
				mu.Unlock()
				return nil
			},
			OnEvent: func(ev providers.Event) {
				if ev.Type == providers.EventText {
					mu.Lock()
					texts = append(texts, ev.Text)
					mu.Unlock()
				}
			},
		})
	}()
	seen := func(want string) bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(strings.Join(texts, "\n"), want)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !seen("started the child") || spawn.table() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the program's first turn never ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // let it park
	if seen("woken by the child") {
		t.Fatal("the program took a second turn before its child ended")
	}
	spawn.table().Finish("r_kid", tools.ChildCompleted, tools.ChildResult{Output: "done"})
	for !seen("woken by the child") {
		if time.Now().After(deadline) {
			t.Fatal("the child's end did not wake the parked code agent")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked != 1 {
		t.Errorf("the gate was asked %d times, want 1", asked)
	}
	cancel()
	<-done
}
