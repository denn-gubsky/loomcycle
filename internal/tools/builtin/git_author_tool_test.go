//go:build unix

package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	git "github.com/go-git/go-git/v5"

	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// RFC ID part A through the tools: the Git tool's commit and tag_create, and
// a git workspace's git_commit over the worker protocol.

func aliceGitCtx(root string) context.Context {
	ctx := gitCtx(root, false, tools.GitRemotePolicyValue{})
	return tools.WithAgentName(tools.WithRunIdentity(ctx, aliceRun()), "coder")
}

func TestGit_UserModeCommitIsByThePersonAndCommittedByTheOperator(t *testing.T) {
	root := realDir(t)
	g := &Git{AuthorName: "Release Bot", AuthorEmail: "bot@example.com", Author: userModeAuthor(aliceDirectory(), nil)}
	ctx := aliceGitCtx(root)
	mustGitOK(t, g, ctx, map[string]any{"op": "init", "repo": "svc"})
	if err := os.WriteFile(filepath.Join(root, "svc", "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGitOK(t, g, ctx, map[string]any{"op": "add", "repo": "svc", "paths": []string{"."}})
	mustGitOK(t, g, ctx, map[string]any{"op": "commit", "repo": "svc", "message": "first"})
	// An amend whose message already carries both trailers repeats neither.
	first := gitLastCommit(t, g, ctx)
	mustGitOK(t, g, ctx, map[string]any{"op": "commit", "repo": "svc", "message": first["message"], "amend": true})
	c := gitLastCommit(t, g, ctx)
	if c["author"] != "Alice Liddell" || c["author_email"] != "alice@corp.example" {
		t.Errorf("author = %v <%v>, want the person", c["author"], c["author_email"])
	}
	if c["committer"] != "Release Bot" || c["committer_email"] != "bot@example.com" {
		t.Errorf("committer = %v <%v>, want the operator", c["committer"], c["committer_email"])
	}
	msg := c["message"].(string)
	if strings.Count(msg, "Loomcycle-Agent: coder") != 1 || strings.Count(msg, "Loomcycle-Run: run-git-1") != 1 {
		t.Errorf("message after an amend = %q, want each trailer once", msg)
	}

	// A tag records who published it: the operator, never the person.
	mustGitOK(t, g, ctx, map[string]any{"op": "tag_create", "repo": "svc", "tag": "v1", "message": "release"})
	r, err := git.PlainOpen(filepath.Join(root, "svc"))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := r.Tag("v1")
	if err != nil {
		t.Fatal(err)
	}
	tag, err := r.TagObject(ref.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if tag.Tagger.Name != "Release Bot" || tag.Tagger.Email != "bot@example.com" {
		t.Errorf("tagger = %s <%s>, want the operator", tag.Tagger.Name, tag.Tagger.Email)
	}
}

// In operator mode the person is nowhere: author and committer are one, and
// there is no agent trailer.
func TestGit_OperatorModeCommitHasNoAgentTrailer(t *testing.T) {
	root := realDir(t)
	g := &Git{AuthorName: "Release Bot", AuthorEmail: "bot@example.com"}
	ctx := aliceGitCtx(root)
	mustGitOK(t, g, ctx, map[string]any{"op": "init", "repo": "svc"})
	if err := os.WriteFile(filepath.Join(root, "svc", "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGitOK(t, g, ctx, map[string]any{"op": "add", "repo": "svc", "paths": []string{"."}})
	mustGitOK(t, g, ctx, map[string]any{"op": "commit", "repo": "svc", "message": "first"})
	c := gitLastCommit(t, g, ctx)
	if c["author"] != "Release Bot" || c["committer"] != "Release Bot" || strings.Contains(c["message"].(string), "Loomcycle-Agent") {
		t.Errorf("operator-mode commit = %v", c)
	}
}

func gitLastCommit(t *testing.T, g *Git, ctx context.Context) map[string]any {
	t.Helper()
	out := mustGitOK(t, g, ctx, map[string]any{"op": "log", "repo": "svc", "max": 1})
	return out["commits"].([]any)[0].(map[string]any)
}

// A git workspace's git_commit splits author and committer over the worker
// protocol.
func TestWorkspaceGitLocal_UserModeCommitIsByThePersonAndCommittedByTheOperator(t *testing.T) {
	forge := newWSForge(t)
	f, ctx := gitLocalRun(t, forge)
	f.tool.GitAuthor = userModeAuthor(aliceDirectory(), nil)
	ctx = tools.WithAgentName(ctx, "coder")
	f.mustOK(t, ctx, `{"op":"write","name":"app","path":"README.md","content":"changed\n"}`)
	f.mustOK(t, ctx, `{"op":"git_commit","name":"app","message":"change the readme","all":true}`)
	var log struct {
		Commits []struct {
			Author         string `json:"author"`
			AuthorEmail    string `json:"author_email"`
			Committer      string `json:"committer"`
			CommitterEmail string `json:"committer_email"`
			Message        string `json:"message"`
		}
	}
	decodeRes(t, f.call(t, ctx, `{"op":"git_log","name":"app","max":1}`), &log)
	if len(log.Commits) != 1 {
		t.Fatalf("log = %+v", log)
	}
	c := log.Commits[0]
	if c.Author != "Alice Liddell" || c.AuthorEmail != "alice@corp.example" {
		t.Errorf("author = %s <%s>, want the person", c.Author, c.AuthorEmail)
	}
	if c.Committer != "Loom Bot" || c.CommitterEmail != "bot@example.com" {
		t.Errorf("committer = %s <%s>, want the operator", c.Committer, c.CommitterEmail)
	}
	if strings.Count(c.Message, "Loomcycle-Agent: coder") != 1 {
		t.Errorf("message = %q, want one agent trailer", c.Message)
	}
}

// A worker whose protocol predates the split would drop the committer and
// write the person as both: the commit is refused before anything is sent.
func TestWorkspaceGitLocal_UserModeCommitIsRefusedOnAnOldWorker(t *testing.T) {
	forge := newWSForge(t)
	f, ctx := gitLocalRun(t, forge)
	f.tool.GitAuthor = userModeAuthor(aliceDirectory(), nil)
	old := f.h.AttachBareWorkerAt("old", nil, workspace.CommitterProtocolVersion-1)
	f.tool.Manager = lifecycle.New(f.h.D, movedStore{f.st, old}, lifecycle.Limits{MaxPerRun: 4}, nil)
	res := f.call(t, ctx, `{"op":"git_commit","name":"app","message":"x","all":true}`)
	if refusalClass(res) != workspace.ClassProtocolTooOld || !strings.Contains(res.Text, "git.author") {
		t.Fatalf("a user-mode commit on an old worker = %s, want %s naming git.author", res.Text, workspace.ClassProtocolTooOld)
	}
}
