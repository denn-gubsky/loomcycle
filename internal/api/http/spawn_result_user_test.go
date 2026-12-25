package http

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// A token decides whose run it starts, so a user_id naming someone else is
// ignored. The answer says who the run belongs to; before, it looked as if
// the user_id had been taken.
func TestSpawnResult_NamesTheUserTheRunBelongsTo(t *testing.T) {
	_, ts, _ := restrictedFixtureServer(t)
	spawn := func(extra string) string {
		return `{"agent":"other","user_id":"alice","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]` + extra + `}`
	}
	for _, tc := range []struct{ name, body string }{
		{"join", `{"spawns":[` + spawn("") + `]}`},
		{"detach", `{"mode":"detach","spawns":[` + spawn("") + `]}`},
		{"a held key starts the run", `{"spawns":[` + spawn(`,"idempotency_key":"k1"`) + `]}`},
		{"a held key joins it", `{"spawns":[` + spawn(`,"idempotency_key":"k1"`) + `]}`},
	} {
		code, body := bearerCall(t, ts, freeBearer, "POST", "/v1/runs:batch", tc.body)
		var res connector.BatchSpawnResult
		if err := json.Unmarshal([]byte(body), &res); err != nil || code != 200 || len(res.Results) != 1 {
			t.Fatalf("%s: status %d, err %v: %s", tc.name, code, err, body)
		}
		if got := res.Results[0].UserID; got != "dev" {
			t.Errorf("%s: user_id = %q, want the token's own user %q: %s", tc.name, got, "dev", body)
		}
	}

	// The streamed start says it on its agent frame.
	code, body := bearerCall(t, ts, freeBearer, "POST", "/v1/runs", spawn(""))
	_, frame, ok := strings.Cut(body, "event: agent\n")
	if frame, _, _ = strings.Cut(frame, "\n\n"); code != 200 || !ok || !strings.Contains(frame, `"user_id":"dev"`) {
		t.Errorf("POST /v1/runs: status %d, agent frame %q, want user_id dev", code, frame)
	}

	// A child that never started belongs to nobody.
	code, body = bearerCall(t, ts, freeBearer, "POST", "/v1/runs:batch", `{"spawns":[`+strings.Replace(spawn(""), "other", "no-such-agent", 1)+`]}`)
	if code != 200 || strings.Contains(body, "user_id") {
		t.Errorf("an unstarted child: status %d, want no user_id: %s", code, body)
	}
}

// A run started with no authenticated token keeps the user it was given.
func TestSpawnResult_OpenModeKeepsTheRequestedUser(t *testing.T) {
	s, gate := newGatedBatchServer(t, 2)
	gate <- struct{}{}
	res, err := s.SpawnRunBatch(authz.WithMode(context.Background(), authz.ModeCompat), connector.BatchSpawnRequest{
		Spawns: []connector.SpawnRunRequest{{Agent: "r", UserID: "alice", Segments: oneUserSeg("a")}},
	})
	if err != nil || res.Results[0].UserID != "alice" {
		t.Fatalf("result = %+v, err %v, want user alice", res.Results, err)
	}
}
