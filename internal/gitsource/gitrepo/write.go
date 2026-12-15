package gitrepo

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	billyutil "github.com/go-git/go-billy/v5/util"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/index"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Signature is who made a commit, and when (zero is now).
type Signature struct {
	Name, Email string
	When        time.Time
}

// CommitOptions are Commit's.
type CommitOptions struct {
	Message           string // required, non-empty after trimming
	Author, Committer Signature
	All               bool // stage modified and deleted tracked files first
	// Untracked, with All, also stages new files, as git add -A does; what
	// a .gitignore (at any depth) or .git/info/exclude ignores stays out.
	// Without All it is refused.
	Untracked  bool
	AllowEmpty bool
	Amend      bool
	// Signer signs the commit; nil leaves it unsigned. It is handed the
	// commit's encoding without a signature and returns the signature
	// stored in its gpgsig header.
	Signer git.Signer
}

// CheckoutOptions are Checkout's. Exactly one of Branch, or Rev without
// Create, names the target.
type CheckoutOptions struct {
	Branch string
	// Rev is a detached checkout's revision, or with Create the new
	// branch's start point.
	Rev    string
	Create bool
	// Force discards local changes; Keep keeps index and worktree as they
	// are and moves HEAD only.
	Force bool
	Keep  bool
	// SparseDirs, when set, makes the checkout sparse: only the files under
	// these directories (or these paths themselves) are in the worktree;
	// the index keeps every file, the rest marked skip-worktree.
	SparseDirs []string
}

func (r *Repo) worktree() (*git.Worktree, error) {
	w, err := r.repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("worktree: %w", err)
	}
	return w, nil
}

// Add stages paths ("." or "" is everything not ignored). A deleted path is
// staged as a deletion.
func (r *Repo) Add(paths []string) error {
	specs, err := pathspecs(paths, true)
	if err != nil {
		return err
	}
	w, err := r.worktree()
	if err != nil {
		return err
	}
	if specs == nil {
		if err := w.AddWithOptions(&git.AddOptions{All: true}); err != nil {
			return fmt.Errorf("add: %w", err)
		}
		return nil
	}
	for _, p := range specs {
		if err := w.AddWithOptions(&git.AddOptions{Path: p}); err != nil {
			if errors.Is(err, index.ErrEntryNotFound) || os.IsNotExist(err) {
				return fmt.Errorf("%w: %s matches no file", ErrInvalidArgument, p)
			}
			return fmt.Errorf("add %s: %w", p, err)
		}
	}
	return nil
}

// Remove untracks the tracked files at paths and, unless cached, deletes
// them. A file with changes not committed is refused (ErrWorktreeDirty), as
// git rm refuses one, so nothing uncommitted is lost.
func (r *Repo) Remove(paths []string, cached bool) error {
	specs, err := pathspecs(paths, false)
	if err != nil {
		return err
	}
	idx, err := r.repo.Storer.Index()
	if err != nil {
		return fmt.Errorf("read the index: %w", err)
	}
	var matched []string
	kept := idx.Entries[:0:0]
	for _, e := range idx.Entries {
		if matchPaths(specs, e.Name) {
			matched = append(matched, e.Name)
			continue
		}
		kept = append(kept, e)
	}
	if len(matched) == 0 {
		return fmt.Errorf("%w: the paths match no tracked file", ErrInvalidArgument)
	}
	if !cached {
		st, err := r.status()
		if err != nil {
			return err
		}
		var dirty []string
		for _, p := range matched {
			if fs, ok := st[p]; ok && (fs.Staging != git.Unmodified || fs.Worktree == git.Modified) {
				dirty = append(dirty, p)
			}
		}
		if len(dirty) > 0 {
			return fmt.Errorf("%w: uncommitted changes in %s", ErrWorktreeDirty, listPaths(dirty))
		}
	}
	idx.Entries = kept
	if err := r.repo.Storer.SetIndex(idx); err != nil {
		return fmt.Errorf("write the index: %w", err)
	}
	if cached {
		return nil
	}
	for _, p := range matched {
		if err := treePath(p); err != nil {
			return err
		}
		if err := r.wt.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", p, err)
		}
		r.removeEmptyParents(p)
	}
	return nil
}

// removeEmptyParents removes the directories above p that are now empty, as
// git does after removing a file. Failure leaves an empty directory, which
// is harmless.
func (r *Repo) removeEmptyParents(p string) {
	for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
		entries, err := r.wt.ReadDir(dir)
		if err != nil || len(entries) > 0 {
			return
		}
		if r.wt.Remove(dir) != nil {
			return
		}
	}
}

