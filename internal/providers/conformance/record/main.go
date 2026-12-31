// Command record asks a live provider the conformance requests and saves its
// answers as testdata. It costs a few short model calls, so nothing runs it by
// itself. From internal/providers:
//
//	go run ./conformance/record -driver anthropic -key-env ANTHROPIC_API_KEY -model claude-haiku-4-5
//	go run ./conformance/record -driver ollama -base-url http://localhost:11434 -model qwen3:8b
//
// The key is read from the environment variable named, and sent only by the
// driver. Only response bodies are saved, never headers, and ids, signatures
// and times are removed from them (conformance.Scrub). Read the diff before
// committing it all the same.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/conformance"

	_ "github.com/denn-gubsky/loomcycle/internal/providers/anthropic"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/deepseek"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/gemini"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/llamacpp"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/ollama"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/openai"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/vllm"
)

func main() {
	driver := flag.String("driver", "", "registered driver name")
	model := flag.String("model", "", "model to ask (default: the driver's in conformance.Entries)")
	baseURL := flag.String("base-url", "", "endpoint (default: the driver's)")
	keyEnv := flag.String("key-env", "", "name of the environment variable that holds the API key")
	numCtx := flag.Int("num-ctx", 0, "ollama: context size to ask for")
	only := flag.String("case", "", "record only this case")
	dir := flag.String("dir", "", "directory under testdata (default: the driver's first)")
	out := flag.String("testdata", "conformance/testdata", "testdata directory")
	flag.Parse()

	if err := run(*driver, *model, *baseURL, *keyEnv, *only, *dir, *out, *numCtx); err != nil {
		fmt.Fprintln(os.Stderr, "record:", err)
		os.Exit(1)
	}
}

func run(driver, model, baseURL, keyEnv, only, dir, out string, numCtx int) error {
	entries := conformance.Entries()
	i := slices.IndexFunc(entries, func(e conformance.Entry) bool { return e.Driver == driver })
	if i < 0 {
		return fmt.Errorf("no conformance entry for driver %q", driver)
	}
	entry := entries[i]
	if model != "" {
		entry.Model = model
	}
	if dir == "" {
		dir = entry.Dirs[0]
	}
	tap := &bodyTap{next: http.DefaultTransport}
	opts := providers.DriverOptions{ID: driver, BaseURL: baseURL, APIKey: os.Getenv(keyEnv), HTTPClient: &http.Client{Transport: tap}}
	if numCtx > 0 {
		opts.Options = map[string]any{"num_ctx": numCtx}
	}
	p, err := providers.NewDriver(driver, opts)
	if err != nil {
		return err
	}
	for _, c := range conformance.Recorded() {
		if only != "" && string(c) != only {
			continue
		}
		if err := record(p, entry, c, tap, filepath.Join(out, entry.Dialect.File(dir, c)), out); err != nil {
			return fmt.Errorf("%s: %w", c, err)
		}
	}
	return nil
}

// record asks for c and saves the answer, unless it is not an answer to c: a
// model that did not call the tool recorded nothing useful.
func record(p providers.Provider, e conformance.Entry, c conformance.Case, tap *bodyTap, file, root string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tap.buf.Reset()
	ch, err := p.Call(ctx, e.Request(c))
	if err != nil {
		return err
	}
	var events []providers.Event
	for ev := range ch {
		events = append(events, ev)
	}
	if bad := e.Check(c, events); len(bad) > 0 {
		if _, known := e.Gaps[c]; !known {
			return fmt.Errorf("not saved: %s", strings.Join(bad, "; "))
		}
		fmt.Fprintf(os.Stderr, "%s: a known gap of the driver: %s\n", c, strings.Join(bad, "; "))
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(file, conformance.Scrub(tap.buf.Bytes()), 0o600); err != nil {
		return err
	}
	fmt.Println("saved", file)
	return list(root, file, conformance.Recording{Origin: "recorded", Model: e.Model, Date: time.Now().UTC().Format(time.DateOnly)})
}

// list writes file's entry into recordings.json.
func list(root, file string, rec conformance.Recording) error {
	index := filepath.Join(root, "recordings.json")
	// #nosec G304 -- a developer command: root is its own -testdata flag
	raw, err := os.ReadFile(index)
	if err != nil {
		return err
	}
	all := map[string]conformance.Recording{}
	if err := json.Unmarshal(raw, &all); err != nil {
		return err
	}
	rel, err := filepath.Rel(root, file)
	if err != nil {
		return err
	}
	all[filepath.ToSlash(rel)] = rec
	raw, err = json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(index, append(raw, '\n'), 0o600)
}

// bodyTap keeps a copy of the last streamed answer's body.
type bodyTap struct {
	next http.RoundTripper
	buf  bytes.Buffer
}

func (t *bodyTap) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil || r.Method != http.MethodPost || strings.HasSuffix(r.URL.Path, "/api/show") {
		return resp, err
	}
	t.buf.Reset()
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(resp.Body, &t.buf), resp.Body}
	return resp, nil
}
