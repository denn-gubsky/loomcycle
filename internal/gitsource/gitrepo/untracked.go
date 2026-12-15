package gitrepo

import (
	"bufio"
	"fmt"
	"io"
	"strings"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"

	"github.com/denn-gubsky/loomcycle/internal/gitsource"
)

// maxExcludeBytes bounds how much of .git/info/exclude is read. A real one
// is a few lines; the rest of a longer file is not read.
const maxExcludeBytes = 64 << 10

// stageUntracked stages every untracked file that is not ignored, as git
// add -A does, in one pass. The library's status already leaves out what a
// .gitignore at any depth ignores; it would read .git/info/exclude too, but
// through the guarded worktree, which refuses every path into .git, so that
// file is read here from the repository's own directory and handed over as
// w.Excludes.
//
// The status walk does not follow a symlink (its listing is Lstat's), so a
// link is staged as a link, never as what it points at, and nothing outside
// the worktree is read. The files are bounded before anything is staged:
// the status by the file limit, as everywhere, and the sum of their sizes
// by the byte limit. A file written by another process between the count
// and the add is staged unbounded; the workspace's disk quota still holds.
func (r *Repo) stageUntracked(w *git.Worktree) error {
	ex, err := r.infoExclude()
	if err != nil {
		return err
	}
	w.Excludes = append(w.Excludes, ex...)
	st, err := w.Status()
	if err != nil {
		return fmt.Errorf("status: %w", err)
	}
	if len(st) > r.maxFiles() {
		return r.tooManyFiles("the status")
	}
	var size int64
	untracked := 0
	for p, fs := range st {
		if fs.Worktree != git.Untracked {
			continue
		}
		fi, err := r.wt.Lstat(p)
		if err != nil {
			return fmt.Errorf("stage %s: %w", p, err)
		}
		untracked++
		if size += fi.Size(); size > r.maxBytes() {
			return fmt.Errorf("%w: the untracked files are over %d bytes", gitsource.ErrTooLarge, r.maxBytes())
		}
	}
	if untracked == 0 {
		return nil
	}
	// All walks the status again with w.Excludes and writes the index once;
	// staging file by file would rewrite the whole index per file.
	if err := w.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		return fmt.Errorf("stage untracked files: %w", err)
	}
	return nil
}

// infoExclude reads .git/info/exclude's patterns. A missing file, or one
// that is not a regular file (a symlink is not followed), holds none.
func (r *Repo) infoExclude() ([]gitignore.Pattern, error) {
	const name = git.GitDirName + "/info/exclude"
	fi, err := r.base.Lstat(name)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, nil
	}
	f, err := r.base.Open(name)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	defer func() { _ = f.Close() }()
	var ps []gitignore.Pattern
	sc := bufio.NewScanner(io.LimitReader(f, maxExcludeBytes))
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		ps = append(ps, gitignore.ParsePattern(line, nil))
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	return ps, nil
}