// Move renames a tracked file in the worktree and the index.
func (r *Repo) Move(from, to string) error {
	src, err := cleanPath(from)
	if err != nil {
		return err
	}
	dst, err := cleanPath(to)
	if err != nil {
		return err
	}
	w, err := r.worktree()
	if err != nil {
		return err
	}
	if _, err := w.Move(src, dst); err != nil {
		switch {
		case errors.Is(err, git.ErrDestinationExists):
			return fmt.Errorf("%w: %s exists", ErrAlreadyExists, dst)
		case errors.Is(err, index.ErrEntryNotFound), os.IsNotExist(err):
			return fmt.Errorf("%w: %s is not a tracked file", ErrInvalidArgument, src)
		}
		return fmt.Errorf("move: %w", err)
	}
	return nil
}

// Restore discards changes at paths ("." is everything): staged restores
// the index from HEAD, worktree restores the files from the index, both does
// both (the files then match HEAD). Untracked files are not touched.
func (r *Repo) Restore(paths []string, staged, worktree bool) error {
	if !staged && !worktree {
		return fmt.Errorf("%w: restore needs staged or worktree", ErrInvalidArgument)
	}
	specs, err := pathspecs(paths, false)
	if err != nil {
		return err
	}
	head, err := r.headCommit()
	if err != nil {
		return err
	}
	src := side{}
	if staged && head != nil {
		if err := r.checkTree(head); err != nil {
			return err
		}
		if src, err = r.commitSide(head); err != nil {
			return err
		}
	}
	if staged {
		n, err := r.resetIndexPaths(src, specs)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: the paths match no tracked file", ErrInvalidArgument)
		}
	}
	if worktree {
		n, err := r.restoreWorktree(specs)
		if err != nil {
			return err
		}
		if n == 0 && !staged {
			return fmt.Errorf("%w: the paths match no tracked file", ErrInvalidArgument)
		}
	}
	return nil
}

// resetIndexPaths makes the index entries under specs those of src: what
// `git reset <rev> -- paths` does, without moving HEAD (the library's
// path-limited reset moves it). It returns how many paths matched on
// either side. An entry already equal is kept with its stat data.
func (r *Repo) resetIndexPaths(src side, specs []string) (int, error) {
	idx, err := r.repo.Storer.Index()
	if err != nil {
		return 0, fmt.Errorf("read the index: %w", err)
	}
	matched := map[string]bool{}
	// A path a sparse checkout left out stays out: its new entry keeps the
	// mark, or the missing file would read as deleted.
	skipped := map[string]bool{}
	entries := idx.Entries[:0:0]
	for _, e := range idx.Entries {
		if !matchPaths(specs, e.Name) {
			entries = append(entries, e)
			continue
		}
		matched[e.Name] = true
		skipped[e.Name] = skipped[e.Name] || e.SkipWorktree
		if s, ok := src[e.Name]; ok && e.Stage == mergedStage && s.hash == e.Hash && s.mode == e.Mode {
			entries = append(entries, e)
			delete(src, e.Name) // already there; not to be added again
		}
	}
	for name, s := range src {
		if !matchPaths(specs, name) {
			continue
		}
		matched[name] = true
		if s.mode == filemode.Dir {
			continue
		}
		entries = append(entries, &index.Entry{Name: name, Hash: s.hash, Mode: s.mode, SkipWorktree: skipped[name]})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Name != entries[j].Name {
			return entries[i].Name < entries[j].Name
		}
		return entries[i].Stage < entries[j].Stage
	})
	idx.Entries = entries
	if err := r.repo.Storer.SetIndex(idx); err != nil {
		return 0, fmt.Errorf("write the index: %w", err)
	}
	return len(matched), nil
}

