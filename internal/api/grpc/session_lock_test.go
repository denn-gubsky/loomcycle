package grpc

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// Both ways to continue a session over gRPC, Continue and a Run with a
// session_id, hold it in every replica, as the HTTP routes do: two replicas
// must not take turns on one session at once, nor start a second run beside an
// interactive one whose client left.
func TestContinueAndRun_TakeTheSessionLockAcrossReplicas(t *testing.T) {
	fr := &fakeRunner{registered: registrationFrame{AgentID: "a", RunID: "r", SessionID: "s"}}
	client, cleanup := startTestServerWithRunner(t, fr)
	defer cleanup()

	cs, err := client.Continue(context.Background(), &loomcyclepb.ContinueRequest{SessionId: "s"})
	if err != nil {
		t.Fatal(err)
	}
	drain(t, cs)
	if !fr.lastInput.SessionLockAcrossReplicas {
		t.Error("Continue: the RunInput does not take the session lock across replicas")
	}

	fr.lastInput = runner.RunInput{}
	rs, err := client.Run(context.Background(), &loomcyclepb.RunRequest{Agent: "default", SessionId: "s"})
	if err != nil {
		t.Fatal(err)
	}
	drain(t, rs)
	if fr.lastInput.SessionID != "s" || !fr.lastInput.SessionLockAcrossReplicas {
		t.Errorf("Run with a session_id: session %q, lock across replicas %v; want s, true",
			fr.lastInput.SessionID, fr.lastInput.SessionLockAcrossReplicas)
	}
}
