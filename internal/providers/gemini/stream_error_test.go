package gemini

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

func TestFrameError_ReadsEveryShape(t *testing.T) {
	const unnamed = "the server reported an error in the stream"
	for _, c := range []struct {
		raw    string
		status int
		msg    string
		ok     bool
	}{
		{``, 0, "", false},
		{`null`, 0, "", false},
		{`{}`, 0, "", false},
		{`""`, 0, "", false},
		{`"proxy gone"`, 0, "proxy gone", true},
		{`{"code":503,"message":"overloaded","status":"UNAVAILABLE"}`, 503, "UNAVAILABLE: overloaded", true},
		{`{"message":"quota","status":"RESOURCE_EXHAUSTED"}`, 429, "RESOURCE_EXHAUSTED: quota", true},
		{`{"code":14,"message":"m","status":"UNAVAILABLE"}`, 503, "UNAVAILABLE: m", true},
		{`{"code":500,"message":"m"}`, 500, "m", true},
		{`{"code":500}`, 500, unnamed, true},
		{`{"code":14}`, 0, unnamed, true},
		{`["odd"]`, 0, unnamed, true},
	} {
		status, msg, ok := frameError(json.RawMessage(c.raw))
		if status != c.status || msg != c.msg || ok != c.ok {
			t.Errorf("frameError(%s) = %d, %q, %v; want %d, %q, %v", c.raw, status, msg, ok, c.status, c.msg, c.ok)
		}
	}
}

// A blocked prompt has no candidates, so no finishReason either. It is an
// answer, not a cut stream: a retry would be blocked again.
func TestStream_BlockedPromptIsNotTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":9}}`+"\n\n")
	}))
	defer srv.Close()
	ch, err := New("k", srv.URL, streamhttp.Options{}, nil).Call(context.Background(), providers.Request{
		Model:    "gemini-2.5-flash",
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var evs []providers.Event
	for ev := range ch {
		evs = append(evs, ev)
	}
	if len(evs) != 1 || evs[0].Type != providers.EventDone || evs[0].StopReason != "prohibited_content" || evs[0].Usage.InputTokens != 9 {
		t.Errorf("events = %+v, want done with prohibited_content", evs)
	}
}
