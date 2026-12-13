package builtin

// document_sync_git_repo.go — RFC IC P2: the git side of a sync. A binding of
// kind git names a file (or, for a folder binding, a directory) on one branch of
// the repository its source declares. A sync works in a scratch clone of its
// own, outside every volume, and reaches the remote only through Git.RunNetwork
// (git_network.go): the operator's git host lists, the URL check, fetch or push
// asked on git:<host>/<path> for the binding's subject, a credential resolved
// for that subject and that URL only, the slots, the byte caps, and a git_<op>
// audit line per attempt.
//
// FULL-DEPTH CLONES. RFC IC P0 measured that a push from a depth-1 clone the
// remote has moved past is reported as fetch_failed (go-git's fast-forward check
// walks past the shallow boundary), not push_rejected. The sync clones the
// bound branch whole, so a rejected push is reported as one and the recovery
// below can run: fetch, reset hard to the remote's branch, check that the files
// the sync read have not changed there, write again, push again; a bounded
// number of times. A remote that changed a file the sync read is not written
// over: the sync stops and says so.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-git/v5/plumbing"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fsops"
	"github.com/denn-gubsky/loomcycle/internal/gitsource/gitrepo"
	"github.com/denn-gubsky/loomcycle/internal/gitsource/rootbilly"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	// gitSyncPushAttempts bounds the push, fetch, reset and write-again loop.
	gitSyncPushAttempts = 3
	// gitSyncMaxFileBytes is the largest file a sync reads or writes when the
	// git source config sets no per-file cap.
	gitSyncMaxFileBytes = 5 << 20
	// gitSyncTrailer names the binding in each commit a sync makes.
	gitSyncTrailer = "Loomcycle-Sync"
	// gitSyncACLHolder names whose rules a git:<host>/<path> refusal quotes.
	gitSyncACLHolder = "the binding's subject"
)

// gitSyncRef is a git binding's remote reference: a branch and a path in the
// source's repository. For a folder binding the path is a directory ("" is the
// repository's top).
type gitSyncRef struct {
	Branch string
	Path   string
}

func (r gitSyncRef) String() string { return r.Branch + ":" + r.Path }

// parseGitSyncRef reads "[<repository>#]<branch>:<path>" (RFC IC 3.5). A
// repository given must be the source's own: the reference chooses a file, never
// another repository. A path is relative, with no "." or ".." segment and no
// .git segment; a document's path names a file, a folder's a directory.
func parseGitSyncRef(ref, repoURL string, folder bool) (gitSyncRef, error) {
	ref = strings.TrimSpace(ref)
	if repo, rest, ok := strings.Cut(ref, "#"); ok {
		if strings.TrimSuffix(repo, "/") != strings.TrimSuffix(repoURL, "/") {
			return gitSyncRef{}, fmt.Errorf("remote_ref names the repository %q, but this source's repository is %q", repo, repoURL)
		}
		ref = rest
	}
	branch, p, ok := strings.Cut(ref, ":")
	if !ok || branch == "" {
		return gitSyncRef{}, fmt.Errorf("remote_ref must be <branch>:<path> (e.g. main:docs/guide.md), got %q", ref)
	}
	if strings.ContainsAny(branch, " \t\n~^:?*[\\") || strings.Contains(branch, "..") || strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "refs/") {
		return gitSyncRef{}, fmt.Errorf("remote_ref's branch %q is not a branch name", branch)
	}
	p = strings.TrimSpace(p)
	if folder {
		p = strings.Trim(p, "/")
	} else if p == "" || strings.HasSuffix(p, "/") {
		return gitSyncRef{}, fmt.Errorf("remote_ref's path must name a file (e.g. %s:docs/guide.md)", branch)
	}
	if p != "" {
		if strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") || len(p) > 1024 {
			return gitSyncRef{}, fmt.Errorf("remote_ref's path %q must be relative to the repository's top", p)
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") {
				return gitSyncRef{}, fmt.Errorf("remote_ref's path %q may not hold an empty, \".\", \"..\" or .git segment", p)
			}
		}
	}
	return gitSyncRef{Branch: branch, Path: p}, nil
}

// errGitSyncRemoteMoved is a push that kept being refused because the remote
// changed a file the sync had read: the sync stops rather than write over it.
var errGitSyncRemoteMoved = errors.New("the remote changed the file during the sync")

// gitSyncSession is one scratch clone of a bound branch, acting as a binding's
// subject.
type gitSyncSession struct {
	git    *Git
	ds     config.DocumentSource
	ctx    context.Context // the binding's subject, no agent
	acl    *authz.Effective
	event  audit.Event
	branch string
	dir    string
	wt     billy.Filesystem
	repo   *gitrepo.Repo
}

