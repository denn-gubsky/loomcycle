package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// list's parked: a run sees its own user's durable workspaces it does not
// hold, so a new run need not remember their names (RFC GW §5).

type listOut struct {
	Workspaces      []map[string]any `json:"workspaces"`
	Parked          []map[string]any `json:"parked"`
	ParkedTruncated bool             `json:"parked_truncated"`
}

func listOf(t *testing.T, f *wsFixture, ctx context.Context) (listOut, map[string]json.RawMessage) {
	t.Helper()
	text := f.mustOK(t, ctx, `{"op":"list"}`).Text
	var out listOut
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("list = %s: %v", text, err)
	}
	_ = json.Unmarshal([]byte(text), &keys)
	return out, keys
}

func parkedNames(out listOut) []string {
	var names []string
	for _, p := range out.Parked {
		names = append(names, fmt.Sprint(p["name"]))
	}
	return names
}

func TestWorkspaceList_ParkedShowsTheUsersDurableWorkspacesOnly(t *testing.T) {
	f := durableFixture(t, 8)
	alice := f.runAsAgent(t, "acme", "alice", "a1", wsKeeper)
	f.mustOK(t, alice, openDurable)
	f.endRun(t, alice)
	bob := f.runAsAgent(t, "acme", "bob", "b1", wsKeeper)
	f.mustOK(t, bob, `{"op":"open","name":"bobs","lifetime":"durable"}`)
	f.endRun(t, bob)
	// The fixture's worker serves acme only, so the same user name's
	// parked workspace in another tenant is written as a row.
	parkedRow(t, f, "beta", "alice", "betas")

	next := f.runAsAgent(t, "acme", "alice", "a2", wsKeeper)
	out, _ := listOf(t, f, next)
	if len(out.Workspaces) != 0 {
		t.Errorf("workspaces = %+v, want none: the run holds nothing", out.Workspaces)
	}
	if got := parkedNames(out); len(got) != 1 || got[0] != "work" {
		t.Fatalf("parked = %v, want only alice's own [work] (not bob's, not another tenant's)", got)
	}
	p := out.Parked[0]
	if p["state"] != string(store.WorkspaceReady) || p["created_at"] == nil || p["updated_at"] == nil {
		t.Errorf("parked entry = %+v, want state ready and both times", p)
	}
	if _, held := p["held"]; held {
		t.Errorf("a parked workspace no run holds says held: %+v", p)
	}
	// The listed name is what the open takes.
	f.mustOK(t, next, openDurable)
	out, _ = listOf(t, f, next)
	if len(out.Workspaces) != 1 || out.Workspaces[0]["name"] != "work" || len(out.Parked) != 0 {
		t.Errorf("after the open: workspaces %+v, parked %+v; want it in workspaces only", out.Workspaces, out.Parked)
	}
}