// restoreWorktree writes the index's content over the tracked files under
// specs that differ from it. It returns how many index entries matched.
func (r *Repo) restoreWorktree(specs []string) (int, error) {
	idx, err := r.indexSide()
	if err != nil {
		return 0, err
	}
	st, err := r.status()
	if err != nil {
		return 0, err
	}
	n := 0
	for name, e := range idx {
		if !matchPaths(specs, name) {
			continue
		}
		n++
		fs, ok := st[name]
		if !ok || (fs.Worktree != git.Modified && fs.Worktree != git.Deleted) || e.mode == filemode.Submodule {
			continue
		}
		if err := r.writeBlob(name, e); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// writeBlob writes an entry's content at p. What is at p is removed first,
// so a link left there is replaced and never written through.
func (r *Repo) writeBlob(p string, e *sideEntry) error {
	if err := treePath(p); err != nil {
		return err
	}
	if err := r.wt.Remove(p); err != nil && !os.IsNotExist(err) {
		if err := billyutil.RemoveAll(r.wt, p); err != nil {
			return fmt.Errorf("replace %s: %w", p, err)
		}
	}
	if dir := path.Dir(p); dir != "." {
		if err := r.wt.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	blob, err := r.repo.BlobObject(e.hash)
	if err != nil {
		return fmt.Errorf("read blob %s: %w", e.hash, err)
	}
	rd, err := blob.Reader()
	if err != nil {
		return fmt.Errorf("read blob %s: %w", e.hash, err)
	}
	defer func() { _ = rd.Close() }()
	if e.mode == filemode.Symlink {
		target, err := io.ReadAll(io.LimitReader(rd, maxArgLen))
		if err != nil {
			return fmt.Errorf("read blob %s: %w", e.hash, err)
		}
		if err := r.wt.Symlink(string(target), p); err != nil {
			return fmt.Errorf("write %s: %w", p, err)
		}
		return nil
	}
	perm := os.FileMode(0o644)
	if e.mode == filemode.Executable {
		perm = 0o755
	}
	f, err := r.wt.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	if _, err := io.Copy(f, rd); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", p, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	return nil
}

// Reset moves the current branch to rev ("" is HEAD): soft keeps index and
// worktree, mixed ("" too) resets the index, hard resets both. With paths
// (mixed only) it resets those index entries to rev's and moves nothing.
func (r *Repo) Reset(mode, rev string, paths []string) error {
	var m git.ResetMode
	switch mode {
	case "soft":
		m = git.SoftReset
	case "mixed", "":
		m = git.MixedReset
	case "hard":
		m = git.HardReset
	default:
		return fmt.Errorf("%w: reset mode must be soft, mixed or hard", ErrInvalidArgument)
	}
	if rev == "" {
		rev = "HEAD"
	}
	if len(paths) > 0 {
		if m != git.MixedReset {
			return fmt.Errorf("%w: paths go only with a mixed reset", ErrInvalidArgument)
		}
		specs, err := pathspecs(paths, false)
		if err != nil {
			return err
		}
		src := side{}
		head, err := r.headCommit()
		if err != nil {
			return err
		}
		// An unborn HEAD resets the paths to nothing: unstages them.
		if rev != "HEAD" || head != nil {
			c, err := r.resolveCommit(rev)
			if err != nil {
				return err
			}
			if err := r.checkTree(c); err != nil {
				return err
			}
			if src, err = r.commitSide(c); err != nil {
				return err
			}
		}
		_, err = r.resetIndexPaths(src, specs)
		return err
	}
	c, err := r.resolveCommit(rev)
	if err != nil {
		return err
	}
	// Even a soft reset is checked: what HEAD names, status and diff expand.
	if err := r.checkTree(c); err != nil {
		return err
	}
	return r.keepHead(func() error {
		if m == git.HardReset {
			return r.hardReset(c.Hash)
		}
		w, err := r.worktree()
		if err != nil {
			return err
		}
		if err := w.Reset(&git.ResetOptions{Commit: c.Hash, Mode: m}); err != nil {
			return fmt.Errorf("reset: %w", err)
		}
		if m == git.SoftReset {
			return nil
		}
		return r.syncSkipped(c)
	})
}

// hardReset moves HEAD (its branch, or HEAD itself when detached) to commit
// and makes the index and the tracked files match it, as `git reset --hard`
// does. The library's hard reset also deletes every untracked file, which
// git never does and which would lose an agent's new work; so this is a
// mixed reset, then the files tracked before and not now are removed and
// the tracked ones are written from the index. An untracked file at a path
// the commit has is written over, as git does. A directory left at a path
// no longer tracked, a submodule's checkout above all, is left where it is,
// as git leaves it; a file of the commit where a submodule's checkout is
// refuses the reset (ErrWorktreeDirty), as writing it would delete the
// submodule's files. What is removed is decided before anything is, so a
// refusal leaves the files as they were. The caller has checked the
// commit's tree and restores HEAD if this fails (keepHead).
func (r *Repo) hardReset(commit plumbing.Hash) error {
	before, err := r.indexSide()
	if err != nil {
		return err
	}
	w, err := r.worktree()
	if err != nil {
		return err
	}
	if err := w.Reset(&git.ResetOptions{Commit: commit, Mode: git.MixedReset}); err != nil {
		return fmt.Errorf("reset: %w", err)
	}
	target, err := r.repo.CommitObject(commit)
	if err != nil {
		return fmt.Errorf("reset: %w", err)
	}
	if err := r.syncSkipped(target); err != nil {
		return err
	}
	after, err := r.indexSide()
	if err != nil {
		return err
	}
	var gone []string
	for p, e := range before {
		a, kept := after[p]
		if kept && (e.mode != filemode.Submodule || a.mode == filemode.Submodule) {
			continue
		}
		if err := treePath(p); err != nil {
			return err
		}
		full, err := r.nonEmptyDir(p)
		if err != nil {
			return err
		}
		switch {
		case full && kept:
			return fmt.Errorf("%w: %s holds a submodule's files, where the commit has a file", ErrWorktreeDirty, p)
		case full, kept:
			continue
		}
		gone = append(gone, p)
	}
	sort.Strings(gone)
	for _, p := range gone {
		if err := r.wt.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", p, err)
		}
		r.removeEmptyParents(p)
	}
	_, err = r.restoreWorktree(nil)
	return err
}

// nonEmptyDir reports whether p is a directory, not a link, with anything
// in it.
func (r *Repo) nonEmptyDir(p string) (bool, error) {
	fi, err := r.wt.Lstat(p)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", p, err)
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return false, nil
	}
	entries, err := r.wt.ReadDir(p)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", p, err)
	}
	return len(entries) > 0, nil
}

