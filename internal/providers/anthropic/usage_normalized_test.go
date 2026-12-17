package anthropic

import (
	"context"
	"strconv"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

func streamDoneUsage(t *testing.T, frames []string) *providers.Usage {
	t.Helper()
	srv := fakeStream(t, frames)
	defer srv.Close()
	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	ch, err := d.Call(context.Background(), providers.Request{
		Model:    "claude-x",
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	var u *providers.Usage
	for ev := range ch {
		switch ev.Type {
		case providers.EventDone:
			u = ev.Usage
		case providers.EventError:
			t.Fatalf("unexpected error: %s", ev.Error)
		}
	}
	if u == nil {
		t.Fatal("done event carried no usage")
	}
	return u
}

const (
	textFrames = "event: content_block_start\ndata: {\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
		"event: content_block_stop\ndata: {\"index\":0}\n\n"
	stopFrame = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
)

// TestStream_MessageDeltaWithoutCacheFieldsKeepsStartCounts: message_start
// carries the prompt's counts; a message_delta that reports only
// output_tokens (older API versions, some proxies) must not zero the cache
// and input counts message_start gave.
func TestStream_MessageDeltaWithoutCacheFieldsKeepsStartCounts(t *testing.T) {
	u := streamDoneUsage(t, []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-x\",\"usage\":{\"input_tokens\":28,\"cache_creation_input_tokens\":1900,\"cache_read_input_tokens\":15600,\"output_tokens\":1}}}\n\n",
		textFrames,
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":42}}\n\n",
		stopFrame,
	})
	if u.InputTokens != 28 || u.CacheCreationTokens != 1900 || u.CacheReadTokens != 15600 || u.OutputTokens != 42 || u.Model != "claude-x" {
		t.Errorf("usage = %+v, want message_start's input/cache counts with message_delta's output", u)
	}
	if u.CacheCreation5m != 1900 || u.CacheCreationLong != 0 {
		t.Errorf("ttl split = 5m %d / long %d, want the unsplit write in 5m", u.CacheCreation5m, u.CacheCreationLong)
	}
}

// TestStream_MessageDeltaCacheFieldsOverrideStart: a message_delta that does
// carry the cumulative cache counts wins over message_start's.
func TestStream_MessageDeltaCacheFieldsOverrideStart(t *testing.T) {
	u := streamDoneUsage(t, []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-x\",\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":5,\"cache_read_input_tokens\":6,\"output_tokens\":1}}}\n\n",
		textFrames,
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":11,\"cache_creation_input_tokens\":0,\"cache_read_input_tokens\":7,\"output_tokens\":9}}\n\n",
		stopFrame,
	})
	if u.InputTokens != 11 || u.CacheCreationTokens != 0 || u.CacheReadTokens != 7 || u.OutputTokens != 9 {
		t.Errorf("usage = %+v, want message_delta's counts (an explicit 0 included)", u)
	}
}

// TestStream_CacheCreationSplitByTTL: usage.cache_creation splits the write
// into the 5-minute and 1-hour buckets, which are priced differently.
func TestStream_CacheCreationSplitByTTL(t *testing.T) {
	u := streamDoneUsage(t, []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-x\",\"usage\":{\"input_tokens\":3,\"cache_creation_input_tokens\":300,\"cache_read_input_tokens\":0,\"cache_creation\":{\"ephemeral_5m_input_tokens\":100,\"ephemeral_1h_input_tokens\":200},\"output_tokens\":1}}}\n\n",
		textFrames,
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n",
		stopFrame,
	})
	if u.CacheCreationTokens != 300 || u.CacheCreation5m != 100 || u.CacheCreationLong != 200 {
		t.Errorf("usage = %+v, want cache_write 300 split 5m 100 / long 200", u)
	}
}

// TestStream_DeltaCacheTotalWithoutSplitKeepsSplitSummingToTotal: a
// message_delta that changes cache_creation_input_tokens but sends no
// cache_creation split must leave 5m + long == the new total, the long part
// kept as far as the total allows.
func TestStream_DeltaCacheTotalWithoutSplitKeepsSplitSummingToTotal(t *testing.T) {
	start := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-x\",\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":500,\"cache_creation\":{\"ephemeral_5m_input_tokens\":300,\"ephemeral_1h_input_tokens\":200},\"output_tokens\":1}}}\n\n"
	for _, tc := range []struct {
		name           string
		total          int
		want5m, wantLg int
	}{
		{"total shrinks above the long part", 400, 200, 200},
		{"total shrinks below the long part", 150, 0, 150},
		{"total grows", 700, 500, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := streamDoneUsage(t, []string{
				start,
				textFrames,
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5,\"cache_creation_input_tokens\":" + strconv.Itoa(tc.total) + "}}\n\n",
				stopFrame,
			})
			if u.CacheCreationTokens != tc.total || u.CacheCreation5m != tc.want5m || u.CacheCreationLong != tc.wantLg {
				t.Errorf("cache write total/5m/long = %d/%d/%d, want %d/%d/%d",
					u.CacheCreationTokens, u.CacheCreation5m, u.CacheCreationLong, tc.total, tc.want5m, tc.wantLg)
			}
		})
	}
}