// gitSyncFailure is a git step that did not work: its class (the Git tool's)
// and whether a person has to give the binding a working credential again.
type gitSyncFailure struct {
	Class, Detail string
	Reauth        bool
}

func (f *gitSyncFailure) Error() string {
	if f.Detail == "" {
		return f.Class
	}
	return f.Class + ": " + f.Detail
}

func gitSyncFail(e *GitNetworkError) *gitSyncFailure {
	if e == nil {
		return nil
	}
	reauth := e.Class == "auth_failed" || e.Class == "credential_unresolvable" || e.Class == "credential_url_not_allowed"
	return &gitSyncFailure{Class: e.Class, Detail: e.Detail, Reauth: reauth}
}

// openGitSession clones branch of the source's repository into a scratch
// directory, acting as actor with acl. The caller closes it.
func openGitSession(ctx context.Context, g *Git, ds config.DocumentSource, actor syncActor, acl *authz.Effective, target, branch string) (*gitSyncSession, *gitSyncFailure) {
	if g == nil {
		return nil, &gitSyncFailure{Class: "git_network_disabled", Detail: "this server has no git network (LOOMCYCLE_GIT_SOURCE_HOSTS)"}
	}
	// The subject's identity, and no agent: an agent-scoped credential is not
	// the subject's (RFC IC Q11).
	actx := tools.WithAgentName(actor.context(ctx), "")
	s := &gitSyncSession{git: g, ds: ds, ctx: actx, acl: acl, branch: branch,
		event: audit.Event{
			ActorTenant: actor.TenantID, ActorSubject: actor.Subject, TargetTenant: actor.TenantID,
			TargetName: target, GitRunID: tools.RunID(ctx),
		}}
	dir, err := os.MkdirTemp("", "loomcycle-docsync-")
	if err != nil {
		return nil, &gitSyncFailure{Class: "git_failed", Detail: "scratch directory"}
	}
	s.dir = dir
	if err := os.Mkdir(filepath.Join(dir, "repo"), 0o700); err != nil {
		s.close()
		return nil, &gitSyncFailure{Class: "git_failed", Detail: "scratch directory"}
	}
	vfs, err := fsops.OpenVolumeFS(dir, "")
	if err == nil {
		s.wt, err = rootbilly.New(vfs, "repo")
	}
	if err != nil {
		s.close()
		return nil, &gitSyncFailure{Class: "git_failed", Detail: "scratch clone"}
	}
	if f := s.run("clone", func(ctx context.Context, n gitrepo.Network) ([]gitrepo.RefUpdate, error) {
		r, err := gitrepo.Clone(ctx, s.wt, n, gitrepo.CloneOptions{Branch: branch, SingleBranch: true, Limits: g.limits()})
		s.repo = r
		return nil, err
	}); f != nil {
		s.close()
		return nil, f
	}
	return s, nil
}

// run is one network operation through the shared core.
func (s *gitSyncSession) run(op string, fn func(context.Context, gitrepo.Network) ([]gitrepo.RefUpdate, error)) *gitSyncFailure {
	ev := s.event
	ev.TS = time.Now().UTC()
	return gitSyncFail(s.git.RunNetwork(s.ctx, GitNetworkCall{
		Op: op, URL: s.ds.Config.BaseURL, Credential: s.ds.Config.APIKeyEnv,
		ACL: s.acl, ACLHolder: gitSyncACLHolder, Event: ev,
	}, fn))
}

func (s *gitSyncSession) close() {
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

func (s *gitSyncSession) maxFileBytes() int64 {
	if s.git.Source != nil && s.git.Source.MaxFileBytes > 0 {
		return s.git.Source.MaxFileBytes
	}
	return gitSyncMaxFileBytes
}

// gitBlobID is the id git gives a file's content.
func gitBlobID(b []byte) string {
	return plumbing.ComputeHash(plumbing.BlobObject, b).String()
}

// read returns a file of the checked-out branch: its text and blob id. A file
// that is not there is ok=false. Only a regular UTF-8 file under the size cap is
// read; a link, a directory or anything else is refused.
func (s *gitSyncSession) read(p string) (text, blob string, ok bool, err error) {
	fi, err := s.wt.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if !fi.Mode().IsRegular() {
		return "", "", false, fmt.Errorf("%s is not a regular file", p)
	}
	if fi.Size() > s.maxFileBytes() {
		return "", "", false, fmt.Errorf("%s is %d bytes, over the %d a sync reads", p, fi.Size(), s.maxFileBytes())
	}
	f, err := s.wt.Open(p)
	if err != nil {
		return "", "", false, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, s.maxFileBytes()+1))
	if err != nil {
		return "", "", false, err
	}
	if !utf8.Valid(b) {
		return "", "", false, fmt.Errorf("%s is not UTF-8 text", p)
	}
	return string(b), gitBlobID(b), true, nil
}

