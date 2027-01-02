package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// The driver used to ADVERTISE a context window it never REQUESTED: with no
// operator num_ctx it reported whatever /api/ps said (feeding the UI gauge and
// autocompact_at_pct, which is a percentage of that number) while omitting
// options.num_ctx entirely, so Ollama served its own default and silently
// truncated anything past it. These tests pin the two numbers together.

// chatDone is a minimal one-frame NDJSON reply carrying usage counters, so the
// done frame stamps usage.MaxContextTokens.
const chatDone = `{"model":"m","message":{"role":"assistant","content":"ok"},"done":true,"done_reason":"stop","prompt_eval_count":10,"eval_count":2}` + "\n"

// numCtxServer serves psBody on /api/ps and a canned chat stream elsewhere,
// capturing the chat request body and counting /api/ps hits.
func numCtxServer(psBody string, captured *[]byte, psHits *int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ps" {
			atomic.AddInt32(psHits, 1)
			fmt.Fprint(w, psBody)
			return
		}
		b, _ := io.ReadAll(r.Body)
		*captured = b
		w.Header().Set("Content-Type", "application/x-ndjson")
		fmt.Fprint(w, chatDone)
	}))
}

// callOnce drives one Call to completion and returns the usage from the done
// event (nil if none arrived).
func callOnce(t *testing.T, d *Driver, model string) *providers.Usage {
	t.Helper()
	ch, err := d.Call(context.Background(), providers.Request{
		Model:    model,
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	var u *providers.Usage
	for ev := range ch {
		if ev.Type == providers.EventDone {
			u = ev.Usage
		}
	}
	if u == nil {
		t.Fatal("no usage on the done event")
	}
	return u
}

// wireNumCtx extracts options.num_ctx from a captured chat body. ok=false when
// the field was omitted entirely (the "let Ollama decide" case).
func wireNumCtx(t *testing.T, body []byte) (int, bool) {
	t.Helper()
	var w struct {
		Options *struct {
			NumCtx *int `json:"num_ctx"`
		} `json:"options"`
	}
	if err := json.Unmarshal(body, &w); err != nil {
		t.Fatalf("unmarshal request body: %v\n%s", err, string(body))
	}
	if w.Options == nil || w.Options.NumCtx == nil {
		return 0, false
	}
	return *w.Options.NumCtx, true
}

// The window the driver asks for is the window it reports, which is what the
// terminal's gauge and the compaction ceiling read.
func TestNumCtx_TheWindowSentIsTheWindowReported(t *testing.T) {
	const loaded = `{"models":[{"name":"glm-4.7-flash","context_length":65535}]}`
	const notSent = 0
	for _, tc := range []struct {
		name     string
		pin      int    // the operator's num_ctx; 0 = none
		ps       string // what /api/ps reports
		sent     int
		reported int
		probed   bool
	}{
		{"the loaded window is asked for too", 0, loaded, 65535, 65535, true},
		// A pin is exact, so a probe could only contradict it.
		{"the operator's pin wins, unprobed", 32768, loaded, 32768, 32768, false},
		// Ollama's documented default is reported: a floor, where 0 would
		// read as "no cap". It is not sent: that would force a small load on
		// a model whose Modelfile asks for more, and the next probe would
		// then read the shrunken window back and pin it.
		{"a model that is not loaded", 0, `{"models":[]}`, notSent, defaultNumCtx, true},
		{"another model's window is not ours", 0, `{"models":[{"name":"some-other-model:70b","context_length":131072}]}`, notSent, defaultNumCtx, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			var probes int32
			srv := numCtxServer(tc.ps, &body, &probes)
			defer srv.Close()
			usage := callOnce(t, New("ollama-local", "", srv.URL, streamhttp.Options{}, nil).WithNumCtx(tc.pin), "glm-4.7-flash")

			if sent, _ := wireNumCtx(t, body); sent != tc.sent {
				t.Errorf("sent num_ctx %d, want %d (0 = none); body:\n%s", sent, tc.sent, body)
			}
			if usage.MaxContextTokens != tc.reported {
				t.Errorf("reported window = %d, want %d", usage.MaxContextTokens, tc.reported)
			}
			if probed := atomic.LoadInt32(&probes) > 0; probed != tc.probed {
				t.Errorf("/api/ps probed = %v, want %v", probed, tc.probed)
			}
		})
	}
}

// captureLog redirects the standard logger for the duration of fn and returns
// what was written. The over-window diagnostic is a log line, so this is the
// only way to assert on it.
func captureLog(fn func()) string {
	var buf bytes.Buffer
	origOut, origFlags, origPrefix := log.Writer(), log.Flags(), log.Prefix()
	log.SetOutput(&buf)
	log.SetFlags(0)
	log.SetPrefix("")
	defer func() {
		log.SetOutput(origOut)
		log.SetFlags(origFlags)
		log.SetPrefix(origPrefix)
	}()
	fn()
	return buf.String()
}

// bigRequest builds a request whose prompt estimates to roughly wantTokens.
func bigRequest(model string, wantTokens int) providers.Request {
	return providers.Request{
		Model:    model,
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: strings.Repeat("x", wantTokens*approxBytesPerToken)}}}},
	}
}

// Ollama drops what does not fit and answers anyway, so the driver says it:
// the prompt's size, the window, where that window came from, and the setting
// that raises it for this registration (the hosted and the local one are the
// same driver with different settings).
func TestNumCtx_AnOverWindowPromptIsLogged(t *testing.T) {
	for _, tc := range []struct {
		name, id, ps, model string
		tokens              int
		want, not           []string
	}{
		{"local", "ollama-local", `{"models":[]}`, "glm-4.7-flash", 7104,
			[]string{"7104", "4096", "assumed", "glm-4.7-flash", "LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX"}, nil},
		{"hosted", "ollama", `{"models":[]}`, "gpt-oss:120b", 9000,
			[]string{"providers.ollama.options.num_ctx"}, []string{"LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX"}},
		{"the same prompt in a larger loaded window", "ollama-local", `{"models":[{"name":"glm-4.7-flash","context_length":65535}]}`, "glm-4.7-flash", 7104,
			nil, []string{"exceeds"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			var probes int32
			srv := numCtxServer(tc.ps, &body, &probes)
			defer srv.Close()
			d := New(tc.id, "", srv.URL, streamhttp.Options{}, nil)
			out := captureLog(func() {
				if _, err := drain(d.Call(context.Background(), bigRequest(tc.model, tc.tokens))); err != nil {
					t.Fatal(err)
				}
			})
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("the warning lacks %q:\n%s", want, out)
				}
			}
			for _, not := range tc.not {
				if strings.Contains(out, not) {
					t.Errorf("the log says %q:\n%s", not, out)
				}
			}
		})
	}
}
