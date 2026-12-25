package mcp

import (
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// The call ends at max_events, says that events were lost, and leaves who may
// see what to the connector.
func TestServer_StreamWalks_CollectsEventsAndSaysThatSomeWereLost(t *testing.T) {
	mc := &mockConnector{walkFrames: []connector.WalkStreamFrame{{Open: true}, {Lost: 3},
		{Event: &connector.RunStateEvent{RunID: "r1", Status: "running"}}, {Event: &connector.RunStateEvent{RunID: "r2", Status: "running"}}}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"stream_walks","arguments":{"labels":{"project":"p1"},"team":"dev","walks_only":true,"max_events":1,"timeout_ms":500}}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses", len(resps))
	}
	if got := mc.lastWalkStreamReq; got.Labels["project"] != "p1" || got.Team != "dev" || !got.WalksOnly {
		t.Errorf("the connector received %+v", got)
	}
	body := string(resps[0].Result)
	if !strings.Contains(body, "r1") || strings.Contains(body, "r2") || !strings.Contains(body, `gap\":true`) {
		t.Errorf("result = %s, want the first event alone and gap", body)
	}
}

// A tool that waits for events takes a slot, or a burst of calls holds any
// number of subscriptions and goroutines open.
func TestStreamTools_EveryOneTakesASlot(t *testing.T) {
	n := 0
	for _, d := range toolDescriptors() {
		if strings.HasPrefix(d.Name, "stream_") {
			n++
			if !isLongRunningTool(d.Name) {
				t.Errorf("%s is not in longRunningTools", d.Name)
			}
		}
	}
	if n < 2 {
		t.Fatalf("found %d stream tools, want both", n)
	}
}

// Whatever the caller asks for, one call returns a bounded number of events.
func TestServer_StreamWalks_BoundsWhatOneCallCollects(t *testing.T) {
	mc := &mockConnector{}
	for range streamWalksMaxEvents + 5 {
		mc.walkFrames = append(mc.walkFrames, connector.WalkStreamFrame{Event: &connector.RunStateEvent{RunID: "r"}})
	}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"stream_walks","arguments":{"max_events":1000000,"timeout_ms":999999999}}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 || !strings.Contains(string(resps[0].Result), `count\":1000`) {
		t.Errorf("got %d responses; want one with 1000 events", len(resps))
	}
}
