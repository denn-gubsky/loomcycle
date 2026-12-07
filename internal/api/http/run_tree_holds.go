package http

import (
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// runTreeHolds keeps a run tree's ephemeral state — its ephemeral volumes and
// run-scope SQL database — alive past its top-level run while a run started
// inside the tree still runs.
//
// The tree's state is torn down when its top-level run ends, which was safe
// while every run in a tree ended before its root. Several do not. A detached
// walk keeps the starter's root run id, so its members read and write the
// starter tree's volumes, and it outlives the run that started it. A background
// child — a poll-mode spawn or walk, a resident child, a resumed sub-run — is
// cancelled when its parent ends but not waited for, and a cancelled run stops
// only at its next await: one still inside a tool call wrote to, or provisioned,
// a volume the root's end had already removed.
//
// Each of them holds its tree from before it can outlive its starter until its
// goroutine has returned. The root's end with a hold outstanding records the
// purge as owed; the last hold released pays it. There is no timeout: a slow
// unwind is waited for, never cut short. In-process only, and that is enough
// here: each is started by a run inside the tree, so it runs on the replica the
// tree runs on. One that dies with its process holds nothing in the next one —
// the ephemeral sweeper covers that, by not purging a tree while any run
// beneath its root is still running (EphemeralVolumeSweepCandidates).
//
// Zero value works (test fixtures build a Server without a constructor).
type runTreeHolds struct {
	mu   sync.Mutex
	held map[string]int  // root run id → detached walks holding it
	owed map[string]bool // root run id → its top-level run ended while held
}

// hold takes one hold on the tree rooted at root.
func (h *runTreeHolds) hold(root string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == nil {
		h.held = map[string]int{}
	}
	h.held[root]++
}

// release drops one hold and reports whether the tree's purge is now due: the
// last hold went and the top-level run already ended.
func (h *runTreeHolds) release(root string) (purge bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held[root] <= 0 {
		return false
	}
	h.held[root]--
	if h.held[root] > 0 {
		return false
	}
	delete(h.held, root)
	purge = h.owed[root]
	delete(h.owed, root)
	return purge
}

// deferPurge is asked when the tree's top-level run ends. It reports whether
// the purge must wait, recording it as owed to the last hold when it must.
func (h *runTreeHolds) deferPurge(root string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held[root] <= 0 {
		return false
	}
	if h.owed == nil {
		h.owed = map[string]bool{}
	}
	h.owed[root] = true
	return true
}

// holdRunTree takes one hold on the tree rooted at root and returns its
// release, which purges the tree when it is the last hold and the top-level run
// has already ended. The release may be called more than once; only the first
// counts. An empty root holds nothing.
func (s *Server) holdRunTree(root string) (release func()) {
	if root == "" {
		return func() {}
	}
	s.runTrees.hold(root)
	var once sync.Once
	return func() {
		once.Do(func() {
			if s.runTrees.release(root) {
				s.purgeEphemeralVolumesForRun(root)
			}
		})
	}
}

// treeVolumeSets holds the one ephemeral volume set of each run tree that has
// a run in this process.
//
// A live tree shares its set by passing the pointer down its contexts. That
// chain does not reach a run started again by resume: each paused run of a
// tree is re-dispatched on its own, and each used to rebuild a private set
// from the stored rows. From then on a volume one of them created, or made
// read-only, was not seen by the others, nor by a parent that was still live.
// The read-only switch is an access control, so that gap let a resumed child
// keep writing to a volume its parent had just closed.
//
// So the set is looked up by the tree's root: a top-level run registers the
// set it starts with, and every resumed run of the tree joins it. An entry is
// counted, and goes with its last holder or when the tree's volumes are
// purged, whichever is first. In-process only: a run of the tree on another
// replica has its own set. A name this set lacks is looked up in the tree's
// record (withEphemeralRecord), which is how a volume made there is found.
//
// Zero value works.
type treeVolumeSets struct {
	mu   sync.Mutex
	sets map[string]*treeVolumeSet
}

type treeVolumeSet struct {
	set *tools.EphemeralVolumeSet
	// inbox is the tree's inbox state (RFC FF), shared by its runs as the set
	// is; made on first use.
	inbox *inbox.Tree
	refs  int
}

// acquire returns the tree's set, creating it when no run of the tree holds
// one yet, and a release to call when the caller's run has ended. An empty
// root gets a private set and a no-op release.
func (r *treeVolumeSets) acquire(root string) (*tools.EphemeralVolumeSet, func()) {
	if root == "" {
		return tools.NewEphemeralVolumeSet(), func() {}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sets == nil {
		r.sets = map[string]*treeVolumeSet{}
	}
	e := r.sets[root]
	if e == nil {
		e = &treeVolumeSet{set: tools.NewEphemeralVolumeSet()}
		r.sets[root] = e
	}
	e.refs++
	var once sync.Once
	return e.set, func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if e.refs--; e.refs <= 0 && r.sets[root] == e {
				delete(r.sets, root)
			}
		})
	}
}

