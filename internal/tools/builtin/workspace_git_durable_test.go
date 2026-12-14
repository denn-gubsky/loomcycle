package builtin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// RFC ID part D (P3) in the Workspace tool: a durable git workspace, and who
// may take it over (ruling Q9: the same user, an agent whose git_remote
// covers the repository, and the recorded credential reference resolving
// for that run), checked in the run before the forge is asked again (Q8).

var wsGitKeeper = tools.WorkspacePolicyValue{Open: true, Read: true, Write: true, Durable: true}

const reopenGitDurable = `{"op":"open","name":"app","lifetime":"durable"}`

// gitDurableFixture is a git workspace fixture with workspace.durable on.
func gitDurableFixture(t *testing.T, forge *wsForge) *wsFixture {
	t.Helper()
	f := newWSGitFixture(t, forge)
	f.tool.Manager.SetDurable(lifecycle.DurableLimits{Enabled: true, MaxPerUser: 8})
	return f
}

// gitRun is a run of user with agentID, granted wsGitKeeper and, when fetch,
// git_remote fetch.
func (f *wsFixture) gitRun(t *testing.T, user, agentID string, fetch bool) context.Context {
	t.Helper()
	return withGitRemote(f.runAsAgent(t, "acme", user, agentID, wsGitKeeper), fetch)
}

