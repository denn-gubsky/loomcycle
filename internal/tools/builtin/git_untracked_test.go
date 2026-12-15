package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// gitStatusPaths is status's files as path -> worktree state.
func gitStatusPaths(t *testing.T, g *Git, ctx context.Context) map[string]string {
	t.Helper()
	st := mustGitOK(t, g, ctx, map[string]any{"op": "status", "repo": "svc"})
	m := map[string]string{}
	files, _ := st["files"].([]any)
	for _, f := range files {
		e := f.(map[string]any)
		m[e["path"].(string)], _ = e["worktree"].(string)
	}
	return m
}

func writeGitFile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, "svc", rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGit_CommitUntrackedStagesNewFilesAndSkipsIgnoredOnes(t *testing.T) {
	root := realDir(t)
	g := &Git{AuthorName: "Release Bot", AuthorEmail: "bot@example.com"}
	ctx := gitCtx(root, false, tools.GitRemotePolicyValue{})
	mustGitOK(t, g, ctx, map[string]any{"op": "init", "repo": "svc"})
	writeGitFile(t, root, ".gitignore", "*.log\n")
	mustGitOK(t, g, ctx, map[string]any{"op": "add", "repo": "svc", "paths": []string{".gitignore"}})
	mustGitOK(t, g, ctx, map[string]any{"op": "commit", "repo": "svc", "message": "first"})

	writeGitFile(t, root, "new.txt", "new\n")
	writeGitFile(t, root, "debug.log", "noise\n")
	mustGitOK(t, g, ctx, map[string]any{"op": "commit", "repo": "svc", "message": "tracked only", "all": true, "allow_empty": true})
	if st := gitStatusPaths(t, g, ctx); st["new.txt"] == "" {
		t.Fatalf("all alone staged the new file; status = %v", st)
	}

	mustGitOK(t, g, ctx, map[string]any{"op": "commit", "repo": "svc", "message": "new files", "all": true, "untracked": true})
	if st := gitStatusPaths(t, g, ctx); len(st) != 0 {
		t.Fatalf("status after an untracked commit = %v, want clean (debug.log ignored)", st)
	}
	show := mustGitOK(t, g, ctx, map[string]any{"op": "show", "rev": "HEAD", "repo": "svc"})
	patch, _ := show["patch"].(string)
	if !strings.Contains(patch, "new.txt") || strings.Contains(patch, "debug.log") {
		t.Errorf("HEAD's patch = %q, want new.txt and not debug.log", patch)
	}
}

func TestGit_CommitUntrackedWithoutAllIsRefused(t *testing.T) {
	root := realDir(t)
	g := &Git{}
	ctx := gitCtx(root, false, tools.GitRemotePolicyValue{})
	mustGitOK(t, g, ctx, map[string]any{"op": "init", "repo": "svc"})
	writeGitFile(t, root, "new.txt", "new\n")
	wantGitClass(t, g, ctx, map[string]any{"op": "commit", "repo": "svc", "message": "x", "untracked": true}, "invalid_argument")
}