// inbox returns the inbox state of a tree a caller has acquired. A tree with
// no entry (an empty root, or one already purged) gets a private state.
func (r *treeVolumeSets) inbox(root string) *inbox.Tree {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.sets[root]
	if root == "" || e == nil {
		return inbox.NewTree()
	}
	if e.inbox == nil {
		e.inbox = inbox.NewTree()
	}
	return e.inbox
}

// sessionInbox is inbox for a tree whose inbox is its chat's (RFC HE F2): the
// state it makes is keyed by session, and elsewhere is asked once, when it is
// made. A tree that already has a state keeps it.
func (r *treeVolumeSets) sessionInbox(root, session string, elsewhere func() bool) *inbox.Tree {
	r.mu.Lock()
	e := r.sets[root]
	if root == "" || e == nil {
		r.mu.Unlock()
		return inbox.NewSessionTree(session, elsewhere())
	}
	if e.inbox != nil {
		defer r.mu.Unlock()
		return e.inbox
	}
	r.mu.Unlock()
	// Asked outside the lock: it reads the store.
	t := inbox.NewSessionTree(session, elsewhere())
	r.mu.Lock()
	defer r.mu.Unlock()
	if e.inbox == nil {
		e.inbox = t
	}
	return e.inbox
}

// sessionOf is the session whose inbox the tree rooted at root uses, "" for
// a tree with its own inbox or none live in this process.
func (r *treeVolumeSets) sessionOf(root string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.sets[root]; e != nil && e.inbox != nil {
		return e.inbox.Session()
	}
	return ""
}

// removeUnusedSession runs remove unless a tree live in this process uses
// session's inbox, and reports whether it ran. remove runs under the lock, so
// no run of the chat can attach the inbox while it is being removed: one that
// starts meanwhile waits, then finds it gone.
func (r *treeVolumeSets) removeUnusedSession(session string, remove func()) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.sets {
		if e.inbox != nil && e.inbox.Session() == session {
			return false
		}
	}
	remove()
	return true
}

// liveInbox returns the inbox state of a tree that has a run in this
// process, and false when none does. Unlike inbox it never makes a private
// state: a caller from outside the tree (the MCP file twin) shares the live
// tree's index and cap when there is one, and counts the files on disk itself
// when there is not.
func (r *treeVolumeSets) liveInbox(root string) (*inbox.Tree, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.sets[root]
	if root == "" || e == nil {
		return nil, false
	}
	if e.inbox == nil {
		e.inbox = inbox.NewTree()
	}
	return e.inbox, true
}

// live returns the ephemeral set and inbox state of a tree that has a run in
// this process, and false when none does. A caller from outside the tree that
// writes into its inbox (a client put) needs both: the set is where the inbox
// is recorded once made, the state its index and cap.
func (r *treeVolumeSets) live(root string) (*tools.EphemeralVolumeSet, *inbox.Tree, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.sets[root]
	if root == "" || e == nil {
		return nil, nil, false
	}
	if e.inbox == nil {
		e.inbox = inbox.NewTree()
	}
	return e.set, e.inbox, true
}

// drop forgets the tree's set. Called when the tree's volumes are purged:
// nothing is left for the set to name, and a top-level run that registered
// it has no later point at which to release.
func (r *treeVolumeSets) drop(root string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sets, root)
}
