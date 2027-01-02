package http

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/dynvol"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// chatRun creates a top-level run of user in tenant in session sid (a new
// session when sid is ""). It returns the run's and the
// session's ids.
func (f *fileTwinFixture) chatRun(t *testing.T, tenant, user, sid string, interactive bool) (string, string) {
	t.Helper()
	ctx := context.Background()
	if sid == "" {
		sess, err := f.st.CreateSession(ctx, tenant, "agent", user)
		if err != nil {
			t.Fatal(err)
		}
		sid = sess.ID
	}
	r, err := f.st.CreateRun(ctx, sid, store.RunIdentity{TenantID: tenant, UserID: user, Interactive: interactive})
	if err != nil {
		t.Fatal(err)
	}
	return r.ID, sid
}

// liveChat registers the tree rooted at runID in this process with the inbox
// admission gives it (the chat's when session is set), attaches what the chat
// already keeps here, and returns the run's context.
func (f *fileTwinFixture) liveChat(t *testing.T, runID, tenant, session string) context.Context {
	t.Helper()
	set, _ := f.srv.treeSets.acquire(runID)
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{RootRunID: runID, TenantID: tenant})
	ctx = tools.WithRunID(ctx, runID)
	ctx = tools.WithEphemeralVolumes(ctx, set)
	ctx = inbox.With(ctx, f.srv.inboxService(), f.srv.treeInbox(ctx, runID, session))
	ctx = f.srv.withEphemeralRecord(ctx, runID)
	if err := inbox.AttachExisting(ctx); err != nil {
		t.Fatalf("attach: %v", err)
	}
	return ctx
}

