package http

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A runtime ChannelDef under "_ws/" or starting "@" would be a declaration,
// from outside a workspace, of a name inside it (RFC HL §2). The grammar
// refuses both spellings too; the refusal asserted is the reservation, so a
// widened grammar cannot quietly let them through.
func TestCreateChannel_RefusesReservedWorkspaceNames(t *testing.T) {
	srv, _, cleanup := systemChannelFixture(t)
	defer cleanup()
	for _, name := range []string{"_ws/ws_1/progress", "@sim/progress", "@sim"} {
		_, err := srv.CreateChannel(context.Background(), connector.ChannelCreateRequest{Name: name, Scope: "tenant"})
		if err == nil || !strings.Contains(err.Error(), "reserved for a workspace's own channels") {
			t.Errorf("%q: want the workspace reservation, got %v", name, err)
		}
	}
}

// The write-def resolver (plan B2): a well-formed workspace channel is
// written under the zero definition (no hold, no hooks: its bounds are the
// declaration's, checked before the write); a name under "_ws/" that names
// no workspace's channel is refused, as is an "@" reference, which must be
// resolved before it reaches the writer.
func TestChannelWriteDef_AnswersAWorkspaceChannelAndRefusesAMalformedOne(t *testing.T) {
	srv, _, cleanup := channelHoldFixture(t)
	defer cleanup()
	ctx := context.Background()
	for _, ch := range []string{"_ws/ws_1/progress", "_ws/ws_1/_runtime"} {
		def, err := srv.ChannelWriteDef(ctx, "acme", ch)
		if err != nil || def != (channels.WriteDef{}) {
			t.Errorf("%q: def %+v, err %v; want the zero definition", ch, def, err)
		}
	}
	for _, ch := range []string{"_ws/ws_1", "_ws/ws_1/", "_ws//progress", "_ws/ws_1/a/b", "_ws/ws_1/_other", "_ws/ws_1/Progress", "@sim/progress", "@x"} {
		if _, err := srv.ChannelWriteDef(ctx, "acme", ch); err == nil {
			t.Errorf("%q: resolved, want a refusal", ch)
		}
	}
}

// A workspace's own channel has messages and no declaration in any channel
// definition, by design: the list shows it to nobody as an orphan, admin
// included. (RFC HL P2 PR 9 lists it under its workspace.)
func TestListChannels_HidesAWorkspacesOwnChannels(t *testing.T) {
	h := newChannelHarness(t, nil)
	stored := "_ws/ws_abc/progress"
	if _, err := h.pub.Write(context.Background(), channels.WriteRequest{
		Channel: stored, TenantID: "acme", Scope: store.MemoryScopeTenant, Payload: json.RawMessage(`{"pct":40}`),
	}); err != nil {
		t.Fatalf("write %s: %v", stored, err)
	}
	if got := h.stored(stored, store.MemoryScopeTenant, ""); len(got) != 1 {
		t.Fatalf("fixture: %d messages on %s, want 1", len(got), stored)
	}
	admin := auth.WithPrincipal(context.Background(), auth.Principal{Subject: "root", Scopes: []string{auth.ScopeAdmin}})
	for who, ctx := range map[string]context.Context{"tenant": acmeUser("alice")(context.Background()), "admin": admin} {
		resp, err := h.srv.ListChannels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range resp.Channels {
			if strings.HasPrefix(c.Name, "_ws/") {
				t.Errorf("%s: the list shows %q (source %s)", who, c.Name, c.Source)
			}
		}
	}
}
