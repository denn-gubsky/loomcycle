package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC ID part D (P3): a durable git workspace. It is kept after its run as
// any durable workspace is, with its branch and its mirror pin; a later run
// of the same user takes it over only with a proof that the run may reach
// its repository with the credential reference it was opened with
// (ruling Q9), and every reopen asks the forge again before it pins (Q8).

func durableGitReq(forge *realForge, name, token string) OpenRequest {
	req := gitOpenReq(forge, name, "", token)
	req.Lifetime = store.WorkspaceLifetimeDurable
	return req
}

// takeover is the proof the Workspace tool hands over for a reopen: the
// row's repository and credential reference, resolved for the run.
func takeover(forge *realForge, token string) *GitTakeover {
	return &GitTakeover{URL: forge.url, Credential: "$cred:forge", Username: forgeUser, Token: token, Timeout: time.Minute}
}

func reopenReq(name string, g *GitTakeover) OpenRequest {
	return OpenRequest{Name: name, Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable, GitTakeover: g}
}

// openParkedGit opens alice's durable git workspace "app", writes a file in
// it and parks it, as the end of her run does.
func openParkedGit(t *testing.T, f *fixture, forge *realForge) store.WorkspaceRow {
	t.Helper()
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	o := f.run(t, "alice")
	row, err := f.m.Open(context.Background(), o, durableGitReq(forge, "app", forgeTokenA))
	if err != nil {
		t.Fatalf("durable git open: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.h.Root, row.ID, "wip.txt"), []byte("uncommitted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Release(context.Background(), row); err != nil {
		t.Fatalf("park: %v", err)
	}
	parked, err := f.st.WorkspaceGet(context.Background(), "acme", row.ID)
	if err != nil || parked.OwnerKind != store.WorkspaceOwnerParked {
		t.Fatalf("after the release: %+v, %v; want parked", parked, err)
	}
	return parked
}

// mirrorPins lists the pins of the mirror a git workspace row names.
func mirrorPins(t *testing.T, f *fixture, row store.WorkspaceRow) string {
	t.Helper()
	return gitRun(t, filepath.Join(f.h.Root, ".loomcycle-mirrors", row.Git.Mirror), "--git-dir=.", "for-each-ref", "--format=%(refname)", "refs/loom/")
}

// stillParked asserts the row is parked, unchanged in owner, and on disk.
func stillParked(t *testing.T, f *fixture, row store.WorkspaceRow, who Owner) {
	t.Helper()
	got, err := f.st.WorkspaceGet(context.Background(), "acme", row.ID)
	if err != nil || got.OwnerKind != store.WorkspaceOwnerParked || got.State != store.WorkspaceReady {
		t.Fatalf("the workspace after a refused takeover: %+v, %v; want parked and ready", got, err)
	}
	if _, err := f.m.Get(context.Background(), who, "app"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the refused run reaches the workspace: %v", err)
	}
	if !onDisk(filepath.Join(f.h.Root, row.ID, "wip.txt")) {
		t.Fatal("a refused takeover removed the workspace's files")
	}
}

// A durable git workspace opens, and its park keeps the row's repository
// record and branch, the working tree's uncommitted file, and the mirror
// pin: the idle sweep never removes a pinned mirror.
func TestOpenGit_DurableIsKeptParkedWithItsBranchFilesAndMirrorPin(t *testing.T) {
	forge := newRealForge(t)
	f := newGitFixture(t, forge)
	row := openParkedGit(t, f, forge)
	if row.Lifetime != store.WorkspaceLifetimeDurable || row.Kind != store.WorkspaceKindGit || row.Git == nil || row.Git.Credential != "$cred:forge" {
		t.Fatalf("parked row = %+v", row)
	}
	if !strings.HasPrefix(row.Git.Branch, "loom/app-") || len(row.Git.Base) != 40 {
		t.Fatalf("parked git record = %+v", row.Git)
	}
	if !onDisk(filepath.Join(f.h.Root, row.ID, "wip.txt")) {
		t.Fatal("parking removed the working tree")
	}
	if got := mirrorPins(t, f, row); !strings.Contains(got, row.ID) {
		t.Fatalf("parking dropped the mirror pin: %q", got)
	}
}

// A later run of the same user, with the proof, gets the same workspace with
// its uncommitted work, after the forge let its credential in again.
func TestOpenGit_DurableReopenBySameUserWithCoverageFindsItsTree(t *testing.T) {
	forge := newRealForge(t)
	f := newGitFixture(t, forge)
	row := openParkedGit(t, f, forge)
	before := forge.requests.Load()
	second := f.run(t, "alice")
	got, err := f.m.Open(context.Background(), second, reopenReq("app", takeover(forge, forgeTokenA)))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got.ID != row.ID || got.OwnerRunID != second.RunID || got.Git == nil || got.Git.Branch != row.Git.Branch {
		t.Fatalf("reopened row = %+v", got)
	}
	if forge.requests.Load() == before {
		t.Fatal("the reopen asked the forge nothing")
	}
	if b, err := os.ReadFile(filepath.Join(f.h.Root, row.ID, "wip.txt")); err != nil || string(b) != "uncommitted" {
		t.Fatalf("the uncommitted file after the reopen: %q, %v", b, err)
	}
	// A repeated open by the run that holds it now is answered as it is.
	if again, err := f.m.Open(context.Background(), second, reopenReq("app", nil)); err != nil || again.ID != row.ID {
		t.Fatalf("a repeated open by the holder = %+v, %v", again, err)
	}
}

// Q9: a reopen without the proof (an agent whose git_remote does not cover
// the repository, or whose recorded credential does not resolve: the tool
// then hands none over), or with a proof for another repository or another
// credential reference, is refused, and the workspace stays parked. No
// request reaches the forge.
func TestOpenGit_DurableReopenWithoutAMatchingProofIsRefused(t *testing.T) {
	forge := newRealForge(t)
	f := newGitFixture(t, forge)
	row := openParkedGit(t, f, forge)
	otherRepo := takeover(forge, forgeTokenA)
	otherRepo.URL = strings.TrimSuffix(forge.url, "app.git") + "other.git"
	otherCred := takeover(forge, forgeTokenA)
	otherCred.Credential = "$cred:another"
	for name, g := range map[string]*GitTakeover{"no proof": nil, "another repository": otherRepo, "another credential": otherCred} {
		t.Run(name, func(t *testing.T) {
			o := f.run(t, "alice")
			before := forge.requests.Load()
			if _, err := f.m.Open(context.Background(), o, reopenReq("app", g)); !errors.Is(err, ErrDurableGrant) {
				t.Fatalf("reopen = %v, want ErrDurableGrant", err)
			}
			if n := forge.requests.Load() - before; n != 0 {
				t.Fatalf("a refused takeover sent %d requests to the forge", n)
			}
			stillParked(t, f, row, o)
		})
	}
}

// Q8: when the forge no longer lets the credential in, the reopen is refused
// and the workspace stays parked, unreadable by that run.
func TestOpenGit_DurableReopenTheForgeRefusesStaysParked(t *testing.T) {
	forge := newRealForge(t)
	f := newGitFixture(t, forge)
	row := openParkedGit(t, f, forge)
	o := f.run(t, "alice")
	if _, err := f.m.Open(context.Background(), o, reopenReq("app", takeover(forge, "tok-revoked-at-the-forge"))); !errors.Is(err, ErrGitAccess) {
		t.Fatalf("reopen = %v, want ErrGitAccess", err)
	}
	stillParked(t, f, row, o)
	if got := mirrorPins(t, f, row); !strings.Contains(got, row.ID) {
		t.Fatalf("a refused reopen dropped the mirror pin: %q", got)
	}
}

// Another user never reaches it: their durable open of the name with a
// credential the forge refuses opens nothing of theirs and leaves alice's
// parked; their discard of the name finds nothing.
func TestOpenGit_DurableAnotherUserCannotTakeItOver(t *testing.T) {
	forge := newRealForge(t)
	f := newGitFixture(t, forge)
	row := openParkedGit(t, f, forge)
	bob := f.run(t, "bob")
	if err := f.m.DiscardParked(context.Background(), bob, "app", "", nil, takeover(forge, forgeTokenA)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob's discard = %v, want ErrNotFound", err)
	}
	if _, err := f.m.Open(context.Background(), bob, reopenReq("app", takeover(forge, forgeTokenA))); err == nil {
		t.Fatal("bob's reopen of a name he has no durable workspace of opened something")
	}
	if _, err := f.m.Open(context.Background(), bob, durableGitReq(forge, "app", "tok-bob-the-forge-refuses")); !errors.Is(err, ErrGitAccess) {
		t.Fatalf("bob's durable open = %v, want ErrGitAccess", err)
	}
	stillParked(t, f, row, bob)
}

// A durable open of the name with a repository the row does not hold, or a
// git open of a general durable workspace, is refused rather than answered
// with the other.
func TestOpenGit_DurableOpenOfAnotherKindOrRepositoryIsRefused(t *testing.T) {
	forge := newRealForge(t)
	f := newGitFixture(t, forge)
	row := openParkedGit(t, f, forge)
	o := f.run(t, "alice")
	other := durableGitReq(forge, "app", forgeTokenA)
	other.Git.URL = strings.TrimSuffix(forge.url, "app.git") + "other.git"
	other.GitTakeover = takeover(forge, forgeTokenA)
	if _, err := f.m.Open(context.Background(), o, other); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("a durable open on another repository = %v, want ErrNameTaken", err)
	}
	stillParked(t, f, row, o)
	if _, err := f.m.Open(context.Background(), o, OpenRequest{Name: "plain", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Open(context.Background(), f.run(t, "alice"), durableGitReq(forge, "plain", forgeTokenA)); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("a git open of a general durable workspace = %v, want ErrNameTaken", err)
	}
}

// Discard follows the takeover rule: the same user, with a proof for the
// row's repository and credential reference. Without one it is refused and
// nothing is touched; with one the workspace, its files and its pin go.
func TestOpenGit_DurableDiscardNeedsTheProof(t *testing.T) {
	forge := newRealForge(t)
	f := newGitFixture(t, forge)
	row := openParkedGit(t, f, forge)
	o := f.run(t, "alice")
	otherCred := takeover(forge, forgeTokenA)
	otherCred.Credential = "$cred:another"
	for name, g := range map[string]*GitTakeover{"no proof": nil, "another credential": otherCred} {
		if err := f.m.DiscardParked(context.Background(), o, "app", "", nil, g); !errors.Is(err, ErrDurableGrant) {
			t.Fatalf("%s: discard = %v, want ErrDurableGrant", name, err)
		}
		stillParked(t, f, row, o)
	}
	if err := f.m.DiscardParked(context.Background(), o, "app", "", nil, takeover(forge, forgeTokenA)); err != nil {
		t.Fatalf("discard with the proof: %v", err)
	}
	if _, err := f.st.WorkspaceGetDurable(context.Background(), "acme", "alice", "app"); err == nil {
		t.Fatal("the row survived the discard")
	}
	if got := mirrorPins(t, f, row); strings.Contains(got, row.ID) {
		t.Fatalf("the discard left the mirror pin: %q", got)
	}
}

// Still never saved as a template, durable or not.
func TestOpenGit_DurableIsNeverSavedAsATemplate(t *testing.T) {
	forge := newRealForge(t)
	f := newGitFixture(t, forge)
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	o := f.run(t, "alice")
	row, err := f.m.Open(context.Background(), o, durableGitReq(forge, "app", forgeTokenA))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.SaveTemplate(context.Background(), o, row, "ck", "tpl", store.WorkspaceTemplateUser); !errors.Is(err, ErrGitUnsupported) {
		t.Fatalf("save template = %v, want ErrGitUnsupported", err)
	}
}