// endRun finishes the run and does what a top-level run's end does to its
// tree.
func (f *fileTwinFixture) endRun(t *testing.T, runID string) {
	t.Helper()
	if err := f.st.FinishRun(context.Background(), runID, store.RunCompleted, loop.StopReasonIdleTimeout, store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	f.srv.purgeEphemeralVolumesForRun(runID)
}

func keep(t *testing.T, ctx context.Context, name string, data []byte) inbox.Record {
	t.Helper()
	res := inbox.Capture(ctx, inbox.Item{Name: name, Origin: "client"}, data)
	if !res.Kept {
		t.Fatalf("capture: %s", res.Stub)
	}
	return res.Record
}

var chatPDF = []byte("%PDF-1.7\nthe passport")

// replicaStampStore reads each run of a session back with the replica the
// test says served it. SQLite keeps no replica_id (several replicas need
// Postgres, which stores it), so the test stamps it here.
type replicaStampStore struct {
	store.Store
	replicas map[string]string
}

func (s *replicaStampStore) RunsForSession(ctx context.Context, sessionID string) ([]store.Run, error) {
	runs, err := s.Store.RunsForSession(ctx, sessionID)
	for i := range runs {
		runs[i].ReplicaID = s.replicas[runs[i].ID]
	}
	return runs, err
}

// The whole path, through admission: an interactive run's file is put into
// its inbox, the run ends on its idle timeout, and the file is still there.
// The run that continues the chat attaches the same inbox before it keeps
// anything, and the inbox route serves the file for either run.
func TestSessionInbox_AChatsFileSurvivesTheIdleEndAndTheNextRunOfTheChatHasIt(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		g := newGoldenServer(t, goldenOpts{})
		dynRoot, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg := g.srv.cfg()
		cfg.Volumes = map[string]config.Volume{"pool": {Path: dynRoot, Mode: "rw", DynamicRoot: true}}
		cfg.Env.InteractiveIdleTimeout = time.Second

		r := g.post("/v1/runs", goldenRunBody("term", "first turn", `"interactive":true`))
		_, runID, sid := r.ids(t)
		r.until(t, "awaiting_input", 1)
		put, err := g.srv.PutInboxFile(context.Background(), connector.InboxPutRequest{
			RunID: runID, Name: "passport.pdf", MediaType: "application/pdf", Body: bytes.NewReader(chatPDF), Size: int64(len(chatPDF)),
		})
		if err != nil {
			t.Fatalf("put: %v", err)
		}
		r.until(t, "done", 1)
		r.drain(t)
		if run := waitRunStatus(t, g.st, runID, store.RunCompleted); run.StopReason != loop.StopReasonIdleTimeout {
			t.Fatalf("stop reason %q, want the idle end", run.StopReason)
		}
		// The end's purge drops the tree's set last; once it is gone the end has
		// done everything it does to the tree.
		deadline := time.Now().Add(3 * time.Second)
		for _, _, live := g.srv.treeSets.live(runID); live; _, _, live = g.srv.treeSets.live(runID) {
			if time.Now().After(deadline) {
				t.Fatal("the ended run's tree was never let go")
			}
			time.Sleep(10 * time.Millisecond)
		}
		rel := strings.TrimPrefix(put.Ref, "volume:inbox:")
		onDisk := filepath.Join(inbox.Path(dynRoot, runID, sid), filepath.FromSlash(rel))
		if got, err := os.ReadFile(onDisk); err != nil || !bytes.Equal(got, chatPDF) {
			t.Fatalf("the chat's file after the idle end: %v (%q)", err, got)
		}

		next := g.post("/v1/sessions/"+sid+"/messages", goldenMsgBody("what was in that file?", `"interactive":true`))
		agentID, nextRun, _ := next.ids(t)
		next.until(t, "awaiting_input", 1)
		set, _, live := g.srv.treeSets.live(nextRun)
		if !live {
			t.Fatal("the continued run's tree is not live")
		}
		if ref, ok := set.Get(inbox.Name); !ok || ref.Root != inbox.Path(dynRoot, nextRun, sid) {
			t.Fatalf("the continued run's inbox = %+v (attached %v), want the chat's", ref, ok)
		}
		for _, id := range []string{runID, nextRun} {
			resp, err := g.ts.Client().Get(g.ts.URL + inboxURL(id, rel))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !bytes.Equal(body, chatPDF) {
				t.Errorf("GET the chat's file by run %s = %d %q", id, resp.StatusCode, body)
			}
		}
		g.post("/v1/agents/"+agentID+"/cancel", "").drain(t)
		next.drain(t)
		waitRunStatus(t, g.st, nextRun, store.RunCancelled)
		if _, err := os.Stat(onDisk); err != nil {
			t.Errorf("a cancel of the chat's run removed its file: %v", err)
		}
	})
}

// A one-shot run keeps its tree's own inbox, and its end removes it.
func TestSessionInbox_AOneShotRunsInboxIsStillPurgedAtItsEnd(t *testing.T) {
	f := newFileRouteFixture(t)
	runID, _ := f.chatRun(t, "acme", "alice", "", false)
	rec := keep(t, f.liveChat(t, runID, "acme", ""), "a.pdf", chatPDF)
	dir := dynvol.DerivedEphemeralPath(f.dynRoot, runID, inbox.Name)
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rec.Path))); err != nil {
		t.Fatalf("kept in the tree's inbox: %v", err)
	}
	f.endRun(t, runID)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the one-shot run's inbox outlived it (%v)", err)
	}
	if _, err := os.Stat(dynvol.SessionsDir(f.dynRoot)); !os.IsNotExist(err) {
		t.Fatalf("a one-shot run made a session inbox (%v)", err)
	}
	if resp := f.do(t, "GET", inboxURL(runID, rec.Path), fileTokOwner, "", nil); resp.Code != http.StatusNotFound {
		t.Errorf("GET after the end = %d %s", resp.Code, resp.Body.String())
	}
}