// listMarkdown lists the .md files at and under dir ("" is the top), relative
// to the repository's top, sorted. Links and other non-regular files are left
// out, and so is .git.
func (s *gitSyncSession) listMarkdown(dir string) ([]string, error) {
	var out []string
	var walk func(d string) error
	walk = func(d string) error {
		ents, err := s.wt.ReadDir(d)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, e := range ents {
			p := path.Join(d, e.Name())
			switch {
			case e.IsDir() && strings.EqualFold(e.Name(), ".git"):
			case e.IsDir():
				if err := walk(p); err != nil {
					return err
				}
			case e.Mode().IsRegular() && strings.HasSuffix(e.Name(), ".md"):
				out = append(out, strings.TrimPrefix(p, "/"))
			}
		}
		return nil
	}
	root := dir
	if root == "" {
		root = "/"
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// write puts text at p in the worktree.
func (s *gitSyncSession) write(p, text string) error {
	if int64(len(text)) > s.maxFileBytes() {
		return fmt.Errorf("%s would be %d bytes, over the %d a sync writes", p, len(text), s.maxFileBytes())
	}
	if d := path.Dir(p); d != "." {
		if err := s.wt.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	f, err := s.wt.Create(p)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte(text)); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// signature is who a sync's commit is by: the operator's git identity
// (LOOMCYCLE_GIT_AUTHOR_NAME / _EMAIL), else loomcycle at an address that can
// never be delivered (RFC IC 3.5).
func (s *gitSyncSession) signature() gitrepo.Signature {
	return commitSignature(s.ctx, s.git.AuthorName, s.git.AuthorEmail)
}

// publish writes files (path to text), commits them as one commit and pushes it
// to the bound branch, fast-forward only. expect holds the blob each file had
// when the sync read it ("" for none): after a rejected push the sync fetches,
// resets to the remote's branch and writes again only when every file is still
// as it read it. It returns the commit pushed, "" when the files were already
// as given (nothing to push).
func (s *gitSyncSession) publish(files, expect map[string]string, message string) (string, *gitSyncFailure, error) {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if !s.ds.Config.AllowDefaultBranch {
		var head string
		if f := s.run("ls_remote", func(ctx context.Context, n gitrepo.Network) ([]gitrepo.RefUpdate, error) {
			var err error
			head, err = gitrepo.RemoteHead(ctx, n)
			return nil, err
		}); f != nil {
			return "", f, nil
		}
		if head == "" || head == s.branch {
			why := "is the repository's default branch"
			if head == "" {
				why = "may be the repository's default branch (the remote does not say which it is)"
			}
			return "", &gitSyncFailure{Class: "default_branch_not_allowed",
				Detail: fmt.Sprintf("branch %q %s, and this source does not allow pushing to it (config.allow_default_branch)", s.branch, why)}, nil
		}
	}
	for attempt := 0; ; attempt++ {
		for _, p := range paths {
			if err := s.write(p, files[p]); err != nil {
				return "", nil, err
			}
		}
		if err := s.repo.Add(paths); err != nil {
			return "", nil, err
		}
		sig := s.signature()
		commit, err := s.repo.Commit(gitrepo.CommitOptions{Message: message, Author: sig, Committer: sig})
		if errors.Is(err, gitrepo.ErrNothingToCommit) {
			return "", nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		f := s.run("push", func(ctx context.Context, n gitrepo.Network) ([]gitrepo.RefUpdate, error) {
			res, err := s.repo.Push(ctx, n, gitrepo.PushOptions{RefSpecs: []string{s.branch}})
			return res.Updated, err
		})
		if f == nil {
			return commit, nil, nil
		}
		if f.Class != gitrepo.ErrPushRejected.Error() || attempt+1 >= gitSyncPushAttempts {
			return "", f, nil
		}
		// The remote moved: take its branch, and write again only over files
		// it did not change.
		if f := s.run("fetch", func(ctx context.Context, n gitrepo.Network) ([]gitrepo.RefUpdate, error) {
			res, err := s.repo.Fetch(ctx, n, gitrepo.FetchOptions{RefSpecs: []string{s.branch}})
			return res.Updated, err
		}); f != nil {
			return "", f, nil
		}
		if err := s.repo.Reset("hard", "refs/remotes/origin/"+s.branch, nil); err != nil {
			return "", nil, err
		}
		for _, p := range paths {
			_, blob, _, err := s.read(p)
			if err != nil {
				return "", nil, err
			}
			if blob != expect[p] {
				return "", nil, errGitSyncRemoteMoved
			}
		}
	}
}

// head is the checked-out commit.
func (s *gitSyncSession) head() string {
	h, err := s.repo.Head()
	if err != nil {
		return ""
	}
	return h.Hash
}
