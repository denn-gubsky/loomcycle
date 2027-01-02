package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// The single-run read returns the metadata a run was started with, over HTTP
// and through the connector the MCP tools use: whoever may read the run can
// tell what it was started for. What a webhook took from a payload is not in
// it, and a no-trace run keeps none.
func TestRunMetadata_TheSingleRunReadReturnsIt(t *testing.T) {
	s, gate := newGatedBatchServer(t, 4)
	ts := httptest.NewServer(s.Mux())
	t.Cleanup(ts.Close)
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)

	gate <- struct{}{}
	status, body := postKeyedRun(t, ts.URL, `{"agent":"r","agent_id":"a_meta","metadata":{"project":"p-7","nested":{"n":3}},"segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, body %s", status, body)
	}
	gate <- struct{}{}
	noTrace := startRunOnce(s, ctx, runner.RunInput{Agent: "r", AgentID: "a_quiet", Retention: retentionmode.None, Metadata: map[string]any{"project": "p-7"}, Segments: oneUserSeg("go")})
	if err := noTrace.wait(t); err != nil {
		t.Fatal(err)
	}
	gate <- struct{}{}
	payload := startRunOnce(s, ctx, runner.RunInput{Agent: "r", AgentID: "a_hook", Metadata: map[string]any{"project": "p-8"}, PayloadMetadata: map[string]any{"title": "anyone's text"}, Segments: oneUserSeg("go")})
	if err := payload.wait(t); err != nil {
		t.Fatal(err)
	}

	for agentID, want := range map[string]string{"a_meta": `{"nested":{"n":3},"project":"p-7"}`, "a_quiet": "", "a_hook": `{"project":"p-8"}`} {
		run, err := s.store.GetRunByAgentID(context.Background(), agentID)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get(ts.URL + "/v1/runs/" + run.ID)
		if err != nil {
			t.Fatal(err)
		}
		var read struct {
			Spec json.RawMessage `json:"spec"`
		}
		err = json.NewDecoder(resp.Body).Decode(&read)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		viaConnector, err := s.GetRunByRunID(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		for surface, spec := range map[string]json.RawMessage{"HTTP": read.Spec, "connector": viaConnector.Spec} {
			var got struct {
				Metadata json.RawMessage `json:"metadata"`
			}
			if err := json.Unmarshal(spec, &got); err != nil || canonJSON(t, got.Metadata) != want {
				t.Errorf("%s, %s: metadata = %s (err %v), want %s", agentID, surface, got.Metadata, err, want)
			}
			if strings.Contains(string(spec), "anyone's text") {
				t.Errorf("%s, %s: the payload's metadata is served as the run's: %s", agentID, surface, spec)
			}
		}
	}
}

// The record masks a secret the server knows, and leaves out metadata too
// large to keep, saying so.
func TestRunMetadataRecord_MasksAndBounds(t *testing.T) {
	const secret = "s3cr3t-value-0123456789"
	r := redact.New(map[string]string{"SOME_API_KEY": secret}, true)
	kept, omitted := runMetadataRecord(r, map[string]any{"list": []any{"token " + secret}, "n": 1})
	if omitted || !json.Valid(kept) || strings.Contains(string(kept), secret) || !strings.Contains(string(kept), `"n":1`) {
		t.Errorf("kept %s, omitted %v", kept, omitted)
	}
	if kept, omitted := runMetadataRecord(nil, map[string]any{"big": strings.Repeat("x", runMetadataCap)}); kept != nil || !omitted {
		t.Errorf("over the cap: kept %d bytes, omitted %v", len(kept), omitted)
	}
	if kept, omitted := runMetadataRecord(nil, nil); kept != nil || omitted {
		t.Errorf("none: %s, %v", kept, omitted)
	}
}