func signature(s Signature, role string) (*object.Signature, error) {
	if strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.Email) == "" {
		return nil, fmt.Errorf("%w: the %s's name and email are required", ErrInvalidArgument, role)
	}
	if strings.ContainsAny(s.Name+s.Email, "<>\n\r\x00") {
		return nil, fmt.Errorf("%w: the %s's name or email has <, > or a line break", ErrInvalidArgument, role)
	}
	when := s.When
	if when.IsZero() {
		when = time.Now()
	}
	return &object.Signature{Name: s.Name, Email: s.Email, When: when}, nil
}

// Commit records the index as a new commit on HEAD and returns its hash.
// Author and committer are always given: the library would otherwise read
// them from the user's and the system's git config.
func (r *Repo) Commit(o CommitOptions) (string, error) {
	if strings.TrimSpace(o.Message) == "" {
		return "", fmt.Errorf("%w: a commit message is required", ErrInvalidArgument)
	}
	if o.Untracked && !o.All {
		return "", fmt.Errorf("%w: untracked stages new files on top of all; pass all too", ErrInvalidArgument)
	}
	author, err := signature(o.Author, "author")
	if err != nil {
		return "", err
	}
	committer, err := signature(o.Committer, "committer")
	if err != nil {
		return "", err
	}
	w, err := r.worktree()
	if err != nil {
		return "", err
	}
	if o.Amend {
		head, err := r.headCommit()
		if err != nil {
			return "", err
		}
		if head == nil {
			return "", fmt.Errorf("%w: there is no commit to amend", ErrInvalidArgument)
		}
	}
	// The library refuses All with Amend; staging first does the same thing
	// and allows both.
	if o.All {
		st, err := r.status()
		if err != nil {
			return "", err
		}
		for p, fs := range st {
			if fs.Worktree != git.Modified && fs.Worktree != git.Deleted {
				continue
			}
			if _, err := w.Add(p); err != nil {
				return "", fmt.Errorf("stage %s: %w", p, err)
			}
		}
		if o.Untracked {
			if err := r.stageUntracked(w); err != nil {
				return "", err
			}
		}
	}
	h, err := w.Commit(o.Message, &git.CommitOptions{
		Author:    author,
		Committer: committer,
		// Amending only the message is a commit with the parent's tree.
		AllowEmptyCommits: o.AllowEmpty || o.Amend,
		Amend:             o.Amend,
		Signer:            o.Signer,
	})
	if errors.Is(err, git.ErrEmptyCommit) {
		return "", fmt.Errorf("%w: no changes are staged", ErrNothingToCommit)
	}
	if err != nil {
		return "", fmt.Errorf("commit: %w", err)
	}
	return h.String(), nil
}

