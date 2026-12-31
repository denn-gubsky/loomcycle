package http

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// A per-run context block is merged over the agent's per field and handed to
// the loop; nothing between the wire and the loop checked its bounds.
func TestRun_PerRunContextBadValueIsRefused(t *testing.T) {
	_, ts, _, _ := routedServer(t)

	code, body := postRoutedRun(t, ts,
		`{"agent":"router","context":{"autorecap_at_pct":10},`+routedSegments+`}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "context.autorecap_at_pct") {
		t.Fatalf("status = %d (%s), want 400 naming context.autorecap_at_pct", code, strings.TrimSpace(body))
	}
}

// The effective definition is what configured runs and the effective-config
// report are built from, so it refuses the same block.
func TestEffectiveDef_ContextBadValueIsRefused(t *testing.T) {
	s, _, _, _ := routedServer(t)
	bad := "sideways"
	_, err := s.effectiveDef(context.Background(), "", config.AgentDef{}, runOverrides{Context: &config.Context{Mode: &bad}})
	if !errors.Is(err, runner.ErrInvalidArgument) || !strings.Contains(err.Error(), "context.mode") {
		t.Fatalf("err = %v, want an invalid-argument error naming context.mode", err)
	}
}
