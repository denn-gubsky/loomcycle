package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HL P2, PR 1: a workspace's channel declaration on its row.

func sampleWorkspaceChannels() *store.WorkspaceChannels {
	return &store.WorkspaceChannels{
		"progress": {From: store.WorkspaceChannelFromApp, MaxMessages: 1, TTLSeconds: 3600, MaxPerMinute: 60, MaxBytes: 4096},
		"done": {From: store.WorkspaceChannelFromApp, Wake: true, MaxMessages: 16, MaxBytes: 1024,
			Schema: json.RawMessage(`{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"}}}`)},
		"control": {From: store.WorkspaceChannelFromAgent, Listen: boolPtr(false), MaxMessages: 8},
	}
}

// workspaceChannelsOnEveryRead returns the row's declaration as get, get by
// name and list by owner run read it.
func workspaceChannelsOnEveryRead(t *testing.T, s store.Store, row store.WorkspaceRow) map[string]*store.WorkspaceChannels {
	t.Helper()
	ctx := context.Background()
	byID, err := s.WorkspaceGet(ctx, row.TenantID, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	byName, err := s.WorkspaceGetByName(ctx, row.TenantID, row.OwnerRunID, row.Name)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := s.WorkspaceListByOwnerRun(ctx, row.TenantID, row.OwnerRunID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*store.WorkspaceChannels{"get": byID.Channels, "get by name": byName.Channels}
	found := false
	for _, l := range listed {
		if l.ID == row.ID {
			out["list by owner run"], found = l.Channels, true
		}
	}
	if !found {
		t.Fatalf("list by owner run misses %s", row.ID)
	}
	return out
}

// testWorkspaceChannelsRoundTripAndNilStaysNil: a declaration written on
// create reads back equal on every read, a row with none reads back nil (not
// an empty declaration), and an empty declaration is stored as none.
func testWorkspaceChannelsRoundTripAndNilStaysNil(t *testing.T, s store.Store) {
	want := sampleWorkspaceChannels()
	for i, c := range []struct {
		in, want *store.WorkspaceChannels
	}{{nil, nil}, {&store.WorkspaceChannels{}, nil}, {want, want}} {
		row := mkWorkspace(fmt.Sprintf("ws_c%d", i), "acme", "run-1", fmt.Sprintf("work%d", i), "w1")
		row.Channels = c.in
		got := createWorkspace(t, s, row)
		reads := workspaceChannelsOnEveryRead(t, s, row)
		reads["create"] = got.Channels
		for read, have := range reads {
			if (have == nil) != (c.want == nil) || (have != nil && !reflect.DeepEqual(*have, *c.want)) {
				t.Errorf("case %d, %s: channels %#v, want %#v", i, read, have, c.want)
			}
		}
	}
	// The schema reads back as compact JSON (written compact here, so equal
	// to what was given), and listen:false is kept apart from the default.
	r, err := s.WorkspaceGet(context.Background(), "acme", "ws_c2")
	if err != nil || r.Channels == nil {
		t.Fatalf("get: %+v, %v", r.Channels, err)
	}
	if got := (*r.Channels)["control"].Listen; got == nil || *got {
		t.Errorf("control listen = %v, want false", got)
	}
	if got := (*r.Channels)["progress"].Listen; got != nil {
		t.Errorf("progress listen = %v, want unset", *got)
	}
	if got := string((*r.Channels)["done"].Schema); got != `{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"}}}` {
		t.Errorf("done schema = %s", got)
	}
}

// testWorkspaceSetChannelsIsACompareAndSet: a set from what the caller read
// wins; a set from a stale read loses and changes nothing; a set back to none
// reads nil; another tenant's row and a missing one are never set.
func testWorkspaceSetChannelsIsACompareAndSet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := createWorkspace(t, s, mkWorkspace("ws_cas", "acme", "run-1", "work", "w1"))
	if row.Channels != nil {
		t.Fatalf("a new row has channels %#v", row.Channels)
	}
	one := sampleWorkspaceChannels()
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", row.ID, nil, one); err != nil || !ok {
		t.Fatalf("set from none = %v, %v", ok, err)
	}
	got, err := s.WorkspaceGet(ctx, "acme", row.ID)
	if err != nil || got.Channels == nil || !reflect.DeepEqual(*got.Channels, *one) {
		t.Fatalf("read back %#v, %v; want %#v", got.Channels, err, one)
	}
	if !got.UpdatedAt.After(row.UpdatedAt) && !got.UpdatedAt.Equal(row.UpdatedAt) {
		t.Errorf("updated_at went back: %v before %v", got.UpdatedAt, row.UpdatedAt)
	}

	// A writer that read none before the first set loses: the row has moved.
	two := &store.WorkspaceChannels{"done": {From: store.WorkspaceChannelFromApp, Wake: true}}
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", row.ID, nil, two); err != nil || ok {
		t.Fatalf("a set from a stale none = %v, %v; want false", ok, err)
	}
	// A writer that read a different declaration loses too.
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", row.ID, two, nil); err != nil || ok {
		t.Fatalf("a set from a stale declaration = %v, %v; want false", ok, err)
	}
	if after, _ := s.WorkspaceGet(ctx, "acme", row.ID); after.Channels == nil || !reflect.DeepEqual(*after.Channels, *one) {
		t.Fatalf("a lost set changed the row: %#v", after.Channels)
	}

	// The declaration as read back is what the next set names.
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", row.ID, got.Channels, two); err != nil || !ok {
		t.Fatalf("set from the read = %v, %v", ok, err)
	}
	// Back to none, from the read: nil, and an empty declaration is none.
	cur, _ := s.WorkspaceGet(ctx, "acme", row.ID)
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", row.ID, cur.Channels, &store.WorkspaceChannels{}); err != nil || !ok {
		t.Fatalf("set to empty = %v, %v", ok, err)
	}
	for read, have := range workspaceChannelsOnEveryRead(t, s, row) {
		if have != nil {
			t.Errorf("%s after clearing: %#v, want nil", read, have)
		}
	}
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", row.ID, &store.WorkspaceChannels{}, one); err != nil || !ok {
		t.Fatalf("set from an empty declaration (none) = %v, %v; want true", ok, err)
	}

	// A schema that is not JSON is refused, never stored as none.
	bad := &store.WorkspaceChannels{"done": {From: store.WorkspaceChannelFromApp, Schema: json.RawMessage(`{"type":`)}}
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", row.ID, one, bad); err == nil || ok {
		t.Fatalf("a set to an undecodable schema = %v, %v; want an error", ok, err)
	}
	if after, _ := s.WorkspaceGet(ctx, "acme", row.ID); after.Channels == nil || !reflect.DeepEqual(*after.Channels, *one) {
		t.Fatalf("a refused set changed the row: %#v", after.Channels)
	}
	badRow := mkWorkspace("ws_badschema", "acme", "run-1", "bad", "w1")
	badRow.Channels = bad
	if _, err := s.WorkspaceCreate(ctx, badRow); err == nil {
		t.Fatal("a create with an undecodable schema was accepted")
	}

	if ok, err := s.WorkspaceSetChannels(ctx, "other", row.ID, one, nil); err != nil || ok {
		t.Fatalf("another tenant set it: %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", "ws_nope", nil, one); err != nil || ok {
		t.Fatalf("a missing row: %v, %v", ok, err)
	}
}