// checkSwitch refuses a move of the worktree to target that would lose
// work: any uncommitted change to a tracked file, staged or not, and any
// untracked file the target would write over. The library's own check
// looks only at unstaged changes, after it has already moved HEAD, and its
// reset discards staged ones; this is stricter than git, which carries a
// change across a switch that does not touch its file.
func (r *Repo) checkSwitch(target *object.Commit) error {
	st, err := r.status()
	if err != nil {
		return err
	}
	tree, err := target.Tree()
	if err != nil {
		return fmt.Errorf("read the target tree: %w", err)
	}
	var changed, clobbered []string
	for p, fs := range st {
		if fs.Worktree == git.Untracked {
			if collides(tree, p) {
				clobbered = append(clobbered, p)
			}
			continue
		}
		if fs.Staging != git.Unmodified || fs.Worktree != git.Unmodified {
			changed = append(changed, p)
		}
	}
	if len(changed) > 0 {
		return fmt.Errorf("%w: uncommitted changes in %s", ErrWorktreeDirty, listPaths(changed))
	}
	if len(clobbered) > 0 {
		return fmt.Errorf("%w: untracked files would be overwritten: %s", ErrWorktreeDirty, listPaths(clobbered))
	}
	return nil
}

// collides reports whether tree has something at p, or a file where p's
// directory would be.
func collides(tree *object.Tree, p string) bool {
	if _, err := tree.FindEntry(p); err == nil {
		return true
	}
	for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
		if e, err := tree.FindEntry(dir); err == nil && e.Mode != filemode.Dir {
			return true
		}
	}
	return false
}

// listPaths names at most a few paths for an error.
func listPaths(ps []string) string {
	sort.Strings(ps)
	const show = 5
	if len(ps) > show {
		return strings.Join(ps[:show], ", ") + fmt.Sprintf(" and %d more", len(ps)-show)
	}
	return strings.Join(ps, ", ")
}

// Checkout switches to a branch, creates one, or detaches HEAD at a
// revision.
func (r *Repo) Checkout(o CheckoutOptions) error {
	if o.Force && o.Keep {
		return fmt.Errorf("%w: force and keep do not go together", ErrInvalidArgument)
	}
	if (o.Branch == "") == (o.Rev == "" || o.Create) {
		return fmt.Errorf("%w: name a branch, or a revision without create", ErrInvalidArgument)
	}
	var sparse []string
	var before side
	if len(o.SparseDirs) > 0 {
		if o.Keep {
			return fmt.Errorf("%w: a sparse checkout does not go with keep", ErrInvalidArgument)
		}
		for _, d := range o.SparseDirs {
			c, err := cleanPath(d)
			if err != nil {
				return err
			}
			sparse = append(sparse, c)
		}
		// What the index held before, to tell a file the checkout leaves
		// stale from one with local changes; see applySparse.
		var err error
		if before, err = r.indexSide(); err != nil {
			return err
		}
	}
	var target *object.Commit
	var branch plumbing.ReferenceName
	var err error
	switch {
	case o.Branch != "":
		if err := validBranchName(o.Branch); err != nil {
			return err
		}
		branch = plumbing.NewBranchReferenceName(o.Branch)
		_, rerr := r.repo.Reference(branch, false)
		if o.Create {
			if rerr == nil {
				return fmt.Errorf("%w: branch %s exists", ErrAlreadyExists, o.Branch)
			}
			start := o.Rev
			if start == "" {
				start = "HEAD"
			}
			if target, err = r.resolveCommit(start); err != nil {
				return err
			}
		} else {
			if rerr != nil {
				return fmt.Errorf("%w: no branch %s", ErrInvalidRevision, o.Branch)
			}
			if target, err = r.resolveCommit(branch.String()); err != nil {
				return err
			}
		}
	default:
		if target, err = r.resolveCommit(o.Rev); err != nil {
			return err
		}
	}
	if err := r.checkTree(target); err != nil {
		return err
	}
	if !o.Force && !o.Keep {
		if err := r.checkSwitch(target); err != nil {
			return err
		}
	}
	w, err := r.worktree()
	if err != nil {
		return err
	}
	err = r.keepHead(func() error {
		if branch != "" && o.Create {
			if err := r.repo.Storer.SetReference(plumbing.NewHashReference(branch, target.Hash)); err != nil {
				return fmt.Errorf("create branch: %w", err)
			}
		}
		if o.Force {
			// The library's forced checkout is its hard reset, which deletes
			// untracked files; HEAD is moved here and hardReset does the rest.
			head := plumbing.NewHashReference(plumbing.HEAD, target.Hash)
			if branch != "" {
				head = plumbing.NewSymbolicReference(plumbing.HEAD, branch)
			}
			if err := r.repo.Storer.SetReference(head); err != nil {
				return fmt.Errorf("checkout: %w", err)
			}
			if err := r.hardReset(target.Hash); err != nil {
				return err
			}
			return r.applySparse(sparse, before)
		}
		opts := &git.CheckoutOptions{Keep: o.Keep}
		for _, d := range sparse {
			// The library keeps an entry when its name starts with a pattern,
			// so "src" alone would keep "src2/x".
			opts.SparseCheckoutDirectories = append(opts.SparseCheckoutDirectories, d+"/")
		}
		if branch != "" {
			opts.Branch = branch
		} else {
			opts.Hash = target.Hash
		}
		if err := w.Checkout(opts); err != nil {
			return fmt.Errorf("checkout: %w", err)
		}
		if err := r.syncSkipped(target); err != nil {
			return err
		}
		return r.applySparse(sparse, before)
	})
	if err != nil && branch != "" && o.Create {
		// The branch did not exist before (checked above).
		_ = r.repo.Storer.RemoveReference(branch)
	}
	return err
}

