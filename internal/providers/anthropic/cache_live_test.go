package anthropic

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// TestPromptCacheLive_ConversationReadGrowsEachTurn is RFC IL P2's opt-in
// live check: with the conversation breakpoint, each call reads the previous
// call's whole prompt back from cache, so cache_read grows turn by turn. It
// spends a few cents on the real API and is skipped unless
// LOOMCYCLE_LIVE_ANTHROPIC=1 and ANTHROPIC_API_KEY are set
// (LOOMCYCLE_LIVE_ANTHROPIC_MODEL picks the model; default claude-sonnet-5-5).
func TestPromptCacheLive_ConversationReadGrowsEachTurn(t *testing.T) {
	if os.Getenv("LOOMCYCLE_LIVE_ANTHROPIC") != "1" {
		t.Skip("set LOOMCYCLE_LIVE_ANTHROPIC=1 (and ANTHROPIC_API_KEY) to run the live prompt-cache check")
	}
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("ANTHROPIC_API_KEY is not set")
	}
	model := os.Getenv("LOOMCYCLE_LIVE_ANTHROPIC_MODEL")
	if model == "" {
		model = "claude-sonnet-5-5"
	}
	d := New(key, "", streamhttp.Options{}, nil)

	// A system prompt well above every model's minimum cacheable size, tagged
	// with the time so the run starts cold.
	system := fmt.Sprintf("Run %d. You edit documents; answer each request with one word.\n", time.Now().UnixNano()) +
		strings.Repeat("House style: short sentences, plain words, no jargon, active voice. ", 300)
	var msgs []providers.Message
	var reads []int
	for turn := 1; turn <= 3; turn++ {
		msgs = append(msgs, providers.Message{Role: "user", Content: []providers.ContentBlock{{
			Type: "text",
			Text: fmt.Sprintf("Section %d: ", turn) + strings.Repeat("The quarterly report covers revenue, costs and hiring. ", 150),
		}}})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		ch, err := d.Call(ctx, providers.Request{
			Model:       model,
			MaxTokens:   16,
			System:      []providers.ContentBlock{{Type: "text", Text: system, Cacheable: true}},
			Messages:    msgs,
			PromptCache: providers.PromptCacheOptions{Conversation: true},
		})
		if err != nil {
			cancel()
			t.Fatalf("turn %d: %v", turn, err)
		}
		var usage *providers.Usage
		var answer strings.Builder
		for ev := range ch {
			switch ev.Type {
			case providers.EventText:
				answer.WriteString(ev.Text)
			case providers.EventDone:
				usage = ev.Usage
			case providers.EventError:
				cancel()
				t.Fatalf("turn %d: %s", turn, ev.Error)
			}
		}
		cancel()
		if usage == nil {
			t.Fatalf("turn %d: no usage", turn)
		}
		t.Logf("turn %d: input=%d cache_write=%d cache_read=%d", turn, usage.InputTokens, usage.CacheCreationTokens, usage.CacheReadTokens)
		reads = append(reads, usage.CacheReadTokens)
		msgs = append(msgs, providers.Message{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: strings.TrimSpace(answer.String()) + "."}}})
	}
	if reads[1] <= reads[0] || reads[2] <= reads[1] {
		t.Fatalf("cache_read did not grow turn by turn: %v", reads)
	}
}