// RunWorkspaceChannelsStoredNone: a channels value that reads back as none —
// "{}", "null", "[]", "" or text that does not decode, written behind the
// store's back (an older or hand-edited row) — never makes the row refuse
// a set from none for ever: the compare-and-set from nil wins over it, as it
// does over NULL. A stored value that does decode is a declaration, and a
// set from none still loses to it. writeRaw sets the row's channels column
// to value as is, bypassing the store's encoding.
func RunWorkspaceChannelsStoredNone(t *testing.T, s store.Store, writeRaw func(t *testing.T, tenantID, id, value string)) {
	t.Helper()
	ctx := context.Background()
	decl := &store.WorkspaceChannels{"done": {From: store.WorkspaceChannelFromApp, Wake: true}}
	for i, raw := range []string{"{}", "null", "[]", "", "not json", `{"done":`} {
		row := createWorkspace(t, s, mkWorkspace(fmt.Sprintf("ws_raw%d", i), "acme", "run-1", fmt.Sprintf("raw%d", i), "w1"))
		writeRaw(t, "acme", row.ID, raw)
		got, err := s.WorkspaceGet(ctx, "acme", row.ID)
		if err != nil || got.Channels != nil {
			t.Fatalf("stored %q reads %#v, %v; want none", raw, got.Channels, err)
		}
		if listed := declaringIDs(t, s); listed[row.ID] {
			t.Errorf("stored %q is listed as declaring channels", raw)
		}
		if ok, err := s.WorkspaceSetChannels(ctx, "acme", row.ID, got.Channels, decl); err != nil || !ok {
			t.Errorf("a set from none over stored %q = %v, %v; want true", raw, ok, err)
			continue
		}
		if after, err := s.WorkspaceGet(ctx, "acme", row.ID); err != nil || after.Channels == nil || !reflect.DeepEqual(*after.Channels, *decl) {
			t.Errorf("after the set over stored %q: %#v, %v", raw, after.Channels, err)
		}
	}
	row := createWorkspace(t, s, mkWorkspace("ws_rawdecl", "acme", "run-1", "rawdecl", "w1"))
	writeRaw(t, "acme", row.ID, `{"progress":{"from":"app"}}`)
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", row.ID, nil, decl); err != nil || ok {
		t.Errorf("a set from none over a stored declaration = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", "ws_nope", nil, decl); err != nil || ok {
		t.Errorf("a set from none on a missing row = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceSetChannels(ctx, "other", row.ID, nil, decl); err != nil || ok {
		t.Errorf("another tenant's set from none = %v, %v; want false", ok, err)
	}
}

// declaringIDs is the set of ids WorkspaceListDeclaringChannels returns.
func declaringIDs(t *testing.T, s store.Store) map[string]bool {
	t.Helper()
	rows, err := s.WorkspaceListDeclaringChannels(context.Background())
	if err != nil {
		t.Fatalf("list declaring channels: %v", err)
	}
	out := map[string]bool{}
	for _, r := range rows {
		if r.Channels == nil {
			t.Errorf("%s is listed with no declaration", r.ID)
		}
		out[r.ID] = true
	}
	return out
}

// testWorkspaceListDeclaringChannelsTakesEveryTenantAndState: the rows that
// declare channels are listed whatever their tenant and state, with their
// declaration; a row that never declared, or whose declaration was cleared,
// is not.
func testWorkspaceListDeclaringChannelsTakesEveryTenantAndState(t *testing.T, s store.Store) {
	ctx := context.Background()
	decl := sampleWorkspaceChannels()
	a := mkWorkspace("ws_d1", "acme", "run-1", "sim", "w1")
	a.Channels = decl
	createWorkspace(t, s, a)
	b := mkWorkspace("ws_d2", "other", "run-2", "sim", "w1")
	b.Channels = decl
	createWorkspace(t, s, b)
	createWorkspace(t, s, mkWorkspace("ws_d3", "acme", "run-1", "plain", "w1"))
	c := mkWorkspace("ws_d4", "acme", "run-1", "cleared", "w1")
	c.Channels = decl
	createWorkspace(t, s, c)
	if ok, err := s.WorkspaceSetChannels(ctx, "acme", "ws_d4", decl, nil); err != nil || !ok {
		t.Fatalf("clear ws_d4: %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceSetState(ctx, "other", "ws_d2", store.WorkspaceOpening, store.WorkspaceLost); err != nil || !ok {
		t.Fatalf("mark ws_d2 lost: %v, %v", ok, err)
	}

	rows, err := s.WorkspaceListDeclaringChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.TenantID+"/"+r.ID)
		if r.Channels == nil || !reflect.DeepEqual(*r.Channels, *decl) {
			t.Errorf("%s channels = %#v, want %#v", r.ID, r.Channels, decl)
		}
	}
	if want := []string{"acme/ws_d1", "other/ws_d2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("listed %v, want %v", got, want)
	}
	if len(rows) == 2 && rows[1].State != store.WorkspaceLost {
		t.Errorf("ws_d2 state = %s, want lost", rows[1].State)
	}
}
