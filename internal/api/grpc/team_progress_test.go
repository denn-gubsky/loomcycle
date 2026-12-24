package grpc

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

func TestEventToProto_CarriesTheTeamProgress(t *testing.T) {
	out := eventToProto(providers.Event{Type: providers.EventTeamProgress, TeamProgress: &providers.TeamProgressInfo{
		State: "develop", Visit: 3, Iteration: 2, IterationLimit: 5, Limit: "state",
		Takes: []providers.TeamTakes{{From: "review", On: "pushback:rework", To: "develop", Taken: 1, MaxTakes: 4}}}}).GetTeamProgress()
	if out.GetState() != "develop" || out.GetVisit() != 3 || out.GetIteration() != 2 || out.GetIterationLimit() != 5 || out.GetLimit() != "state" || len(out.GetTakes()) != 1 {
		t.Fatalf("team_progress = %+v", out)
	}
	if k := out.GetTakes()[0]; k.GetFrom() != "review" || k.GetOn() != "pushback:rework" || k.GetTo() != "develop" || k.GetTaken() != 1 || k.GetMaxTakes() != 4 {
		t.Errorf("takes = %+v", k)
	}
	if eventToProto(providers.Event{Type: providers.EventText}).GetTeamProgress() != nil {
		t.Error("another event carries team_progress")
	}
}

// A field added to the payload fails here until the clients carry it.
func TestTeamProgress_ClientsCarryEveryField(t *testing.T) {
	for _, tc := range []struct {
		typ    reflect.Type
		ts, py string
	}{
		{reflect.TypeOf(providers.TeamProgressInfo{}), "export interface TeamProgressInfo {", "class TeamProgress:"},
		{reflect.TypeOf(providers.TeamTakes{}), "export interface TeamTakes {", "class TeamTakes:"},
	} {
		for path, mark := range map[string][2]string{
			"../../../adapters/ts/src/types.ts":            {tc.ts, "\n}"},
			"../../../adapters/python/loomcycle/events.py": {tc.py, "\n\n\n"},
		} {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Skipf("%s not readable from here: %v", path, err)
			}
			_, blk, ok := strings.Cut(string(b), mark[0])
			if !ok {
				t.Fatalf("%s: %q not found", path, mark[0])
			}
			blk, _, _ = strings.Cut(blk, mark[1])
			for i := 0; i < tc.typ.NumField(); i++ {
				f, _, _ := strings.Cut(tc.typ.Field(i).Tag.Get("json"), ",")
				if !strings.Contains(blk, " "+f+":") && !strings.Contains(blk, " "+f+"?:") && !strings.Contains(blk, " "+f+"_:") {
					t.Errorf("%s: %s does not carry %s", path, mark[0], f)
				}
			}
		}
	}
}