func TestWorkspaceList_ParkedNamesTheOtherLiveRunThatHoldsIt(t *testing.T) {
	f := durableFixture(t, 8)
	holder := f.runAsAgent(t, "acme", "alice", "a_holder", wsKeeper)
	f.mustOK(t, holder, openDurable)
	other := f.runAsAgent(t, "acme", "alice", "a_other", wsKeeper)
	out, _ := listOf(t, f, other)
	if len(out.Parked) != 1 || out.Parked[0]["held"] != true || out.Parked[0]["held_by"] != "a_holder" {
		t.Fatalf("parked = %+v, want work held by a_holder", out.Parked)
	}
	// Its run ended without a release: nobody holds it any more.
	if err := f.st.FinishRun(context.Background(), tools.RunID(holder), store.RunCompleted, "", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	out, _ = listOf(t, f, other)
	if len(out.Parked) != 1 || out.Parked[0]["held"] != nil {
		t.Errorf("after the holder ended: parked = %+v, want work, not held", out.Parked)
	}
}

func TestWorkspaceList_ParkedIsAbsentWithoutTheDurableGrantOrSwitch(t *testing.T) {
	f := durableFixture(t, 8)
	alice := f.runAsAgent(t, "acme", "alice", "a1", wsKeeper)
	f.mustOK(t, alice, openDurable)
	f.endRun(t, alice)
	if _, keys := listOf(t, f, f.runAsAgent(t, "acme", "alice", "a2", wsFull)); keys["parked"] != nil || keys["parked_truncated"] != nil {
		t.Errorf("without the durable grant list has parked: %v", keys)
	}
	off := newWSFixture(t, lifecycle.Limits{})
	if _, keys := listOf(t, off, off.runAsAgent(t, "acme", "alice", "a3", wsKeeper)); keys["parked"] != nil {
		t.Errorf("with workspace.durable off list has parked: %v", keys)
	}
	// With both and nothing to show: an empty list.
	empty := durableFixture(t, 8)
	if _, keys := listOf(t, empty, empty.runAsAgent(t, "acme", "carol", "c1", wsKeeper)); string(keys["parked"]) != "[]" {
		t.Errorf("with nothing parked, parked = %s, want []", keys["parked"])
	}
}

func TestWorkspaceList_ParkedGitWorkspaceShowsRepoBranchBaseNeverTheCredential(t *testing.T) {
	forge := newWSForge(t)
	f := gitDurableFixture(t, forge)
	row := parkedGit(t, f, forge)
	ctx := f.gitRun(t, "alice", "a2", true)
	text := f.mustOK(t, ctx, `{"op":"list"}`).Text
	var out listOut
	if err := json.Unmarshal([]byte(text), &out); err != nil || len(out.Parked) != 1 {
		t.Fatalf("list = %s, %v", text, err)
	}
	p := out.Parked[0]
	if p["repo"] != forge.url || p["branch"] != row.Git.Branch || p["base"] != row.Git.Base || row.Git.Branch == "" {
		t.Errorf("parked git entry = %+v, want repo %s branch %s base %s", p, forge.url, row.Git.Branch, row.Git.Base)
	}
	if strings.Contains(text, wsForgeToken) || strings.Contains(text, "$cred") {
		t.Errorf("list carries the credential: %s", text)
	}
}

// The store keeps no user part in a repository URL; list strips one anyway,
// so a row that ever held one never shows it.
func TestWorkspaceList_ParkedEntriesStripTheURLUserPart(t *testing.T) {
	now := time.Now()
	got := parkedEntries([]lifecycle.ParkedWorkspace{{Row: store.WorkspaceRow{Name: "app", State: store.WorkspaceReady, CreatedAt: now, UpdatedAt: now,
		Git: &store.WorkspaceGit{URL: "https://user:s3cret@git.example/o/r.git", Branch: "loom/app-1", Base: "abc", Credential: "$cred:forge"}}}})
	if len(got) != 1 || got[0]["repo"] != "https://git.example/o/r.git" {
		t.Fatalf("entries = %+v, want the URL without its user part", got)
	}
	if b, _ := json.Marshal(got); strings.Contains(string(b), "s3cret") || strings.Contains(string(b), "$cred") {
		t.Errorf("entries carry a secret or the credential reference: %s", b)
	}
}

// Past the bound, list answers MaxParkedListed entries and says so. The
// rows are written directly: a worker's capacity counts parked workspaces,
// and the bound is the list's, not the worker's.
func TestWorkspaceList_ParkedIsBoundedAndSaysTruncated(t *testing.T) {
	f := durableFixture(t, 0)
	for i := range lifecycle.MaxParkedListed + 1 {
		parkedRow(t, f, "acme", "alice", fmt.Sprintf("w%03d", i))
	}
	out, _ := listOf(t, f, f.runAsAgent(t, "acme", "alice", "a2", wsKeeper))
	if len(out.Parked) != lifecycle.MaxParkedListed || !out.ParkedTruncated {
		t.Errorf("parked = %d entries, truncated %v; want %d and true", len(out.Parked), out.ParkedTruncated, lifecycle.MaxParkedListed)
	}
}

// parkedRow writes a parked durable workspace of user in tenant, named name.
func parkedRow(t *testing.T, f *wsFixture, tenant, user, name string) {
	t.Helper()
	id := "ws_" + tenant + "_" + user + "_" + name
	if _, err := f.st.WorkspaceCreate(context.Background(), store.WorkspaceRow{
		ID: id, TenantID: tenant, UserID: user, Name: name,
		WorkerID: "tenant:" + tenant + "/w1", Lifetime: store.WorkspaceLifetimeDurable, Engine: "host",
		OwnerKind: store.WorkspaceOwnerParked, OwnerRunID: store.WorkspaceParkedKey(id), State: store.WorkspaceReady,
	}); err != nil {
		t.Fatal(err)
	}
}
