package http

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// cachedPromptScript is the DeepSeek P0 call (RFC IL §8): a 19793-token
// prompt of which 18432 came from cache. The driver reports the buckets
// disjoint, so InputTokens is the uncached 1361.
func cachedPromptScript() *scriptedProvider {
	return &scriptedProvider{
		scripts: [][]providers.Event{{
			{Type: providers.EventText, Text: "ok"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{
				InputTokens: 1361, CacheReadTokens: 18432, OutputTokens: 7,
			}},
		}},
	}
}

func postCompat(t *testing.T, stream bool) string {
	t.Helper()
	srv, _ := makeServer(t, cachedPromptScript(), makeBaseConfig())
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	body := `{"model":"scripted-model","messages":[{"role":"user","content":"hi"}],"loomcycle_provider":"scripted"`
	if stream {
		body += `,"stream":true`
	}
	body += `}`
	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	return string(raw)
}

type compatUsageProbe struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func checkCompatUsage(t *testing.T, u compatUsageProbe) {
	t.Helper()
	if u.PromptTokens != 19793 || u.CompletionTokens != 7 || u.TotalTokens != 19800 {
		t.Errorf("usage prompt/completion/total = %d/%d/%d; want 19793/7/19800 (prompt_tokens is the whole prompt)",
			u.PromptTokens, u.CompletionTokens, u.TotalTokens)
	}
	if u.PromptTokensDetails == nil || u.PromptTokensDetails.CachedTokens != 18432 {
		t.Errorf("prompt_tokens_details = %+v; want cached_tokens 18432", u.PromptTokensDetails)
	}
}

func TestOpenAICompat_NonStreamPromptTokensIncludeCachedTokens(t *testing.T) {
	var out struct {
		Usage compatUsageProbe `json:"usage"`
	}
	if err := json.Unmarshal([]byte(postCompat(t, false)), &out); err != nil {
		t.Fatal(err)
	}
	checkCompatUsage(t, out.Usage)
}

func TestOpenAICompat_StreamPromptTokensIncludeCachedTokens(t *testing.T) {
	var found bool
	for _, line := range strings.Split(postCompat(t, true), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var frame struct {
			Usage *compatUsageProbe `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &frame); err != nil {
			t.Fatalf("frame %q: %v", data, err)
		}
		if frame.Usage != nil {
			found = true
			checkCompatUsage(t, *frame.Usage)
		}
	}
	if !found {
		t.Fatal("no chunk carried usage")
	}
}
