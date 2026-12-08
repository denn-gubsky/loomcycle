package inbox_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/dynvol"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox/inboxtest"
)

// A top-level interactive run keeps its files in the chat's inbox, outside
// its run tree, so removing the run's tree (what its end does) leaves them,
// and the next run of the chat attaches the same inbox before it keeps
// anything: the earlier ref still opens.
func TestSessionInbox_FilesOutliveTheRunAndTheNextRunOfTheChatAttachesThem(t *testing.T) {
	dynRoot := t.TempDir()
	svc := inbox.Service{DynamicRoot: dynRoot}
	first := inboxtest.NewSession(t, "run-1", "sess-1", false, svc)
	kept := inbox.Capture(first.Ctx, inbox.Item{Name: "passport.pdf", Origin: "client"}, pdf)
	if !kept.Kept {
		t.Fatalf("not kept: %s", kept.Stub)
	}
	ref, _ := first.Set.Get(inbox.Name)
	if want := dynvol.DerivedSessionInboxPath(dynRoot, "sess-1", inbox.Name); ref.Root != want {
		t.Fatalf("inbox at %q, want the session's %q", ref.Root, want)
	}
	if _, err := os.Stat(dynvol.EphemeralRunDir(dynRoot, "run-1")); !os.IsNotExist(err) {
		t.Fatalf("the run's own tree was made (%v): the chat's files would go with it", err)
	}
	// The run's end removes its tree, as purgeEphemeralVolumesForRun does.
	if err := os.RemoveAll(dynvol.EphemeralRunDir(dynRoot, "run-1")); err != nil {
		t.Fatal(err)
	}

	next := inboxtest.NewSession(t, "run-2", "sess-1", false, svc)
	if err := inbox.AttachExisting(next.Ctx); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if !next.Set.Has(inbox.Name) {
		t.Fatal("the continued run did not attach the chat's inbox")
	}
	if got := readKept(t, next, kept.Record); !bytes.Equal(got, pdf) {
		t.Fatal("the continued run read other bytes")
	}
	// Recorded for its own tree too, so the tree's mode check and lookups
	// find it as they find any inbox.
	if len(next.Store.Ephemeral) != 1 || next.Store.Ephemeral[0].RootRunID != "run-2" {
		t.Errorf("rows = %+v", next.Store.Ephemeral)
	}
}

// A one-shot run's inbox is still its tree's, as before.
func TestSessionInbox_OneShotRunKeepsItsTreeInbox(t *testing.T) {
	dynRoot := t.TempDir()
	r := inboxtest.New(t, "run-1", inbox.Service{DynamicRoot: dynRoot})
	if !inbox.Capture(r.Ctx, inbox.Item{Name: "a.pdf", Origin: "o"}, pdf).Kept {
		t.Fatal("not kept")
	}
	ref, _ := r.Set.Get(inbox.Name)
	if want := dynvol.DerivedEphemeralPath(dynRoot, "run-1", inbox.Name); ref.Root != want {
		t.Fatalf("inbox at %q, want the tree's %q", ref.Root, want)
	}
	if _, err := os.Stat(dynvol.SessionsDir(dynRoot)); !os.IsNotExist(err) {
		t.Fatalf("a one-shot run made a session inbox (%v)", err)
	}
}

// With no inbox of the chat here, attaching is a no-op: nothing is made
// until the run keeps a file.
func TestSessionInbox_AttachWithNothingKeptMakesNothing(t *testing.T) {
	dynRoot := t.TempDir()
	r := inboxtest.NewSession(t, "run-1", "sess-1", false, inbox.Service{DynamicRoot: dynRoot})
	if err := inbox.AttachExisting(r.Ctx); err != nil {
		t.Fatal(err)
	}
	if r.Set.Has(inbox.Name) || len(r.Store.Ephemeral) != 0 {
		t.Fatalf("attach made an inbox: set=%v rows=%+v", r.Set.Has(inbox.Name), r.Store.Ephemeral)
	}
	if _, err := os.Stat(dynvol.SessionDir(dynRoot, "sess-1")); !os.IsNotExist(err) {
		t.Fatalf("attach made the session folder (%v)", err)
	}
}

// The quota is the chat's: a continued run counts what the inbox already
// holds.
func TestSessionInbox_QuotaCountsWhatEarlierRunsOfTheChatKept(t *testing.T) {
	dynRoot := t.TempDir()
	svc := inbox.Service{DynamicRoot: dynRoot, MaxTreeBytes: int64(len(pdf)) + 100}
	first := inboxtest.NewSession(t, "run-1", "sess-1", false, svc)
	if !inbox.Capture(first.Ctx, inbox.Item{Name: "a.pdf", Origin: "o"}, pdf).Kept {
		t.Fatal("first not kept")
	}
	next := inboxtest.NewSession(t, "run-2", "sess-1", false, svc)
	if err := inbox.AttachExisting(next.Ctx); err != nil {
		t.Fatal(err)
	}
	if res := inbox.Capture(next.Ctx, inbox.Item{Name: "b.pdf", Origin: "o"}, pdf); res.Kept || res.Refusal != inbox.RefusedInboxFull {
		t.Fatalf("second file kept=%v refusal=%q, want inbox_full", res.Kept, res.Refusal)
	}
}

// ReceivedElsewhere is the session tree's, and only when it was told so.
func TestSessionInbox_ReceivedElsewhereIsASessionTreesOnly(t *testing.T) {
	svc := inbox.Service{DynamicRoot: t.TempDir()}
	if inbox.ReceivedElsewhere(inboxtest.New(t, "r", svc).Ctx) {
		t.Error("a tree inbox reads as received elsewhere")
	}
	if inbox.ReceivedElsewhere(inboxtest.NewSession(t, "r", "s", false, svc).Ctx) {
		t.Error("a session inbox not marked reads as received elsewhere")
	}
	if !inbox.ReceivedElsewhere(inboxtest.NewSession(t, "r", "s", true, svc).Ctx) {
		t.Error("a marked session inbox does not read as received elsewhere")
	}
}

// A session id that is not one path segment is never provisioned.
func TestSessionInbox_BadSessionIDKeepsNothing(t *testing.T) {
	dynRoot := t.TempDir()
	r := inboxtest.NewSession(t, "run-1", "../x", false, inbox.Service{DynamicRoot: dynRoot})
	if res := inbox.Capture(r.Ctx, inbox.Item{Name: "a.pdf", Origin: "o"}, pdf); res.Kept {
		t.Fatal("kept under a bad session id")
	}
	if _, err := os.Stat(filepath.Join(dynRoot, dynvol.EphemeralSegment, "x")); !os.IsNotExist(err) {
		t.Fatalf("a folder was made outside the sessions folder (%v)", err)
	}
}
