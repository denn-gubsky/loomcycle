package docremote

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// recordingPeer answers get_document and export_md and records every request
// body, so a test can pin what the client sends.
type recordingPeer struct {
	mu   sync.Mutex
	sent []string
}

func (p *recordingPeer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		b, _ := json.Marshal(in)
		p.mu.Lock()
		p.sent = append(p.sent, string(b))
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch in["op"] {
		case "get_document":
			if in["path"] == "/missing" {
				_ = json.NewEncoder(w).Encode(map[string]any{})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"document_id": "d1", "root_chunk_id": "r1"})
		case "export_md":
			_ = json.NewEncoder(w).Encode(map[string]any{"markdown": "# T\n\nbody\n"})
		}
	})
}

func newRecordingClient(t *testing.T) (*Client, *recordingPeer) {
	t.Helper()
	p := &recordingPeer{}
	srv := httptest.NewServer(p.handler())
	t.Cleanup(srv.Close)
	c, err := New(Options{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return c, p
}

// The peer behind the Remote interface sends exactly the get_document request
// the peer bridge always sent, so a peer cannot tell the seam is there.
func TestPeerRemote_ResolveSendsTheBridgesGetDocument(t *testing.T) {
	c, p := newRecordingClient(t)
	var r Remote = c
	ref, err := r.Resolve(context.Background(), Locator{Ref: "/docs/x", Scope: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if ref.DocumentID != "d1" || ref.RootChunkID != "r1" {
		t.Errorf("Resolve = %+v", ref)
	}
	if want := `{"op":"get_document","path":"/docs/x","scope":"user"}`; len(p.sent) != 1 || p.sent[0] != want {
		t.Errorf("sent %v, want exactly %s", p.sent, want)
	}
	if ref, err := r.Resolve(context.Background(), Locator{Ref: "/missing", Scope: "user"}); err != nil || ref.DocumentID != "" {
		t.Errorf("a document the peer does not name = %+v, %v; want an empty reference and no error", ref, err)
	}
}

// A peer reads as clean Markdown, its revision the text's hash; it declares
// keyed reconciliation and no conditional write or change cursor, and refuses
// the calls it does not serve.
func TestPeerRemote_DeclaresItsCapabilitiesAndRefusesTheRest(t *testing.T) {
	c, p := newRecordingClient(t)
	var r Remote = c
	if r.Kind() != KindLoomcycle {
		t.Errorf("Kind = %q", r.Kind())
	}
	if got := r.Capabilities(); got != (Capabilities{KeyedChunks: true, Text: true}) {
		t.Errorf("Capabilities = %+v", got)
	}
	content, err := r.Read(context.Background(), Locator{Ref: "/docs/x", Scope: "tenant"})
	if err != nil {
		t.Fatal(err)
	}
	if content.Text != "# T\n\nbody\n" || !strings.HasPrefix(content.Revision, "sha256:") {
		t.Errorf("Read = %+v", content)
	}
	if last := p.sent[len(p.sent)-1]; !strings.Contains(last, `"op":"export_md"`) || !strings.Contains(last, `"include_metadata":false`) {
		t.Errorf("Read sent %s, want a clean export_md", last)
	}
	again, _ := r.Read(context.Background(), Locator{Ref: "/docs/x", Scope: "tenant"})
	if again.Revision != content.Revision {
		t.Errorf("the same text read twice has two revisions: %s, %s", content.Revision, again.Revision)
	}
	if _, err := r.Write(context.Background(), Locator{Ref: "/docs/x"}, Content{Text: "x"}, ""); !errors.Is(err, ErrNotSupported) {
		t.Errorf("Write = %v, want ErrNotSupported", err)
	}
	if _, err := r.Changes(context.Background(), Locator{Ref: "/docs/x"}, ""); !errors.Is(err, ErrNotSupported) {
		t.Errorf("Changes = %v, want ErrNotSupported", err)
	}
}
