package builtin

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

var updateSyncGolden = flag.Bool("update-sync-golden", false, "rewrite testdata/document_sync_peer.golden from this run")

// idPattern matches the ids a run mints (UUIDs and 32-hex ids), so the golden
// holds the shape of what crossed and not this run's ids.
var idPattern = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|\b[0-9a-f]{32}\b`)

// recordingHandler records each request body, ids normalised, before the peer
// answers it.
type recordingHandler struct {
	mu   sync.Mutex
	sent []string
	next http.Handler
}

func (h *recordingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var v any
	_ = json.Unmarshal(body, &v)
	canon, _ := json.Marshal(v) // sorted keys: the golden does not depend on map order
	h.mu.Lock()
	h.sent = append(h.sent, idPattern.ReplaceAllString(string(canon), "<id>"))
	h.mu.Unlock()
	r.Body = io.NopCloser(bytes.NewReader(body))
	h.next.ServeHTTP(w, r)
}

// TestDocumentSync_PeerBindingIsByteIdenticalThroughTheRemoteSeam pins what a
// peer binding does, op by op: each answer of set_remote, diff_remote and sync
// (pull and push), and every request the peer receives. The golden was written
// from the bridge before RFC IC put the peer behind the Remote interface; a
// change to any answer or request fails here.
func TestDocumentSync_PeerBindingIsByteIdenticalThroughTheRemoteSeam(t *testing.T) {
	peer := newStatefulPeer()
	rec := &recordingHandler{next: peer.handler()}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	d, ctx, _ := documentFixture(t)
	d.Cfg = &config.Config{DocumentSources: map[string]config.DocumentSource{
		"peerA": {Config: config.DocumentSourceConfig{BaseURL: srv.URL}},
	}}

	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Local"}`)
	docID := out["document_id"].(string)
	docExec(t, d, ctx, fmt.Sprintf(`{"op":"upsert_chunk","scope":"user","document_id":%q,"natural_key":"nk1","title":"Alpha","type":"note","body":"local-1"}`, docID))
	docExec(t, d, ctx, fmt.Sprintf(`{"op":"upsert_chunk","scope":"user","document_id":%q,"natural_key":"nk2","title":"Beta","type":"note","body":"local-2"}`, docID))
	docExec(t, d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"Plain","body":"unkeyed"}`, docID))

	var transcript []string
	step := func(name, call string) {
		t.Helper()
		_, res := docExec(t, d, ctx, call)
		rec.mu.Lock()
		sent := append([]string(nil), rec.sent...)
		rec.sent = nil
		rec.mu.Unlock()
		sort.Strings(sent) // the reconcile walks maps: the set crosses, not the order
		answer := idPattern.ReplaceAllString(res.Text, "<id>")
		transcript = append(transcript, fmt.Sprintf("## %s (error=%v)\n%s\n-- sent --\n%s\n", name, res.IsError, answer, strings.Join(sent, "\n")))
	}
	step("set_remote", fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/remote"}`, docID))
	step("diff_remote before", fmt.Sprintf(`{"op":"diff_remote","scope":"user","id":%q}`, docID))
	step("sync push", fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"push"}`, docID))
	step("sync push again", fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"push"}`, docID))
	step("sync pull", fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	step("diff_remote after", fmt.Sprintf(`{"op":"diff_remote","scope":"user","id":%q}`, docID))
	step("sync bad direction", fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"sideways"}`, docID))

	got := strings.Join(transcript, "\n")
	path := filepath.Join("testdata", "document_sync_peer.golden")
	if *updateSyncGolden {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the golden (write it with -update-sync-golden on the bridge before the change): %v", err)
	}
	if got != string(want) {
		t.Errorf("a peer binding no longer behaves as it did.\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}
