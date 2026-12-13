package http

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// storedPublisher is who the newest message on a channel is recorded as.
func storedPublisher(t *testing.T, srv *Server, tenant, channel string, scope store.MemoryScope, scopeID string) string {
	t.Helper()
	msgs, err := srv.store.ChannelPeek(context.Background(), tenant, channel, scope, scopeID, "", 100)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("peek %s: %d messages, %v", channel, len(msgs), err)
	}
	return msgs[len(msgs)-1].PublishedByUserID
}

// H-N2: an external publish is recorded under the caller who made it, not
// under the user it is addressed to (a listening run's trusted line names the
// publisher as recorded) nor as the operator. The addressed scope stays the
// scope.
func TestPublishChannel_RecordsTheCallerNotTheAddressedUser(t *testing.T) {
	srv, cleanup := channelFanFixture(t)
	defer cleanup()
	op := tenantOperatorCtx("acme")
	if _, err := srv.CreateChannel(op, connector.ChannelCreateRequest{Name: "inbox", Scope: "user"}); err != nil {
		t.Fatal(err)
	}
	bob := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeTenant}})
	if _, err := srv.PublishChannel(bob, connector.ChannelPublishRequest{Channel: "inbox", Scope: "user", ScopeID: "alice", Payload: json.RawMessage(`{"n":1}`)}); err != nil {
		t.Fatal(err)
	}
	if got := storedPublisher(t, srv, "acme", "inbox", store.MemoryScopeUser, "alice"); got != "bob" {
		t.Errorf("a publish by bob to alice's channel is recorded as %q, want bob", got)
	}
	if _, err := srv.BroadcastChannels(bob, connector.ChannelBroadcastRequest{Channels: []string{"inbox"}, Scope: "user", ScopeID: "alice", Payload: json.RawMessage(`{"n":2}`)}); err != nil {
		t.Fatal(err)
	}
	if got := storedPublisher(t, srv, "acme", "inbox", store.MemoryScopeUser, "alice"); got != "bob" {
		t.Errorf("a broadcast by bob to alice's channel is recorded as %q, want bob", got)
	}
}

// The legacy token is the operator (_admin), and so is no sign-in at all,
// recorded apart as _operator.
func TestPublishChannel_LegacyAndOpenModeAreTheOperator(t *testing.T) {
	srv, cleanup := channelFanFixture(t)
	defer cleanup()
	legacy := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "default", Subject: "admin", Legacy: true, Scopes: []string{auth.ScopeAdmin}})
	if _, err := srv.PublishChannel(legacy, connector.ChannelPublishRequest{Channel: "c1", Scope: "global", Payload: json.RawMessage(`{"n":1}`)}); err != nil {
		t.Fatal(err)
	}
	if got := storedPublisher(t, srv, "", "c1", store.MemoryScopeGlobal, ""); got != "_admin" {
		t.Errorf("a legacy-token publish is recorded as %q, want _admin", got)
	}
	open := authz.WithMode(context.Background(), authz.ModeCompat)
	if _, err := srv.PublishChannel(open, connector.ChannelPublishRequest{Channel: "c2", Scope: "global", Payload: json.RawMessage(`{"n":1}`)}); err != nil {
		t.Fatal(err)
	}
	if got := storedPublisher(t, srv, "", "c2", store.MemoryScopeGlobal, ""); got != "_operator" {
		t.Errorf("an open-mode publish is recorded as %q, want _operator", got)
	}
}