// The chat's inbox outlives its run until the TTL passes with no run of the
// chat; a live run keeps it whatever its age.
func TestSessionInbox_SweepRemovesAChatIdleLongerThanTheTTL(t *testing.T) {
	f := newFileRouteFixture(t)
	f.srv.cfg().Env.FileSessionInboxTTL = 7 * 24 * time.Hour
	runID, sid := f.chatRun(t, "acme", "alice", "", true)
	keep(t, f.liveChat(t, runID, "acme", sid), "a.pdf", chatPDF)
	dir := dynvol.SessionDir(f.dynRoot, sid)

	// Live: kept even when it looks old.
	if n := f.srv.sweepSessionInboxes(context.Background(), time.Now().Add(30*24*time.Hour)); n != 0 {
		t.Fatalf("swept %d inboxes of a live chat", n)
	}
	f.endRun(t, runID)
	if n := f.srv.sweepSessionInboxes(context.Background(), time.Now().Add(24*time.Hour)); n != 0 {
		t.Fatalf("swept %d inboxes a day after the chat's last run", n)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the chat's inbox went before its TTL: %v", err)
	}
	if n := f.srv.sweepSessionInboxes(context.Background(), time.Now().Add(8*24*time.Hour)); n != 1 {
		t.Fatalf("swept %d, want the idle chat's inbox", n)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the idle chat's inbox is still there (%v)", err)
	}
}

// Deleting the session removes its inbox at once; a session removed some
// other way (an erasure, a retention prune) loses it at the sweeper's next
// tick.
func TestSessionInbox_DeletingTheSessionRemovesItsInbox(t *testing.T) {
	f := newFileRouteFixture(t)
	runID, sid := f.chatRun(t, "acme", "alice", "", true)
	keep(t, f.liveChat(t, runID, "acme", sid), "a.pdf", chatPDF)
	f.endRun(t, runID)
	if _, err := f.srv.DeleteRunTree(context.Background(), connector.DeleteRunTreeRequest{SessionID: sid}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(dynvol.SessionDir(f.dynRoot, sid)); !os.IsNotExist(err) {
		t.Fatalf("the deleted chat's inbox is still there (%v)", err)
	}

	other, otherSID := f.chatRun(t, "acme", "alice", "", true)
	keep(t, f.liveChat(t, other, "acme", otherSID), "b.pdf", chatPDF)
	f.endRun(t, other)
	if err := f.st.DeleteSessionCascade(context.Background(), otherSID); err != nil {
		t.Fatal(err)
	}
	if n := f.srv.sweepSessionInboxes(context.Background(), time.Now()); n != 1 {
		t.Fatalf("swept %d, want the gone session's inbox", n)
	}
	if _, err := os.Stat(dynvol.SessionDir(f.dynRoot, otherSID)); !os.IsNotExist(err) {
		t.Fatalf("the gone session's inbox is still there (%v)", err)
	}
}

// Another member of the tenant, or another tenant's operator, cannot read a
// chat's file through any run of it; the owner reads it through each.
func TestSessionInbox_AnotherUserCannotReadTheChatsFiles(t *testing.T) {
	f := newFileRouteFixture(t)
	first, sid := f.chatRun(t, "acme", "alice", "", true)
	rec := keep(t, f.liveChat(t, first, "acme", sid), "a.pdf", chatPDF)
	f.endRun(t, first)
	next, _ := f.chatRun(t, "acme", "alice", sid, true)
	f.liveChat(t, next, "acme", sid)

	for _, id := range []string{first, next} {
		if resp := f.do(t, "GET", inboxURL(id, rec.Path), fileTokOwner, "", nil); resp.Code != http.StatusOK || resp.Body.String() != string(chatPDF) {
			t.Errorf("owner GET by %s = %d %s", id, resp.Code, resp.Body.String())
		}
		for _, tok := range []string{fileTokReader, fileTokOutsider} {
			if resp := f.do(t, "GET", inboxURL(id, rec.Path), tok, "", nil); resp.Code != http.StatusNotFound || strings.Contains(resp.Body.String(), "%PDF") {
				t.Errorf("%s GET by %s = %d %s, want 404", tok, id, resp.Code, resp.Body.String())
			}
		}
		if _, text, isErr := f.call(t, twinReader, map[string]any{"run_id": id, "op": "stat", "path": rec.Ref}); !isErr {
			t.Errorf("a reader stat'ed the chat's file by %s: %s", id, text)
		}
	}
	if out, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": next, "op": "stat", "path": rec.Ref}); isErr || out["sha256"] != rec.SHA256 {
		t.Errorf("owner stat by the continued run = %v %s", out, text)
	}
}

