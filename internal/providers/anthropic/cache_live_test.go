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

// The opt-in live checks of RFC IL P2. They spend a few cents on the real API
// and are skipped unless LOOMCYCLE_LIVE_ANTHROPIC=1 and ANTHROPIC_API_KEY are
// set (LOOMCYCLE_LIVE_ANTHROPIC_MODEL picks the model; default
// claude-sonnet-5-5).

// TestPromptCacheLive_ConversationReadGrowsEachTurn: with the conversation
// breakpoint, each call reads the previous call's whole prompt back from
// cache, so cache_read grows turn by turn.
func TestPromptCacheLive_ConversationReadGrowsEachTurn(t *testing.T) {
	usages := livePromptCacheTurns(t, 3, "")
	for i := 1; i < len(usages); i++ {
		if usages[i].CacheReadTokens <= usages[i-1].CacheReadTokens {
			t.Fatalf("cache_read did not grow turn by turn: turn %d read %d, turn %d read %d",
				i, usages[i-1].CacheReadTokens, i+1, usages[i].CacheReadTokens)
		}
	}
}

// TestPromptCacheLive_OneHourTTLWritesLong: with ttl 1h, the first call's
// write is reported in the long-TTL bucket, and the next call reads it. No
// beta header: the API takes `"ttl": "1h"` on cache_control as it is.
func TestPromptCacheLive_OneHourTTLWritesLong(t *testing.T) {
	usages := livePromptCacheTurns(t, 2, "1h")
	if usages[0].CacheCreationLong <= 0 {
		t.Errorf("turn 1 wrote %d long-TTL tokens (5m bucket %d), want > 0",
			usages[0].CacheCreationLong, usages[0].CacheCreation5m)
	}
	if usages[1].CacheReadTokens <= 0 {
		t.Errorf("turn 2 read %d tokens from cache, want > 0", usages[1].CacheReadTokens)
	}
}

// livePromptCacheTurns runs a conversation of the given number of turns with
// the conversation breakpoints on and returns each call's usage.
func livePromptCacheTurns(t *testing.T, turns int, ttl string) []providers.Usage {
	t.Helper()
	if os.Getenv("LOOMCYCLE_LIVE_ANTHROPIC") != "1" {
		t.Skip("set LOOMCYCLE_LIVE_ANTHROPIC=1 (and ANTHROPIC_API_KEY) to run the live prompt-cache checks")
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
	// with the test and the time so each run starts cold.
	system := fmt.Sprintf("%s run %d. You edit documents; answer each request with one word.\n", t.Name(), time.Now().UnixNano()) +
		strings.Repeat("House style: short sentences, plain words, no jargon, active voice. ", 300)
	var msgs []providers.Message
	var out []providers.Usage
	for turn := 1; turn <= turns; turn++ {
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
			PromptCache: providers.PromptCacheOptions{Conversation: true, TTL: ttl},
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
		t.Logf("turn %d: input=%d cache_write=%d (5m %d, long %d) cache_read=%d", turn, usage.InputTokens,
			usage.CacheCreationTokens, usage.CacheCreation5m, usage.CacheCreationLong, usage.CacheReadTokens)
		out = append(out, *usage)
		msgs = append(msgs, providers.Message{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: strings.TrimSpace(answer.String()) + "."}}})
	}
	return out
}
