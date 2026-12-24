package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluideffects"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// effect is op=effect (RFC IR §11): a list of effects the pages open on the
// surface play once. It changes and stores nothing.
func (s *Surface) effect(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, cur fluid.Tree, in surfaceInput) tools.Result {
	if len(in.Effects) == 0 {
		return workspaceRefusal("invalid_argument", "effect needs effects")
	}
	list, err := fluid.EffectsFor(cur, in.Effects)
	switch {
	case errors.Is(err, fluid.ErrEffectTarget):
		return workspaceRefusal("effect_target_missing", err.Error())
	case err != nil:
		return workspaceRefusal("invalid_argument", err.Error())
	}
	if fluid.HasSound(list) && !s.Config.Media.SoundsOn() {
		return soundsOff("effects")
	}
	if err := fluid.CheckAudience(in.To); err != nil {
		return workspaceRefusal("invalid_argument", err.Error())
	}
	if !s.plays.take(exp.ID, time.Now()) {
		return workspaceRefusal("rate_limited", fmt.Sprintf("a surface takes at most %d effect calls a second", surfacePostsPerSecond))
	}
	delivered := 0
	if s.Effects != nil {
		delivered = s.Effects.Send(ctx, cur, fluideffects.Play{Exposure: exp.ID, Effects: list, To: in.To})
	}
	b, _ := json.Marshal(map[string]any{"workspace": row.Name, "delivered": delivered})
	return tools.Result{Text: string(b)}
}
