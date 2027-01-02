package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// refusedCall is a call a tool must refuse; mentions is what the refusal has to
// say, so that a call refused for another reason does not pass.
type refusedCall struct{ rule, call, mentions string }

func wantCallsRefused(t *testing.T, tool tools.Tool, ctx context.Context, rows []refusedCall) {
	t.Helper()
	for _, r := range rows {
		t.Run(r.rule, func(t *testing.T) {
			wantRefused(t, execDef(t, tool, ctx, r.call), r.call, r.mentions)
		})
	}
}

// wantInText checks what an accepted call's answer says and does not say.
func wantInText(t *testing.T, res tools.Result, has, hasNot []string) {
	t.Helper()
	if res.IsError {
		t.Fatalf("refused: %s", res.Text)
	}
	for _, s := range has {
		if !strings.Contains(res.Text, s) {
			t.Errorf("answer lacks %q: %s", s, res.Text)
		}
	}
	for _, s := range hasNot {
		if strings.Contains(res.Text, s) {
			t.Errorf("answer should not hold %q: %s", s, res.Text)
		}
	}
}