// syncSkipped makes the index's skip-worktree entries those of target. The
// library leaves such an entry out of every comparison, so a reset or a
// checkout keeps its old content (or keeps it when target has none), and
// the index would then hold changes nobody staged. Every path here that
// resets the index to a commit calls this after the library has.
//
// A sparse checkout's directories are not remembered, as git remembers them
// in .git/info/sparse-checkout: a later checkout, reset or merge keeps the
// marks of the entries it leaves, but writes a file it adds wherever it is.
func (r *Repo) syncSkipped(target *object.Commit) error {
	idx, err := r.repo.Storer.Index()
	if err != nil {
		return fmt.Errorf("read the index: %w", err)
	}
	var tree *object.Tree
	changed := false
	kept := idx.Entries[:0:0]
	for _, e := range idx.Entries {
		if !e.SkipWorktree || e.Stage != mergedStage {
			kept = append(kept, e)
			continue
		}
		if tree == nil {
			if tree, err = target.Tree(); err != nil {
				return fmt.Errorf("read the tree of %s: %w", target.Hash, err)
			}
		}
		te, err := tree.FindEntry(e.Name)
		if err != nil || te.Mode == filemode.Dir {
			changed = true // target has no file there: the entry goes
			continue
		}
		if te.Hash != e.Hash || te.Mode != e.Mode {
			e.Hash, e.Mode = te.Hash, te.Mode
			changed = true
		}
		kept = append(kept, e)
	}
	if !changed {
		return nil
	}
	idx.Entries = kept
	if err := r.repo.Storer.SetIndex(idx); err != nil {
		return fmt.Errorf("write the index: %w", err)
	}
	return nil
}

// applySparse makes the worktree hold only the tracked files under dirs
// (nothing to do when dirs is empty). The library marks the other index
// entries skip-worktree but writes and removes only what the checkout
// changed, so a file it left in place is removed here, and a file under
// dirs that an earlier sparse checkout skipped is written. A file at a
// skipped path is removed only when its content is the index's, or the
// index's before the checkout: anything else is someone's work, and stays.
// A submodule's entry is left alone.
func (r *Repo) applySparse(dirs []string, before side) error {
	if len(dirs) == 0 {
		return nil
	}
	idx, err := r.repo.Storer.Index()
	if err != nil {
		return fmt.Errorf("read the index: %w", err)
	}
	var write, remove []*index.Entry
	for _, e := range idx.Entries {
		if e.Mode == filemode.Submodule || e.Stage != mergedStage {
			continue
		}
		keep := matchPaths(dirs, e.Name)
		if keep && e.SkipWorktree {
			write = append(write, e)
		}
		if !keep {
			remove = append(remove, e)
		}
		e.SkipWorktree = !keep
	}
	if err := r.repo.Storer.SetIndex(idx); err != nil {
		return fmt.Errorf("write the index: %w", err)
	}
	for _, e := range remove {
		if err := treePath(e.Name); err != nil {
			return err
		}
		we, err := r.readWorktreeFile(e.Name)
		if err != nil {
			return err
		}
		if we == nil {
			continue
		}
		if old := before[e.Name]; we.hash != e.Hash && (old == nil || we.hash != old.hash) {
			continue
		}
		if err := r.wt.Remove(e.Name); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", e.Name, err)
		}
		r.removeEmptyParents(e.Name)
	}
	for _, e := range write {
		if _, err := r.wt.Lstat(e.Name); err == nil {
			continue // something is there already; status shows how it differs
		}
		if err := r.writeBlob(e.Name, &sideEntry{hash: e.Hash, mode: e.Mode}); err != nil {
			return err
		}
	}
	return nil
}