// parkedGit opens alice's durable git workspace "app", leaves an
// uncommitted file in it, and ends the run, which parks it.
func parkedGit(t *testing.T, f *wsFixture, forge *wsForge) store.WorkspaceRow {
	t.Helper()
	first := f.gitRun(t, "alice", "a1", true)
	f.mustOK(t, first, gitOpenInput(forge, map[string]any{"lifetime": "durable"}))
	if err := os.WriteFile(filepath.Join(gitWSDir(t, f, first, "app"), "wip.txt"), []byte("uncommitted"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.endRun(t, first)
	row, err := f.st.WorkspaceGetDurable(context.Background(), "acme", "alice", "app")
	if err != nil || row.OwnerKind != store.WorkspaceOwnerParked || row.Git == nil {
		t.Fatalf("after the run's end: %+v, %v; want a parked git workspace", row, err)
	}
	return row
}

// stillParkedFor asserts alice's workspace is parked and keeps its file, and
// that the run ctx does not read it.
func stillParkedFor(t *testing.T, f *wsFixture, ctx context.Context, row store.WorkspaceRow) {
	t.Helper()
	got, err := f.st.WorkspaceGet(context.Background(), "acme", row.ID)
	if err != nil || got.OwnerKind != store.WorkspaceOwnerParked {
		t.Fatalf("after a refused takeover: %+v, %v; want parked", got, err)
	}
	if _, err := os.Stat(filepath.Join(f.h.Root, row.ID, "wip.txt")); err != nil {
		t.Fatalf("a refused takeover removed the files: %v", err)
	}
	// Refused runs answer not_found; another user's own workspace of the
	// name has no such file. Either way the run reads nothing of it.
	if res := f.call(t, ctx, `{"op":"read","name":"app","path":"wip.txt"}`); !res.IsError || strings.Contains(res.Text, "uncommitted") {
		t.Fatalf("the refused run reads the workspace: %s", res.Text)
	}
}

func TestWorkspaceGit_DurableReopenBySameUserWithCoverageFindsItsTree(t *testing.T) {
	forge := newWSForge(t)
	f := gitDurableFixture(t, forge)
	row := parkedGit(t, f, forge)
	// Another agent of the same user, by name alone or with the same repo.
	for i, in := range []string{reopenGitDurable, gitOpenInput(forge, map[string]any{"lifetime": "durable"})} {
		second := f.gitRun(t, "alice", "a2", true)
		before := forge.requests.Load()
		res := f.mustOK(t, second, in)
		if !strings.Contains(res.Text, `"repo":"`+forge.url+`"`) || !strings.Contains(res.Text, row.Git.Branch) {
			t.Fatalf("reopen %d answered %s", i, res.Text)
		}
		if forge.requests.Load() == before {
			t.Fatalf("reopen %d asked the forge nothing", i)
		}
		if got := f.mustOK(t, second, `{"op":"read","name":"app","path":"wip.txt"}`).Text; !strings.Contains(got, "uncommitted") {
			t.Fatalf("reopen %d read %s", i, got)
		}
		if strings.Contains(res.Text, wsForgeToken) {
			t.Fatal("the answer holds the token")
		}
		f.endRun(t, second)
	}
}

// Each refusal of Q9 and Q8 leaves the workspace parked and unread by the
// refused run; the ones decided in the run send nothing to the forge.
func TestWorkspaceGit_DurableTakeoverRefusals(t *testing.T) {
	forge := newWSForge(t)
	for name, c := range map[string]struct {
		run  func(f *wsFixture) context.Context
		tool func(f *wsFixture)
		in   string
		want string
		asks bool // whether the forge is asked
	}{
		"an agent without git_remote fetch": {run: func(f *wsFixture) context.Context { return f.gitRun(t, "alice", "a2", false) },
			want: "git_remote_not_allowed"},
		"the repository's host no longer listed": {tool: func(f *wsFixture) { f.tool.GitSource.Hosts = []string{"elsewhere.example"} },
			want: "host_not_allowed"},
		"the recorded credential does not resolve": {tool: func(f *wsFixture) {
			f.tool.GitSource.Credential = func(context.Context, string, string) (string, string, error) {
				return "", "", ErrGitCredentialURLNotAllowed
			}
		}, want: "credential_url_not_allowed"},
		"the forge refuses on reopen": {tool: func(f *wsFixture) {
			f.tool.GitSource.Credential = func(context.Context, string, string) (string, string, error) {
				return "x-access-token", "tok-revoked-at-the-forge", nil
			}
		}, want: "git_access_denied", asks: true},
		"another repository": {in: `{"op":"open","name":"app","lifetime":"durable","repo":"REPO-other","credential":"$cred:forge"}`,
			want: "exists"},
		"another credential reference": {in: gitOpenInput(forge, map[string]any{"lifetime": "durable", "credential": "$cred:other"}),
			want: "invalid_argument"},
	} {
		t.Run(name, func(t *testing.T) {
			f := gitDurableFixture(t, forge)
			row := parkedGit(t, f, forge)
			if c.tool != nil {
				c.tool(f)
			}
			ctx := f.gitRun(t, "alice", "a2", true)
			if c.run != nil {
				ctx = c.run(f)
			}
			in := c.in
			if in == "" {
				in = reopenGitDurable
			}
			in = strings.ReplaceAll(in, "REPO-other", strings.TrimSuffix(forge.url, "app.git")+"other.git")
			before := forge.requests.Load()
			if got := refusalClass(f.call(t, ctx, in)); got != c.want {
				t.Fatalf("reopen = %q, want %q", got, c.want)
			}
			if asked := forge.requests.Load() != before; asked != c.asks {
				t.Fatalf("the forge was asked: %v, want %v", asked, c.asks)
			}
			stillParkedFor(t, f, ctx, row)
		})
	}
}

// Another user never reaches it: their durable open of the name makes a
// workspace of their own (no repository), and their discard finds nothing.
func TestWorkspaceGit_DurableAnotherUserCannotTakeItOver(t *testing.T) {
	forge := newWSForge(t)
	f := gitDurableFixture(t, forge)
	row := parkedGit(t, f, forge)
	bob := f.gitRun(t, "bob", "b1", true)
	if c := refusalClass(f.call(t, bob, `{"op":"release","name":"app","discard":true}`)); c != "not_found" {
		t.Fatalf("bob's discard = %q, want not_found", c)
	}
	res := f.mustOK(t, bob, reopenGitDurable)
	if strings.Contains(res.Text, `"repo"`) {
		t.Fatalf("bob's durable open reached a repository: %s", res.Text)
	}
	stillParkedFor(t, f, bob, row)
}

// Discard follows the takeover rule, without asking the forge: refused for an
// agent whose git_remote does not cover the repository, and done for one
// whose does.
func TestWorkspaceGit_DurableDiscardNeedsTheTakeoverChecks(t *testing.T) {
	forge := newWSForge(t)
	f := gitDurableFixture(t, forge)
	row := parkedGit(t, f, forge)
	noFetch := f.gitRun(t, "alice", "a2", false)
	if c := refusalClass(f.call(t, noFetch, `{"op":"release","name":"app","discard":true}`)); c != "git_remote_not_allowed" {
		t.Fatalf("discard without git_remote = %q, want git_remote_not_allowed", c)
	}
	stillParkedFor(t, f, noFetch, row)
	before := forge.requests.Load()
	f.mustOK(t, f.gitRun(t, "alice", "a3", true), `{"op":"release","name":"app","discard":true}`)
	if n := forge.requests.Load() - before; n != 0 {
		t.Fatalf("the discard sent %d requests to the forge", n)
	}
	var nf *store.ErrNotFound
	if _, err := f.st.WorkspaceGetDurable(context.Background(), "acme", "alice", "app"); !errors.As(err, &nf) {
		t.Fatalf("after the discard: %v, want not found", err)
	}
}

// A takeover, ok or refused, writes one audit line naming the workspace and
// the credential reference, never the token; a general durable open writes
// none.
func TestWorkspaceGit_DurableTakeoverWritesOneAuditLine(t *testing.T) {
	forge := newWSForge(t)
	f := gitDurableFixture(t, forge)
	row := parkedGit(t, f, forge)
	sink := &recordingSink{}
	f.tool.GitAudit = sink
	f.mustOK(t, f.gitRun(t, "alice", "a2", true), `{"op":"open","name":"plain","lifetime":"durable"}`)
	if len(sink.evs) != 0 {
		t.Fatalf("a general durable open wrote %d audit lines", len(sink.evs))
	}
	if c := refusalClass(f.call(t, f.gitRun(t, "alice", "a3", false), reopenGitDurable)); c != "git_remote_not_allowed" {
		t.Fatalf("reopen without git_remote = %q", c)
	}
	f.mustOK(t, f.gitRun(t, "alice", "a4", true), reopenGitDurable)
	if len(sink.evs) != 2 {
		t.Fatalf("two takeovers wrote %d audit lines", len(sink.evs))
	}
	for i, want := range []string{"git_remote_not_allowed", "ok"} {
		ev := sink.evs[i]
		if ev.Action != "workspace_git" || ev.GitOutcome != want || ev.WorkspaceID != row.ID || ev.GitCredential != "$cred:forge" || ev.GitHost == "" {
			t.Fatalf("line %d = %+v", i, ev)
		}
	}
	for _, ev := range sink.evs {
		if strings.Contains(ev.GitCredential+ev.GitRepository+ev.GitOutcome, wsForgeToken) {
			t.Fatal("an audit line holds the token")
		}
	}
}

// credentialDeleted makes the fixture's resolver answer as the runtime's does
// once the recorded CredentialDef is gone: no such credential for this run.
func credentialDeleted(f *wsFixture) {
	f.tool.GitSource.Credential = func(context.Context, string, string) (string, string, error) {
		return "", "", fmt.Errorf("%w: %w for this run", ErrGitCredentialUnresolvable, ErrGitCredentialNotFound)
	}
}

// credentialFails makes the resolver fail with err, a credential_unresolvable
// that is not a deleted credential.
func credentialFails(err error) func(f *wsFixture) {
	return func(f *wsFixture) {
		f.tool.GitSource.Credential = func(context.Context, string, string) (string, string, error) { return "", "", err }
	}
}

// credentialNoLongerCovers makes the recorded credential resolve but no
// longer cover the workspace's repository: it exists, so it is not gone.
func credentialNoLongerCovers(f *wsFixture) {
	f.tool.GitSource.Credential = func(context.Context, string, string) (string, string, error) {
		return "", "", ErrGitCredentialURLNotAllowed
	}
}

// RFC ID ruling Q9, amended 2026-12-14: once the recorded credential is gone,
// the user may still discard their own parked git workspace, with every other
// takeover check passed, and the audit line says the proof was skipped.
func TestWorkspaceGit_DurableDiscardSucceedsAfterTheCredentialIsDeleted(t *testing.T) {
	forge := newWSForge(t)
	f := gitDurableFixture(t, forge)
	row := parkedGit(t, f, forge)
	credentialDeleted(f)
	sink := &recordingSink{}
	f.tool.GitAudit = sink
	before := forge.requests.Load()
	f.mustOK(t, f.gitRun(t, "alice", "a2", true), `{"op":"release","name":"app","discard":true}`)
	if n := forge.requests.Load() - before; n != 0 {
		t.Fatalf("the discard sent %d requests to the forge", n)
	}
	var nf *store.ErrNotFound
	if _, err := f.st.WorkspaceGetDurable(context.Background(), "acme", "alice", "app"); !errors.As(err, &nf) {
		t.Fatalf("after the discard: %v, want not found", err)
	}
	if _, err := os.Stat(filepath.Join(f.h.Root, row.ID)); !os.IsNotExist(err) {
		t.Fatalf("the discard left the workspace's files: %v", err)
	}
	if len(sink.evs) != 1 {
		t.Fatalf("the discard wrote %d audit lines, want 1", len(sink.evs))
	}
	ev := sink.evs[0]
	if ev.GitOutcome != "ok" || ev.WorkspaceID != row.ID || ev.GitCredential != "$cred:forge" || ev.GitProofSkipped != "credential_deleted" {
		t.Fatalf("audit line = %+v", ev)
	}
}

// The amendment is for discard only: an open of the same workspace is still
// refused while the credential is gone, and leaves it parked.
func TestWorkspaceGit_DurableOpenAfterTheCredentialIsDeletedIsRefused(t *testing.T) {
	forge := newWSForge(t)
	f := gitDurableFixture(t, forge)
	row := parkedGit(t, f, forge)
	credentialDeleted(f)
	ctx := f.gitRun(t, "alice", "a2", true)
	if c := refusalClass(f.call(t, ctx, reopenGitDurable)); c != "credential_unresolvable" {
		t.Fatalf("reopen = %q, want credential_unresolvable", c)
	}
	stillParkedFor(t, f, ctx, row)
}

// A discard still needs every other takeover check: with the credential gone
// it is refused for a run that may not reach the repository. And only a
// deleted credential lets it through: a credential that exists but no longer
// covers the repository, a store fault, no resolver and a misnamed App config
// each still refuse it.
func TestWorkspaceGit_DurableDiscardWithoutTheCredentialKeepsTheOtherChecks(t *testing.T) {
	forge := newWSForge(t)
	for name, c := range map[string]struct {
		tool  func(f *wsFixture)
		fetch bool
		want  string
	}{
		"no git_remote fetch":         {tool: credentialDeleted, want: "git_remote_not_allowed"},
		"host no longer listed":       {tool: func(f *wsFixture) { credentialDeleted(f); f.tool.GitSource.Hosts = []string{"elsewhere.example"} }, fetch: true, want: "host_not_allowed"},
		"credential no longer covers": {tool: credentialNoLongerCovers, fetch: true, want: "credential_url_not_allowed"},
		"store fault":                 {tool: credentialFails(fmt.Errorf("%w: store unavailable", ErrGitCredentialUnresolvable)), fetch: true, want: "credential_unresolvable"},
		"no resolver":                 {tool: func(f *wsFixture) { f.tool.GitSource.Credential = nil }, fetch: true, want: "credential_unresolvable"},
		"app config named as cred":    {tool: credentialFails(fmt.Errorf("%w: %w", ErrGitCredentialUnresolvable, errGitCredentialIsAppConfig)), fetch: true, want: "credential_unresolvable"},
	} {
		t.Run(name, func(t *testing.T) {
			f := gitDurableFixture(t, forge)
			row := parkedGit(t, f, forge)
			c.tool(f)
			ctx := f.gitRun(t, "alice", "a2", c.fetch)
			if got := refusalClass(f.call(t, ctx, `{"op":"release","name":"app","discard":true}`)); got != c.want {
				t.Fatalf("discard = %q, want %q", got, c.want)
			}
			stillParkedFor(t, f, ctx, row)
		})
	}
}
