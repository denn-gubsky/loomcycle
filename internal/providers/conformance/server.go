package conformance

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

//go:embed testdata
var testdata embed.FS

// Recording says where a testdata file came from.
type Recording struct {
	// Origin is "recorded" (by the record command, from a live provider) or
	// "written" (by hand, from the provider's documentation).
	Origin string `json:"origin"`
	Model  string `json:"model,omitempty"`
	Date   string `json:"date,omitempty"`
}

// Recordings is recordings.json: every file under testdata, by its path there.
func Recordings() (map[string]Recording, error) {
	raw, err := testdata.ReadFile("testdata/recordings.json")
	if err != nil {
		return nil, err
	}
	out := map[string]Recording{}
	return out, json.Unmarshal(raw, &out)
}

// File is c's recording in directory dir, relative to testdata.
func (d Dialect) File(dir string, c Case) string {
	ext := ".sse"
	if d.sep == "\n" {
		ext = ".ndjson"
	}
	return path.Join(dir, string(c)+ext)
}

// recording is the whole recorded body of c.
func (e Entry) recording(c Case) (string, error) {
	for _, dir := range e.Dirs {
		raw, err := testdata.ReadFile(path.Join("testdata", e.Dialect.File(dir, c)))
		if err == nil {
			return string(raw), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("%s: no recording of %s in %v", e.Driver, c, e.Dirs)
}

// body is what the server sends for c before it ends the response. A failure
// is cut from the recording of the answer it interrupts.
func (e Entry) body(c Case) (string, error) {
	from := Text
	switch c {
	case EOFAfterTool, EOFInTool:
		from = ToolCall
	case ErrorFirst:
		return e.ErrorFrame, nil
	default:
		if !c.Fails() {
			return e.recording(c)
		}
	}
	raw, err := e.recording(from)
	if err != nil {
		return "", err
	}
	frames := strings.SplitAfter(raw, e.Dialect.sep)
	end := slices.IndexFunc(frames, e.Dialect.finish)
	if end < 0 {
		return "", fmt.Errorf("%s: the recording of %s has no finish marker", e.Driver, from)
	}
	frames = frames[:end]
	keep, what := len(frames), ""
	switch c {
	case EOFAfterText:
		what = "text"
		if slices.IndexFunc(frames, e.Dialect.text) < 0 {
			keep = 0
		}
	case EOFAfterTool:
		what = "a complete tool call"
		if e.Dialect.tool != nil {
			keep = slices.IndexFunc(frames, e.Dialect.tool) + 1
		} else if slices.IndexFunc(frames, e.Dialect.partOfTool) < 0 {
			keep = 0
		}
	case EOFInTool:
		what = "a piece of a tool call"
		keep = slices.IndexFunc(frames, e.Dialect.partOfTool) + 1
	default: // ErrorAfterText, Reset, Idle
		what = "text"
		keep = slices.IndexFunc(frames, e.Dialect.text) + 1
	}
	if keep == 0 {
		return "", fmt.Errorf("%s: the recording of %s has no frame with %s before its finish marker, so %s cannot be cut from it",
			e.Driver, from, what, c)
	}
	out := strings.Join(frames[:keep], "")
	if c == ErrorAfterText {
		out += e.ErrorFrame
	}
	return out, nil
}

// idleTimeout is the driver's idle timeout in the Idle case. The other cases
// keep the default, so a slow machine cannot turn one of them into this one.
const idleTimeout = 100 * time.Millisecond

// Start serves cases, one per call of the driver and the last one again after
// that, and returns e's driver connected to them.
func (e Entry) Start(cases ...Case) (providers.Provider, func(), error) {
	bodies := make([]string, len(cases))
	for i, c := range cases {
		var err error
		if bodies[i], err = e.body(c); err != nil {
			return nil, nil, err
		}
	}
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Ollama's driver also asks which models are loaded, and about one.
		if r.Method != http.MethodPost || strings.HasSuffix(r.URL.Path, "/api/show") {
			http.NotFound(w, r)
			return
		}
		i := min(int(calls.Add(1)), len(cases)) - 1
		e.serve(w, r, cases[i], bodies[i])
	}))
	opts := providers.DriverOptions{ID: e.Driver, BaseURL: srv.URL, APIKey: "test-key"}
	if slices.Contains(cases, Idle) {
		opts.StreamOpts = streamhttp.Options{IdleTimeout: idleTimeout}
	}
	p, err := providers.NewDriver(e.Driver, opts)
	if err != nil {
		srv.Close()
		return nil, nil, err
	}
	return p, srv.Close, nil
}

func (e Entry) serve(w http.ResponseWriter, r *http.Request, c Case, body string) {
	w.Header().Set("Content-Type", e.Dialect.contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
	flush := http.NewResponseController(w)
	_ = flush.Flush()
	switch c {
	case Idle:
		<-r.Context().Done() // the driver gives up and closes the connection
	case Reset:
		conn, _, err := flush.Hijack()
		if err != nil {
			return
		}
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0) // close with a reset, not an orderly end
		}
		_ = conn.Close()
	}
}