// BranchCreate creates a branch at rev ("" is HEAD).
func (r *Repo) BranchCreate(name, rev string) error {
	if err := validBranchName(name); err != nil {
		return err
	}
	ref := plumbing.NewBranchReferenceName(name)
	if _, err := r.repo.Reference(ref, false); err == nil {
		return fmt.Errorf("%w: branch %s exists", ErrAlreadyExists, name)
	}
	if rev == "" {
		rev = "HEAD"
	}
	c, err := r.resolveCommit(rev)
	if err != nil {
		return err
	}
	if err := r.repo.Storer.SetReference(plumbing.NewHashReference(ref, c.Hash)); err != nil {
		return fmt.Errorf("create branch: %w", err)
	}
	return nil
}

// BranchDelete deletes a branch. The current branch is refused, and without
// force so is one whose commits HEAD does not contain.
func (r *Repo) BranchDelete(name string, force bool) error {
	if err := validBranchName(name); err != nil {
		return err
	}
	ref := plumbing.NewBranchReferenceName(name)
	br, err := r.repo.Reference(ref, true)
	if err != nil {
		return fmt.Errorf("%w: no branch %s", ErrInvalidArgument, name)
	}
	current, err := r.currentBranch()
	if err != nil {
		return err
	}
	if current == ref {
		return fmt.Errorf("%w: %s is the current branch", ErrInvalidArgument, name)
	}
	if !force {
		merged := false
		head, err := r.headCommit()
		if err != nil {
			return err
		}
		if head != nil {
			bc, err := r.repo.CommitObject(br.Hash())
			if err != nil {
				return fmt.Errorf("read the branch's commit: %w", err)
			}
			if bc.Hash == head.Hash {
				merged = true
			} else if merged, err = bc.IsAncestor(head); err != nil {
				return fmt.Errorf("check the branch is merged: %w", err)
			}
		}
		if !merged {
			return fmt.Errorf("%w: branch %s is not fully merged into HEAD; delete it with force", ErrInvalidArgument, name)
		}
	}
	if err := r.repo.Storer.RemoveReference(ref); err != nil {
		return fmt.Errorf("delete branch: %w", err)
	}
	if err := r.repo.DeleteBranch(name); err != nil && !errors.Is(err, git.ErrBranchNotFound) {
		return fmt.Errorf("delete branch config: %w", err)
	}
	return nil
}

// MergeFF fast-forwards the current branch (or a detached HEAD) to rev and
// returns HEAD's hash. A rev HEAD already contains changes nothing.
func (r *Repo) MergeFF(rev string) (string, error) {
	target, err := r.resolveCommit(rev)
	if err != nil {
		return "", err
	}
	return r.mergeFF(target)
}

func (r *Repo) mergeFF(target *object.Commit) (string, error) {
	head, err := r.headCommit()
	if err != nil {
		return "", err
	}
	if head != nil {
		if head.Hash == target.Hash {
			return head.Hash.String(), nil
		}
		contained, err := target.IsAncestor(head)
		if err != nil {
			return "", fmt.Errorf("merge: %w", err)
		}
		if contained {
			return head.Hash.String(), nil
		}
		ff, err := head.IsAncestor(target)
		if err != nil {
			return "", fmt.Errorf("merge: %w", err)
		}
		if !ff {
			return "", fmt.Errorf("%w: HEAD and %s have diverged", ErrNotFastForward, target.Hash)
		}
	}
	if err := r.checkTree(target); err != nil {
		return "", err
	}
	if err := r.checkSwitch(target); err != nil {
		return "", err
	}
	w, err := r.worktree()
	if err != nil {
		return "", err
	}
	err = r.keepHead(func() error {
		if head == nil {
			// An unborn branch has no ref for the reset to move: create it.
			branch, err := r.currentBranch()
			if err != nil {
				return err
			}
			if branch == "" {
				return fmt.Errorf("%w: HEAD names no branch", ErrInvalidArgument)
			}
			if err := r.repo.Storer.SetReference(plumbing.NewHashReference(branch, target.Hash)); err != nil {
				return fmt.Errorf("merge: %w", err)
			}
		}
		// A merge reset moves HEAD's branch and rewrites what differs; the
		// check above made sure nothing of the agent's is among it.
		if err := w.Reset(&git.ResetOptions{Commit: target.Hash, Mode: git.MergeReset}); err != nil {
			return fmt.Errorf("merge: %w", err)
		}
		// Inside keepHead: a failure here must not leave HEAD moved.
		return r.syncSkipped(target)
	})
	if err != nil {
		return "", err
	}
	return target.Hash.String(), nil
}

