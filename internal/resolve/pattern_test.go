package resolve

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// RFC BG model-pattern resolution. These lock the resolver's expansion of a
// `model_pattern` glob against the live catalog: it must pick the NEWEST listed
// model (numeric-run ranking via internal/modelver), honour the Anthropic
// bare-rolling-alias convention, fall through on a no-match rather than
// hard-fail, and surface a silent model bump on the log.

// patternReq builds a tier request whose single "low" candidate is a pattern on
// the given provider — the minimal shape that exercises the tier path without
// leaning on the library fixture.
func patternReq(name, provider, glob string) AgentRequest {
	return AgentRequest{
		Name:      name,
		Tier:      "low",
		Providers: []string{provider},
		Models:    map[string][]Candidate{"low": {{Provider: provider, ModelPattern: glob}}},
	}
}

func TestResolve_PatternMoveLogsWarn(t *testing.T) {
	r := NewResolver([]string{"anthropic"}, nil)
	var buf bytes.Buffer
	r.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	logLines := func() []string {
		out := strings.TrimSpace(buf.String())
		if out == "" {
			return nil
		}
		return strings.Split(out, "\n")
	}
	r.SetReachable("anthropic", true, []string{"claude-haiku-4-5-20251001"}, "")

	// First resolution records the concrete model — nothing to compare against,
	// so it must NOT warn.
	if _, err := r.Resolve(patternReq("doc-agent", "anthropic", "claude-haiku-*")); err != nil {
		t.Fatalf("Resolve #1: %v", err)
	}
	if logs := logLines(); len(logs) != 0 {
		t.Fatalf("first-seen resolution logged %d line(s), want 0: %q", len(logs), logs)
	}

	// A newer snapshot appears in the catalog — the pattern now resolves to a
	// DIFFERENT concrete model, which must be logged so the operator sees the bump.
	r.SetReachable("anthropic", true, []string{
		"claude-haiku-4-5-20251001",
		"claude-haiku-5-20260101",
	}, "")
	dec, err := r.Resolve(patternReq("doc-agent", "anthropic", "claude-haiku-*"))
	if err != nil {
		t.Fatalf("Resolve #2: %v", err)
	}
	if dec.Model != "claude-haiku-5-20260101" {
		t.Errorf("resolved model = %q, want claude-haiku-5-20260101", dec.Model)
	}
	logs := logLines()
	if len(logs) != 1 {
		t.Fatalf("moved resolution logged %d line(s), want 1: %q", len(logs), logs)
	}
	for _, want := range []string{
		"level=WARN",
		"model-pattern: resolution moved to a new model",
		"provider=anthropic",
		`pattern=claude-haiku-*`,
		"previous_model=claude-haiku-4-5-20251001",
		"model=claude-haiku-5-20260101",
	} {
		if !strings.Contains(logs[0], want) {
			t.Errorf("change-log line missing %q: %s", want, logs[0])
		}
	}
}

func TestCascade_ExpandsPatternToConcreteModel(t *testing.T) {
	// The routing view calls Cascade — a pattern candidate must show the concrete
	// model it would resolve to now, so the availability dot is meaningful.
	r := NewResolver([]string{"anthropic"}, nil)
	r.SetReachable("anthropic", true, []string{
		"claude-sonnet-5",
		"claude-sonnet-4-6",
	}, "")

	casc := r.Cascade(patternReq("routing-view", "anthropic", "claude-sonnet-*"))
	if len(casc) != 1 {
		t.Fatalf("cascade len = %d, want 1", len(casc))
	}
	if casc[0].Model != "claude-sonnet-5" {
		t.Errorf("cascade model = %q, want claude-sonnet-5", casc[0].Model)
	}
}

func TestCascade_UnresolvablePatternKeepsGlobForDisplay(t *testing.T) {
	// When the pattern resolves to nothing (empty/renamed catalog), Cascade keeps
	// the raw glob in Model so the routing view shows the pattern with an
	// unavailable dot rather than an empty cell.
	r := NewResolver([]string{"anthropic"}, nil)
	r.SetReachable("anthropic", true, []string{"claude-haiku-4-5-20251001"}, "")

	casc := r.Cascade(patternReq("routing-view", "anthropic", "claude-nonexistent-*"))
	if len(casc) != 1 {
		t.Fatalf("cascade len = %d, want 1", len(casc))
	}
	if casc[0].Model != "claude-nonexistent-*" {
		t.Errorf("cascade model = %q, want the raw glob claude-nonexistent-*", casc[0].Model)
	}
}
