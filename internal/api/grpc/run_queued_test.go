package grpc

import (
	"context"
	"fmt"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// Every steering RPC tells a run that has not started from one that is gone,
// with the reason the HTTP body carries as its code.
func TestGrpcSteering_ARunThatHasNotStartedIsFailedPreconditionRunQueued(t *testing.T) {
	ctx := context.Background()
	refused := fmt.Errorf("refused: %w", connector.ErrRunQueued)
	for name, tc := range map[string]struct {
		mock connector.Connector
		call func(loomcyclepb.LoomcycleClient) error
	}{
		"RunInput": {&interactiveMock{steerErr: refused}, func(c loomcyclepb.LoomcycleClient) error {
			_, err := c.RunInput(ctx, &loomcyclepb.RunInputRequest{RunId: "r_x", Text: "go"})
			return err
		}},
		"RunInput's retune": {&interactiveMock{retuneErr: refused, steerDelivered: true}, func(c loomcyclepb.LoomcycleClient) error {
			_, err := c.RunInput(ctx, &loomcyclepb.RunInputRequest{RunId: "r_x", Text: "go", Model: "m"})
			return err
		}},
		"RetuneRun": {&interactiveMock{retuneErr: refused}, func(c loomcyclepb.LoomcycleClient) error {
			_, err := c.RetuneRun(ctx, &loomcyclepb.RetuneRunRequest{RunId: "r_x", Model: "m"})
			return err
		}},
		"CancelTurn": {&parityMock{cancelErr: refused}, func(c loomcyclepb.LoomcycleClient) error {
			_, err := c.CancelTurn(ctx, &loomcyclepb.CancelTurnRequest{RunId: "r_x"})
			return err
		}},
		"CompactRun": {&parityMock{compactErr: refused}, func(c loomcyclepb.LoomcycleClient) error {
			_, err := c.CompactRun(ctx, &loomcyclepb.CompactRunRequest{RunId: "r_x"})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			client, cleanup := startTestServerWithConnector(t, tc.mock)
			defer cleanup()
			st := status.Convert(tc.call(client))
			if st.Code() != codes.FailedPrecondition {
				t.Fatalf("code = %s (%s), want FailedPrecondition", st.Code(), st.Message())
			}
			for _, d := range st.Details() {
				if info, ok := d.(*errdetails.ErrorInfo); ok {
					if info.GetReason() != connector.RunQueuedCode || info.GetMetadata()["is_retryable"] != "true" {
						t.Errorf("ErrorInfo = %v, want reason run_queued and is_retryable true", info)
					}
					return
				}
			}
			t.Error("no ErrorInfo on the status")
		})
	}
}
