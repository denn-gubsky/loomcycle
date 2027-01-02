package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func TestContextPermissions_ReportsTheSpawnList(t *testing.T) {
	c := &Context{}
	for _, tc := range []struct {
		list *config.SpawnList
		want string
	}{
		{nil, `"unbounded"`},
		{&config.SpawnList{}, `[]`},
		{&config.SpawnList{"chat/*"}, `["chat/*"]`},
	} {
		ctx := tools.WithRunPolicy(context.Background(), tools.RunPolicy{Spawn: tc.list})
		res, err := c.execPermissions(ctx)
		if err != nil || res.IsError {
			t.Fatalf("permissions: %v %s", err, res.Text)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatal(err)
		}
		if got := string(out["spawn"]); got != tc.want {
			t.Errorf("spawn = %s, want %s", got, tc.want)
		}
	}
}
