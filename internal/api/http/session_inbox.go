package http

// A chat's inbox (RFC HE F2, RFC HS S4). A top-level interactive run keeps
// the files its tools return, and the files its person puts, in its SESSION's
// inbox, <dynamic_root>/_ephemeral/session/<session_id>/inbox, rather than in
// its run tree's. The run's end leaves it, so a run that continues the chat
// (after an idle end, a cancel, a restart) attaches the same inbox and the
// earlier volume:inbox: references still open. One-shot runs keep the tree's
// own inbox, removed when the run ends, as before.
//
// What removes a session inbox: deleting the session (inline on the replica
// that serves the delete), and the sweeper here, which runs on every replica
// because each holds its own disk: a session that is gone (deleted, erased,
// pruned by retention) loses its inbox at the next tick, and one whose last
// run ended longer than LOOMCYCLE_FILE_SESSION_INBOX_TTL ago loses it then.
//
// Multi-replica: the inbox is this replica's disk. Whether the chat kept files
// on another replica is read from the runs table, which every replica shares:
// a top-level interactive run of the session whose replica_id is another
// replica's. A run of such a chat is told, for an inbox file this replica
// does not have, that another server received it (inbox.ElsewhereMessage),
// not that it does not exist. With storage every replica mounts at the
// dynamic root, every replica finds the files and the refusal never fires.

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/dynvol"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// sessionInboxSweepInterval is the session inbox sweeper's cadence: the
// existing ephemeral sweeper's, since it is that sweeper's backstop for a
// session.
const sessionInboxSweepInterval = 60 * time.Second

// sessionInboxKey is the session whose inbox the tree rooted at root uses:
// root's own session when root is a top-level interactive run, else "" (the
// tree keeps its own inbox).
func sessionInboxKey(root store.Run) string {
	if root.ParentRunID != "" || !root.Interactive || dynvol.ValidSessionID(root.SessionID) != nil {
		return ""
	}
	return root.SessionID
}

// treeInbox is the inbox state for the tree rooted at root, which the caller
// has acquired: session's when session is set, else the tree's own.
func (s *Server) treeInbox(ctx context.Context, root, session string) *inbox.Tree {
	if session == "" || dynvol.ValidSessionID(session) != nil {
		return s.treeSets.inbox(root)
	}
	return s.treeSets.sessionInbox(root, session, func() bool {
		return s.sessionInboxElsewhere(ctx, session)
	})
}

// resumedInboxSession is sessionInboxKey for the tree a resumed run belongs
// to: its own row when it is the root, else the root's. A root that cannot be
// read keeps the tree's own inbox.
func (s *Server) resumedInboxSession(ctx context.Context, run store.Run, rootRunID string) string {
	if rootRunID == run.ID {
		return sessionInboxKey(run)
	}
	if s.store == nil {
		return ""
	}
	root, err := s.store.GetRun(ctx, rootRunID)
	if err != nil {
		return ""
	}
	return sessionInboxKey(root)
}

// sessionInboxElsewhere reports whether the chat ran on another replica: a
// top-level interactive run of the session (one that keeps the session inbox)
// stamped with another replica's id. Single-replica deployments stamp none,
// so it is always false there. A store fault reads as false: the run is then
// told not-found, as before this existed, rather than refused.
func (s *Server) sessionInboxElsewhere(ctx context.Context, session string) bool {
	if s.store == nil || s.replicaID == "" {
		return false
	}
	runs, err := s.store.RunsForSession(ctx, session)
	if err != nil {
		slog.WarnContext(ctx, "session inbox: could not read the chat's runs", "session_id", session, "err", err)
		return false
	}
	for _, r := range runs {
		if sessionInboxKey(r) != "" && r.ReplicaID != "" && r.ReplicaID != s.replicaID {
			return true
		}
	}
	return false
}

