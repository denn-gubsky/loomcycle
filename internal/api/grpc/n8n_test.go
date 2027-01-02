package grpc

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// n8nMock embeds mockConnector and overrides ListChannels +
// StreamUserRunStates for the v0.9.x tests.
type n8nMock struct {
	mockConnector

	listChannelsResp connector.ListChannelsResponse
	listChannelsErr  error
	streamEvents     []connector.RunStateEvent
	streamErr        error
	lastStreamReq    connector.StreamUserRunStatesRequest
}

func (m *n8nMock) ListChannels(context.Context) (connector.ListChannelsResponse, error) {
	return m.listChannelsResp, m.listChannelsErr
}

func (m *n8nMock) StreamUserRunStates(_ context.Context, req connector.StreamUserRunStatesRequest, visit connector.RunStateVisitor) error {
	m.lastStreamReq = req
	for _, evt := range m.streamEvents {
		if err := visit(evt); err != nil {
			if errors.Is(err, connector.ErrStopStreaming) {
				return nil
			}
			return err
		}
	}
	return m.streamErr
}

func (m *n8nMock) Config(context.Context) ([]byte, error) {
	return nil, errors.New("not implemented")
}

func TestGrpcListChannels_HappyPath(t *testing.T) {
	mc := &n8nMock{
		listChannelsResp: connector.ListChannelsResponse{
			Channels: []connector.ChannelDescriptor{
				{Name: "alpha", MessageCount: 3, OldestVisibleAt: "2026-05-20T00:00:00Z"},
				// A document's change feed is no channel n8n can use.
				{Name: "documents/0101a323877fa6c3c57ab25245bac110/chunks", MessageCount: 2, Source: connector.ChannelSourceDocument},
				// Nor is a workspace's own channel.
				{Name: "_ws/ws_1/done", MessageCount: 1, Source: connector.ChannelSourceWorkspace},
				{Name: "beta", MessageCount: 0},
			},
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.ListChannels(context.Background(), &loomcyclepb.ListChannelsRequest{})
	if err != nil {
		t.Fatalf("ListChannels: %v", err)
	}
	if len(resp.GetChannels()) != 2 {
		t.Fatalf("got %d channels, want 2: %+v", len(resp.GetChannels()), resp.GetChannels())
	}
	if resp.GetChannels()[0].GetName() != "alpha" || resp.GetChannels()[0].GetMessageCount() != 3 {
		t.Errorf("channel[0] = %+v", resp.GetChannels()[0])
	}
}

// A channel's webhook binding crosses the wire as the JSON the HTTP listing
// carries, params and all; a channel with none carries nothing.
func TestGrpcListChannels_CarriesTheWebhookBinding(t *testing.T) {
	mc := &n8nMock{
		listChannelsResp: connector.ListChannelsResponse{
			Channels: []connector.ChannelDescriptor{
				{Name: "orders", Scope: "tenant", Webhooks: []config.ChannelWebhook{{Name: "crm", Params: map[string]any{"topic": "orders"}}}},
				{Name: "plain"},
			},
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.ListChannels(context.Background(), &loomcyclepb.ListChannelsRequest{})
	if err != nil {
		t.Fatalf("ListChannels: %v", err)
	}
	if got := string(resp.GetChannels()[0].GetWebhooksJson()); got != `[{"name":"crm","params":{"topic":"orders"}}]` {
		t.Errorf("orders webhooks_json = %s", got)
	}
	if got := resp.GetChannels()[1].GetWebhooksJson(); len(got) != 0 {
		t.Errorf("plain webhooks_json = %s, want empty", got)
	}
}

func TestGrpcStreamUserRunStates_StreamsAllEvents(t *testing.T) {
	mc := &n8nMock{
		streamEvents: []connector.RunStateEvent{
			{RunID: "r1", UserID: "user-a", Status: "running"},
			{RunID: "r2", UserID: "user-a", Status: "completed", StopReason: "end_turn"},
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	stream, err := client.StreamUserRunStates(context.Background(), &loomcyclepb.StreamUserRunStatesRequest{
		UserId:   "user-a",
		Statuses: []string{"running", "completed"},
	})
	if err != nil {
		t.Fatalf("StreamUserRunStates: %v", err)
	}

	var got []*loomcyclepb.RunStateEvent
	for {
		evt, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		got = append(got, evt)
	}
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2", len(got))
	}
	if got[0].GetRunId() != "r1" || got[1].GetStatus() != "completed" {
		t.Errorf("events = %+v", got)
	}
	if mc.lastStreamReq.UserID != "user-a" || len(mc.lastStreamReq.Statuses) != 2 {
		t.Errorf("connector req = %+v", mc.lastStreamReq)
	}
}

func TestGrpcStreamUserRunStates_RejectsMissingUserID(t *testing.T) {
	client, cleanup := startTestServerWithConnector(t, &n8nMock{})
	defer cleanup()

	stream, err := client.StreamUserRunStates(context.Background(), &loomcyclepb.StreamUserRunStatesRequest{})
	if err != nil {
		t.Fatalf("StreamUserRunStates(no user_id): %v", err)
	}
	_, err = stream.Recv()
	if err == nil {
		t.Fatal("expected error for empty user_id")
	}
}

// TestGrpcStreamUserRunStates_ForwardsTheLineageFilters pins the half of the
// contract the CLIENT controls: walk_id and parent_run_id must reach the
// connector.
//
// It is the wiring that goes wrong silently. An unforwarded filter does not
// error — the stream simply carries every walk's runs, which looks exactly
// like a walk that spawned a lot of agents. So the assertion is on what the
// connector RECEIVED, not on what came back.
func TestGrpcStreamUserRunStates_ForwardsTheLineageFilters(t *testing.T) {
	mc := &n8nMock{}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	stream, err := client.StreamUserRunStates(context.Background(), &loomcyclepb.StreamUserRunStatesRequest{
		UserId:      "user-a",
		WalkId:      "run_walk_123",
		ParentRunId: "r_parent_1",
	})
	if err != nil {
		t.Fatalf("StreamUserRunStates: %v", err)
	}
	for {
		if _, err := stream.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("Recv: %v", err)
		}
	}
	if got := mc.lastStreamReq; got.WalkID != "run_walk_123" || got.ParentRunID != "r_parent_1" {
		t.Errorf("connector received walk %q, parent %q; want run_walk_123, r_parent_1", got.WalkID, got.ParentRunID)
	}
}

// TestGrpcStreamUserRunStates_CarriesTheParentContext pins the half the SERVER
// controls: the lineage the filter matches on has to reach the caller too.
//
// walk_id says a run is INSIDE a walk. wave_id and wave_index say where — a
// fan-out of N dispatched from one channel read shares a wave_id and differs
// only by index — so a client that can filter but cannot read these can list a
// walk's agents and not draw it.
//
// wave_index 0 is a REAL first position. proto3 cannot distinguish 0 from
// unset on a scalar, which is why parent_context is a MESSAGE: absence is
// carried by the message, not by its fields.
func TestGrpcStreamUserRunStates_CarriesTheParentContext(t *testing.T) {
	mc := &n8nMock{
		streamEvents: []connector.RunStateEvent{
			{
				RunID: "r0", AgentID: "ag0", Agent: "researcher", UserID: "user-a",
				Status: "running", TS: "2026-09-12T00:00:00Z",
				ParentContext: &store.ParentContext{
					RootAgentRunID: "root-1",
					FunctionKey:    "triage",
					WalkID:         "run_walk_123",
					WaveID:         "wave_1",
					WaveIndex:      0,
					State:          "review",
					StateVisit:     3,
				},
			},
			// A run with no lineage at all — the message must be absent, not an
			// empty one a caller would read as "walk_id is blank".
			{
				RunID: "r1", AgentID: "ag1", Agent: "solo", UserID: "user-a",
				Status: "completed", TS: "2026-09-12T00:00:01Z",
			},
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	stream, err := client.StreamUserRunStates(context.Background(), &loomcyclepb.StreamUserRunStatesRequest{
		UserId: "user-a",
	})
	if err != nil {
		t.Fatalf("StreamUserRunStates: %v", err)
	}
	var got []*loomcyclepb.RunStateEvent
	for {
		evt, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("Recv: %v", err)
		}
		got = append(got, evt)
	}
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2", len(got))
	}

	pc := got[0].GetParentContext()
	if pc == nil {
		t.Fatalf("parent_context was dropped — a gRPC subscriber cannot place the run in its walk")
	}
	if pc.GetWalkId() != "run_walk_123" || pc.GetWaveId() != "wave_1" {
		t.Errorf("walk/wave = %q/%q, want run_walk_123/wave_1", pc.GetWalkId(), pc.GetWaveId())
	}
	if pc.GetWaveIndex() != 0 {
		t.Errorf("wave_index = %d, want 0", pc.GetWaveIndex())
	}
	if pc.GetState() != "review" || pc.GetStateVisit() != 3 {
		t.Errorf("state/state_visit = %q/%d, want review/3", pc.GetState(), pc.GetStateVisit())
	}
	if pc.GetRootAgentRunId() != "root-1" || pc.GetFunctionKey() != "triage" {
		t.Errorf("the pre-existing lineage fields did not survive: %+v", pc)
	}

	if got[1].GetParentContext() != nil {
		t.Errorf("a run with no lineage got an EMPTY parent_context; absence must stay "+
			"distinguishable from a blank walk_id: %+v", got[1].GetParentContext())
	}
}

// Every field of the connector event reaches the proto message under the same
// name. Filled by reflection so a field added to the connector event is
// exercised here without anyone listing it; one the mapping forgets arrives
// empty and fails. The hold fields are the reason it exists: a gRPC subscriber
// that cannot read awaited_state sees a held run as two identical "running"
// events.
func TestGrpcStreamUserRunStates_CarriesEveryConnectorField(t *testing.T) {
	var in connector.RunStateEvent
	rv := reflect.ValueOf(&in).Elem()
	for i := 0; i < rv.NumField(); i++ {
		switch v := rv.Field(i).Addr().Interface().(type) {
		case *string:
			*v = "v_" + rv.Type().Field(i).Name
		case **store.ParentContext:
			*v = &store.ParentContext{WalkID: "r_walk"}
		case **awaited.PersonNeeded:
			*v = &awaited.PersonNeeded{Count: 1}
		default:
			t.Fatalf("field %s is a %s this test does not know how to fill", rv.Type().Field(i).Name, rv.Field(i).Type())
		}
	}
	client, cleanup := startTestServerWithConnector(t, &n8nMock{streamEvents: []connector.RunStateEvent{in}})
	defer cleanup()
	stream, err := client.StreamUserRunStates(context.Background(), &loomcyclepb.StreamUserRunStatesRequest{UserId: "u1"})
	if err != nil {
		t.Fatalf("StreamUserRunStates: %v", err)
	}
	got, err := stream.Recv()
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	msg := got.ProtoReflect()
	fields := msg.Descriptor().Fields()
	for i := 0; i < rv.NumField(); i++ {
		name, _, _ := strings.Cut(rv.Type().Field(i).Tag.Get("json"), ",")
		fd := fields.ByName(protoreflect.Name(name))
		if fd == nil {
			t.Errorf("proto RunStateEvent has no %q", name)
			continue
		}
		if s, ok := rv.Field(i).Interface().(string); ok {
			if g := msg.Get(fd).String(); g != s {
				t.Errorf("%s = %q, want %q", name, g, s)
			}
		} else if !msg.Has(fd) {
			t.Errorf("%s was dropped", name)
		}
	}
}
