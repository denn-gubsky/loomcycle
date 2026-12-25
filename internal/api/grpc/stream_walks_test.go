package grpc

import (
	"context"
	"io"
	"maps"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

type walkStreamMock struct {
	mockConnector
	got    connector.WalkStreamRequest
	frames []connector.WalkStreamFrame
	err    error
}

func (m *walkStreamMock) StreamWalks(_ context.Context, req connector.WalkStreamRequest, visit connector.WalkStreamVisitor) error {
	m.got = req
	for _, f := range m.frames {
		if err := visit(f); err != nil {
			return err
		}
	}
	return m.err
}

func TestGrpcStreamWalks_ForwardsTheFilterAndSendsEveryFrame(t *testing.T) {
	m := &walkStreamMock{frames: []connector.WalkStreamFrame{{Open: true},
		{Event: &connector.RunStateEvent{RunID: "r_w", NeedsPerson: &awaited.PersonNeeded{}}}, {Lost: 3}}}
	client, cleanup := startTestServerWithConnector(t, m)
	defer cleanup()
	stream, err := client.StreamWalks(context.Background(), &loomcyclepb.StreamWalksRequest{Labels: map[string]string{"project": "p1"}, Team: "dev", WalksOnly: true, Tenant: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	var got []*loomcyclepb.WalkStreamFrame
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, f)
	}
	// A count of 0 is news, so the field must be there.
	if len(got) != 3 || got[0].GetOpen() == nil || got[1].GetRunState().GetRunId() != "r_w" || got[1].GetRunState().GetNeedsPerson() == nil || got[2].GetGap().GetLost() != 3 {
		t.Errorf("frames = %v, want open, the event with its needs_person, and the gap", got)
	}
	if m.got.Team != "dev" || !m.got.WalksOnly || m.got.Tenant != "acme" || !maps.Equal(m.got.Labels, map[string]string{"project": "p1"}) {
		t.Errorf("the connector received %+v", m.got)
	}

	m.frames, m.err = nil, connector.ErrInvalidWalkFilter
	stream, err = client.StreamWalks(context.Background(), &loomcyclepb.StreamWalksRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a refused filter = %v, want InvalidArgument", err)
	}
}