// removeSessionInbox removes a session's inbox from this replica's disk,
// unless a run of the chat is live in this process. who names the caller in
// the log. Best-effort: a fault is logged and the sweeper tries again.
func (s *Server) removeSessionInbox(sessionID, who string) bool {
	dynRoot, ok := builtin.DynamicVolumeRoot(s.cfg())
	if !ok || dynvol.ValidSessionID(sessionID) != nil {
		return false
	}
	removed := false
	s.treeSets.removeUnusedSession(sessionID, func() {
		var err error
		if removed, err = builtin.PurgeSessionInbox(dynRoot, sessionID, who); err != nil {
			slog.Warn("session inbox: removal failed", "who", who, "session_id", sessionID, "err", err)
			return
		}
		// The chat's provenance rows go with its files, not with one run's
		// end: they are keyed by the session (RFC HE F2). Shared rows, so on a
		// multi-replica deployment the first replica to remove its copy
		// clears them; every copy is due by then.
		if s.store == nil {
			return
		}
		if _, perr := s.store.FileProvenanceDeleteSessionInbox(context.Background(), sessionID); perr != nil {
			slog.Warn("session inbox: delete the inbox's provenance failed", "who", who, "session_id", sessionID, "err", perr)
		}
	})
	return removed
}

// RunSessionInboxSweeper removes, every minute, the session inboxes on this
// replica's disk whose session is gone or idle past the TTL. Per replica and
// not cluster-gated, unlike the ephemeral sweeper: each replica can only see,
// and so only remove, what is on its own disk.
func (s *Server) RunSessionInboxSweeper(ctx context.Context) {
	t := time.NewTicker(sessionInboxSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.sweepSessionInboxes(ctx, now)
		}
	}
}

// sweepSessionInboxes is one tick of RunSessionInboxSweeper, separated so a
// test drives it without waiting. It returns how many inboxes it removed.
//
// A session inbox goes when:
//   - its session is gone (deleted, erased, pruned): GetSession not found;
//   - no run of the session is live (any replica: the runs table), and the
//     last one started or ended longer than the TTL before now.
//
// A store fault keeps the inbox: a sweeper must not delete what it could not
// check.
func (s *Server) sweepSessionInboxes(ctx context.Context, now time.Time) int {
	cfg := s.cfg()
	dynRoot, ok := builtin.DynamicVolumeRoot(cfg)
	if !ok || s.store == nil {
		return 0
	}
	ttl := cfg.Env.FileSessionInboxTTL
	if ttl <= 0 {
		ttl = 7 * 24 * time.Hour
	}
	ids, err := builtin.SessionInboxIDs(dynRoot)
	if err != nil {
		slog.Warn("session inbox sweep: listing failed", "err", err)
		return 0
	}
	removed := 0
	for _, sid := range ids {
		if ctx.Err() != nil {
			return removed
		}
		due, why := s.sessionInboxDue(ctx, sid, now, ttl)
		if !due {
			continue
		}
		if s.removeSessionInbox(sid, "session inbox sweep") {
			removed++
			slog.Info("session inbox sweep: removed a chat's inbox", "session_id", sid, "reason", why)
		}
	}
	return removed
}

// sessionInboxDue reports whether sid's inbox is to be removed, and why.
func (s *Server) sessionInboxDue(ctx context.Context, sid string, now time.Time, ttl time.Duration) (bool, string) {
	sess, err := s.store.GetSession(ctx, sid)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return true, "session_gone"
		}
		slog.Warn("session inbox sweep: could not read the session", "session_id", sid, "err", err)
		return false, ""
	}
	runs, err := s.store.RunsForSession(ctx, sid)
	if err != nil {
		slog.Warn("session inbox sweep: could not read the chat's runs", "session_id", sid, "err", err)
		return false, ""
	}
	last := sess.CreatedAt
	for _, r := range runs {
		if !store.IsTerminalRunStatus(r.Status) {
			return false, ""
		}
		last = latestOf(last, r.StartedAt, r.CompletedAt)
	}
	if now.Sub(last) <= ttl {
		return false, ""
	}
	return true, "ttl"
}

func latestOf(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}

// sessionInboxHere reports whether session's inbox is on this replica's disk
// as a real directory.
func sessionInboxHere(dynRoot, session string) bool {
	dir := inbox.Path(dynRoot, "", session)
	if dynvol.AssertInsideRoot(dynRoot, dir) != nil {
		return false
	}
	// #nosec G703 -- dir is derived: dynamic_root (operator config) +
	// "_ephemeral/session" + a session id checked against [A-Za-z0-9_-] +
	// the reserved name "inbox".
	fi, err := os.Lstat(dir)
	return err == nil && fi.IsDir()
}
