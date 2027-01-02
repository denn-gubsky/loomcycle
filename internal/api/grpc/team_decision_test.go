package grpc

import (
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// A team walk's decision reaches gRPC clients with its payload, and only on
// its own event type.
func TestEventToProto_CarriesTheTeamDecision(t *testing.T) {
	answer := `{"model":"decide","answers":{"route":{"type":"choice","choice":"billing"}}}`
	out := eventToProto(providers.Event{Type: providers.EventTeamDecision, TeamDecision: &providers.TeamDecisionInfo{
		State: "triage", Visit: 2, Edge: "conditional:billing", Next: "billing-desk", Answer: json.RawMessage(answer),
	}})
	td := out.GetTeamDecision()
	if out.GetType() != "team_decision" || td.GetState() != "triage" || td.GetVisit() != 2 ||
		td.GetEdge() != "conditional:billing" || td.GetNext() != "billing-desk" || string(td.GetAnswer()) != answer {
		t.Errorf("proto = %+v", out)
	}
	if eventToProto(providers.Event{Type: providers.EventText, Text: "x"}).GetTeamDecision() != nil {
		t.Error("a text frame carries a team decision")
	}
}
