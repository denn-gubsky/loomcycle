package conformance

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/anthropic"
	"github.com/denn-gubsky/loomcycle/internal/providers/deepseek"
	"github.com/denn-gubsky/loomcycle/internal/providers/gemini"
	"github.com/denn-gubsky/loomcycle/internal/providers/llamacpp"
	"github.com/denn-gubsky/loomcycle/internal/providers/ollama"
	"github.com/denn-gubsky/loomcycle/internal/providers/openai"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
	"github.com/denn-gubsky/loomcycle/internal/providers/vllm"
)

// panicBody is a response body that panics once its text is read, where a
// fault in a driver's parser would.
type panicBody struct{ io.Reader }

func (b panicBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil {
		panic("broken decoder")
	}
	return n, nil
}

func (panicBody) Close() error { return nil }

type panicTransport struct{ body string }

func (t panicTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, Body: panicBody{strings.NewReader(t.body)}}
	// Ollama's driver also asks which models are loaded, and about one.
	if r.Method != http.MethodPost || strings.HasSuffix(r.URL.Path, "/api/show") {
		resp.StatusCode, resp.Body = http.StatusNotFound, http.NoBody
	}
	return resp, nil
}

// TestDrivers_APanicMidStreamIsAStreamError: a driver reads its stream on a
// goroutine of its own, so a panic there that nothing recovers ends the process.
func TestDrivers_APanicMidStreamIsAStreamError(t *testing.T) {
	const key, base = "test-key", "http://provider.invalid"
	var opts streamhttp.Options
	build := map[string]func(*http.Client) providers.Provider{
		"anthropic": func(c *http.Client) providers.Provider { return anthropic.New(key, base, opts, c) },
		"openai":    func(c *http.Client) providers.Provider { return openai.New(key, base, opts, c) },
		"deepseek":  func(c *http.Client) providers.Provider { return deepseek.New(key, base, opts, c) },
		"vllm":      func(c *http.Client) providers.Provider { return vllm.New(key, base, opts, c) },
		"llamacpp":  func(c *http.Client) providers.Provider { return llamacpp.New(key, base, opts, c) },
		"gemini":    func(c *http.Client) providers.Provider { return gemini.New(key, base, opts, c) },
		"ollama":    func(c *http.Client) providers.Provider { return ollama.New("ollama", key, base, opts, c) },
	}
	for _, e := range Entries() {
		t.Run(e.Driver, func(t *testing.T) {
			newDriver, ok := build[e.Driver]
			if !ok {
				t.Fatal("no constructor listed here for this driver")
			}
			body, err := e.body(EOFAfterText)
			if err != nil {
				t.Fatal(err)
			}
			p := newDriver(&http.Client{Transport: panicTransport{body}})
			ch, err := p.Call(context.Background(), e.Request(Text))
			if err != nil {
				t.Fatalf("Call: %v", err)
			}
			var terminal []providers.Event
			for ev := range ch { // ends only if the channel is closed
				if ev.Type == providers.EventDone || ev.Type == providers.EventError {
					terminal = append(terminal, ev)
				}
			}
			if len(terminal) != 1 {
				t.Fatalf("terminal events = %+v, want one error", terminal)
			}
			var se *providers.StreamError
			if !errors.As(terminal[0].Err, &se) || se.Kind != providers.StreamPanic || se.Provider != e.Driver {
				t.Errorf("terminal event = %+v, want a panic StreamError of %s", terminal[0], e.Driver)
			}
			if strings.Contains(terminal[0].Error, "broken decoder") {
				t.Errorf("the run's error %q repeats the panic's own text", terminal[0].Error)
			}
		})
	}
}