// Clean removes the untracked files that are not ignored, or with dryRun
// only lists them. Without dirs a file in a directory holding nothing
// tracked is left, as git clean without -d leaves it; with dirs it is
// removed, and then the directories that removal emptied, deepest first.
// No directory is ever removed with what is in it, so an ignored file keeps
// its directory, and a nested repository (a directory holding a .git) is
// left alone entirely: its files, uncommitted work included, are never
// listed. The result is the files, sorted, then the emptied directories
// with a trailing "/"; a dry run returns exactly what a real run removes.
func (r *Repo) Clean(dirs, dryRun bool) ([]string, error) {
	st, err := r.status()
	if err != nil {
		return nil, err
	}
	idx, err := r.indexSide()
	if err != nil {
		return nil, err
	}
	tracked := map[string]bool{}
	for name := range idx {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			tracked[dir] = true
		}
	}
	nested := map[string]bool{}
	// inNestedRepo reports whether a directory above p holds a .git. An
	// unreadable one counts as nested: what cannot be checked is kept.
	inNestedRepo := func(p string) bool {
		for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
			has, ok := nested[dir]
			if !ok {
				_, err := r.wt.Lstat(dir + "/" + git.GitDirName)
				has = err == nil || !os.IsNotExist(err)
				nested[dir] = has
			}
			if has {
				return true
			}
		}
		return false
	}
	// Status leaves ignored files out: they are never among these.
	var files []string
	for p, fs := range st {
		if fs.Worktree != git.Untracked {
			continue
		}
		if err := treePath(p); err != nil {
			return nil, err
		}
		if !dirs && !tracked[path.Dir(p)] && path.Dir(p) != "." {
			continue // in a directory holding nothing tracked
		}
		if inNestedRepo(p) {
			continue
		}
		files = append(files, p)
	}
	sort.Strings(files)
	var emptied []string
	if dirs {
		if emptied, err = r.emptiedDirs(files, tracked); err != nil {
			return nil, err
		}
	}
	out := append([]string(nil), files...)
	for _, d := range emptied {
		out = append(out, d+"/")
	}
	if dryRun {
		return out, nil
	}
	for _, p := range files {
		if err := r.wt.Remove(p); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("remove %s: %w", p, err)
		}
	}
	// Remove takes only an empty directory, so one that gained an entry
	// since it was listed fails rather than losing it.
	for _, d := range emptied {
		if err := r.wt.Remove(d); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("remove %s: %w", d, err)
		}
	}
	return out, nil
}

// emptiedDirs is the directories above files that would hold nothing once
// files are removed, deepest first: each one's entries are all among the
// files or the directories already found emptied. A directory holding a
// tracked path is never one.
func (r *Repo) emptiedDirs(files []string, tracked map[string]bool) ([]string, error) {
	gone := map[string]bool{}
	cand := map[string]bool{}
	for _, f := range files {
		gone[f] = true
		for dir := path.Dir(f); dir != "." && !tracked[dir]; dir = path.Dir(dir) {
			cand[dir] = true
		}
	}
	order := make([]string, 0, len(cand))
	for d := range cand {
		order = append(order, d)
	}
	sort.Slice(order, func(i, j int) bool {
		di, dj := strings.Count(order[i], "/"), strings.Count(order[j], "/")
		if di != dj {
			return di > dj
		}
		return order[i] < order[j]
	})
	var out []string
	for _, d := range order {
		entries, err := r.wt.ReadDir(d)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("read %s: %w", d, err)
		}
		empty := true
		for _, e := range entries {
			if !gone[d+"/"+e.Name()] {
				empty = false
				break
			}
		}
		if empty {
			gone[d] = true
			out = append(out, d)
		}
	}
	return out, nil
}
