package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

func TestFrameError_ReadsEveryShape(t *testing.T) {
	for _, c := range []struct {
		raw    string
		status int
		msg    string
		ok     bool
	}{
		{``, 0, "", false},
		{`null`, 0, "", false},
		{`""`, 0, "", false},
		{`{}`, 0, "", false},
		{`{"code":500}`, 500, "the server reported an error in the stream", true},
		{`"out of memory"`, 0, "out of memory", true},
		{`{"message":"slow down","type":"rate_limit_error","code":null}`, 429, "rate_limit_error: slow down", true},
		{`{"message":"m","type":"server_error","code":503}`, 503, "server_error: m", true},
		{`{"message":"m","type":"server_error","code":"502"}`, 502, "server_error: m", true},
		{`{"message":"m","type":"invalid_request_error","code":"insufficient_quota"}`, 429, "invalid_request_error: m", true},
		{`{"message":"m","code":"model_not_found"}`, 404, "model_not_found: m", true},
		{`{"message":"m","type":"InternalServerError","code":1}`, 500, "InternalServerError: m", true},
		{`{"message":"m"}`, 0, "m", true},
		{`{"message":"m","type":"brand_new"}`, 0, "brand_new: m", true},
		{`["odd"]`, 0, "the server reported an error in the stream", true},
	} {
		status, msg, ok := frameError(json.RawMessage(c.raw))
		if status != c.status || msg != c.msg || ok != c.ok {
			t.Errorf("frameError(%s) = %d, %q, %v; want %d, %q, %v", c.raw, status, msg, ok, c.status, c.msg, c.ok)
		}
	}
}

func eventsOf(t *testing.T, body string) []providers.Event {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	ch, err := New("k", srv.URL, streamhttp.Options{}, nil).Call(context.Background(), providers.Request{
		Model:    "gpt-4o-mini",
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var evs []providers.Event
	for ev := range ch {
		evs = append(evs, ev)
	}
	return evs
}

// Either finish marker alone ends an answer: compatible servers leave one out.
// The recorded cases, which carry both, are in the conformance package.
func TestStream_EitherFinishMarkerEndsTheAnswer(t *testing.T) {
	const (
		text   = `data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n"
		tool   = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"Read","arguments":"{}"}}]}}]}` + "\n\n"
		reason = `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n"
		done   = "data: [DONE]\n\n"
	)
	for _, c := range []struct{ name, body, want string }{
		{"finish_reason only", text + reason, "end_turn"},
		{"[DONE] only", text + done, "end_turn"},
		{"[DONE] only, after a tool call", tool + done, "tool_use"},
	} {
		t.Run(c.name, func(t *testing.T) {
			evs := eventsOf(t, c.body)
			last := evs[len(evs)-1]
			if last.Type != providers.EventDone || last.StopReason != c.want {
				t.Errorf("ended with %s %q %q, want done %q", last.Type, last.StopReason, last.Error, c.want)
			}
		})
	}
}

// vLLM closes a failed stream with [DONE], as it does a finished one.
func TestStream_DoneAfterAnErrorFrameDoesNotFinishIt(t *testing.T) {
	evs := eventsOf(t, `data: {"choices":[{"delta":{"content":"par"}}]}`+"\n\n"+
		`data: {"error":"engine died"}`+"\n\n"+"data: [DONE]\n\n")
	var se *providers.StreamError
	if len(evs) != 2 || evs[0].Text != "par" || !errors.As(evs[1].Err, &se) || se.Kind != providers.StreamProviderError || se.Msg != "engine died" {
		t.Errorf("events = %+v, want the text, then the error", evs)
	}
}

// A frame that is not JSON is skipped; the answer around it is kept.
func TestStream_UndecodableFrameIsSkipped(t *testing.T) {
	evs := eventsOf(t, `data: {"choices":[{"delta":{"content":"a"}}]}`+"\n\ndata: {oops\n\n"+
		`data: {"choices":[{"delta":{"content":"b"},"finish_reason":"stop"}]}`+"\n\n")
	if len(evs) != 2 || evs[0].Text != "ab" || evs[1].Type != providers.EventDone {
		t.Errorf("events = %+v, want the text and done", evs)
	}
}