// A chat that kept its files on another replica, continued here with no
// shared storage, is told that another server received them: by the File
// tool in the run, by the File twin and by the inbox route. A single-replica
// deployment answers not-found as before.
func TestSessionInbox_AFileReceivedOnAnotherReplicaIsRefusedWithItsReason(t *testing.T) {
	f := newFileRouteFixture(t)
	stamped := &replicaStampStore{Store: f.st, replicas: map[string]string{}}
	f.srv.store = stamped
	f.srv.replicaID = "replica-b"
	first, sid := f.chatRun(t, "acme", "alice", "", true)
	stamped.replicas[first] = "replica-a"
	if err := f.st.FinishRun(context.Background(), first, store.RunCompleted, loop.StopReasonIdleTimeout, store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	next, _ := f.chatRun(t, "acme", "alice", sid, true)
	stamped.replicas[next] = "replica-b"
	ctx := f.liveChat(t, next, "acme", sid)
	const ref = "volume:inbox:documents/passport.pdf"

	inRun := func() (string, bool) {
		t.Helper()
		file := &builtin.File{}
		res, err := file.Execute(ctx, []byte(`{"op":"stat","path":"`+ref+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		return res.Text, res.IsError
	}
	// Nothing of the chat is on this replica.
	if text, isErr := inRun(); !isErr || !strings.Contains(text, inbox.ElsewhereMessage) {
		t.Errorf("in-run stat = %s, want the received-elsewhere refusal", text)
	}
	if _, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": next, "op": "stat", "path": ref}); !isErr || !strings.Contains(text, inbox.ElsewhereMessage) {
		t.Errorf("twin stat = %s, want the received-elsewhere refusal", text)
	}
	resp := f.do(t, "GET", inboxURL(next, "documents/passport.pdf"), fileTokOwner, "", nil)
	if resp.Code != http.StatusNotFound || !strings.Contains(resp.Body.String(), "received_elsewhere") || !strings.Contains(resp.Body.String(), inbox.ElsewhereMessage) {
		t.Errorf("GET = %d %s, want 404 received_elsewhere", resp.Code, resp.Body.String())
	}
	// The chat keeps a file here too; the earlier one is still another
	// server's, and this one opens.
	here := keep(t, ctx, "here.pdf", chatPDF)
	if text, isErr := inRun(); !isErr || !strings.Contains(text, inbox.ElsewhereMessage) {
		t.Errorf("in-run stat with an inbox here = %s, want the received-elsewhere refusal", text)
	}
	if resp := f.do(t, "GET", inboxURL(next, "documents/passport.pdf"), fileTokOwner, "", nil); resp.Code != http.StatusNotFound || !strings.Contains(resp.Body.String(), "received_elsewhere") {
		t.Errorf("GET with an inbox here = %d %s", resp.Code, resp.Body.String())
	}
	if resp := f.do(t, "GET", inboxURL(next, here.Path), fileTokOwner, "", nil); resp.Code != http.StatusOK {
		t.Errorf("GET of this replica's file = %d %s", resp.Code, resp.Body.String())
	}

	// One replica, no stamp: not-found, as before.
	g := newFileRouteFixture(t)
	solo, soloSID := g.chatRun(t, "acme", "alice", "", true)
	if err := g.st.FinishRun(context.Background(), solo, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	again, _ := g.chatRun(t, "acme", "alice", soloSID, true)
	g.liveChat(t, again, "acme", soloSID)
	if resp := g.do(t, "GET", inboxURL(again, "documents/passport.pdf"), fileTokOwner, "", nil); resp.Code != http.StatusNotFound || strings.Contains(resp.Body.String(), "received_elsewhere") {
		t.Errorf("single replica GET = %d %s, want a plain 404", resp.Code, resp.Body.String())
	}
}
