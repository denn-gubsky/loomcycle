package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// A linked workspace's notices from its worker (RFC HL §4, plan B14,
// ruling 5), sent to the core as Link notice calls, which publishes them on
// the workspace's _runtime channel:
//
//   - exited, when a server a linked op started ends without stop (a
//     crash, a kill from another command, its own exit);
//   - lost, when the worker restarts while such a server was running. A
//     marker file beside the workspaces, <id>.link, is there while the
//     workspace runs a linked server: a stop, the server's own end and the
//     workspace's removal take it away; the worker's own end leaves it,
//     because its servers die with it. The worker reads the markers when it
//     starts, and its first attach that reaches the core sends lost for each.
//
// A mere loss of the connection is not lost: the servers keep running.

// linkMarkerSuffix names a workspace's marker: <id><linkMarkerSuffix>.
const linkMarkerSuffix = ".link"

// noticeWait bounds how long an exited notice waits for the worker to be
// attached, and noticeTimeout one notice call.
const (
	noticeWait    = 30 * time.Second
	noticeTimeout = 30 * time.Second
)

// lostNotices are the workspaces whose markers the worker found when it
// started: lost is still to be sent for each.
type lostNotices struct {
	mu  sync.Mutex
	ids map[string]bool
}

func (w *worker) linkMarkerPath(id string) string {
	return filepath.Join(w.opt.Root, id+linkMarkerSuffix)
}

// loadLinkMarkers records the markers a previous run of the worker left:
// each is a workspace whose linked servers died with that run.
func (w *worker) loadLinkMarkers() {
	ents, err := os.ReadDir(w.opt.Root)
	if err != nil {
		return
	}
	w.lost.mu.Lock()
	defer w.lost.mu.Unlock()
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), linkMarkerSuffix)
		if !ok || e.IsDir() || !workspace.ValidID(id) {
			continue
		}
		if w.lost.ids == nil {
			w.lost.ids = map[string]bool{}
		}
		w.lost.ids[id] = true
	}
}

// syncLinkMarker makes workspace id's marker say whether it runs a linked
// server now: one started, not stopped and not ended. Nothing changes once
// the worker is closing: what it leaves is what the next run reports.
func (w *worker) syncLinkMarker(id string) {
	s := &w.servers
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	running := false
	for _, o := range s.by[id] {
		if o.linked && !o.isEnded() && !o.isStopped() {
			running = true
			break
		}
	}
	path := w.linkMarkerPath(id)
	if running {
		if err := writeMarker(path); err != nil && w.log != nil {
			w.log.Warn("cannot record that a workspace runs a linked server; a restart will not report it lost", "workspace_id", id, "err", err)
		}
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) && w.log != nil {
		w.log.Warn("cannot remove a workspace's linked-server marker; a restart may report it lost", "workspace_id", id, "err", err)
	}
}

// writeMarker makes the empty marker file at path without following a link
// there. The root is the worker's, but on the host engine a workspace's
// process runs as the worker's user and could plant a symlink at a marker's
// name, so that a plain write truncated whatever it points to. O_EXCL with
// O_CREATE never follows a link at the last component; a marker already
// there is kept when it is a plain file, and anything else in its place is
// removed (the entry itself, never what it points to) and the marker made
// again.
func writeMarker(path string) error {
	for range 2 {
		// #nosec G304 -- path is linkMarkerPath's: the worker's root and a ValidID (no separator, no dot), a marker beside the workspaces
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f.Close()
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		st, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if st.Mode().IsRegular() {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return errors.New("the marker's name was taken again while it was made")
}

func (s *servers) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (o *server) isStopped() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stopped
}

// linkedServerEnded is told that srv, a linked server of workspace id
// started as p, ended: exited when nothing stopped it, then the marker.
// The worker closing sends nothing and keeps the marker.
//
// The marker goes only after sendExited returns, which can take up to
// noticeWait plus noticeTimeout (about a minute): a worker stopped in that
// window keeps it and sends lost at its next start, after an exited the core
// may already have published. Accepted: notices are at least once, and a
// redundant lost is the cheap side of a missed one.
func (w *worker) linkedServerEnded(id string, srv *server, p engine.Process) {
	if w.servers.isClosed() {
		return
	}
	if !srv.isStopped() {
		tail, _ := srv.log.tail(wsspec.MaxNoticeTail)
		w.sendExited(id, wsspec.ExitedNotice{Notice: wsspec.NoticeExited, Server: srv.info.Server, ExitCode: p.ExitCode(), OutputTail: noticeTail(tail)})
	}
	w.syncLinkMarker(id)
}

// noticeTail is the end of a server's output as a notice carries it: valid
// UTF-8 within MaxNoticeTail bytes, a rune the cut split dropped rather than
// replaced, so the text never grows past the bound.
func noticeTail(b []byte) string {
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return strings.ToValidUTF8(string(b), "")
}

// sendExited sends an exited notice once the worker is attached, waiting for
// that at most noticeWait. One that cannot be sent is logged: the server's
// end is still in its logs.
func (w *worker) sendExited(id string, n wsspec.ExitedNotice) {
	body, err := json.Marshal(n)
	if err != nil {
		return
	}
	deadline := time.Now().Add(noticeWait)
	client := w.links.pick()
	for client == nil && time.Now().Before(deadline) && !w.servers.isClosed() {
		time.Sleep(500 * time.Millisecond)
		client = w.links.pick()
	}
	if client == nil {
		w.logNotice("the worker is not attached; a linked server's exit is not reported", id, nil)
		return
	}
	ans, err := w.callNotice(w.outgoing(context.Background()), client, id, body)
	if err != nil {
		w.logNotice("cannot report a linked server's exit", id, err)
		return
	}
	if ans.GetStatus() >= 300 {
		w.logNotice("the runtime refused a linked server's exit", id, nil, "status", ans.GetStatus())
	}
}

// sendLostNotices sends lost for each workspace whose marker the worker
// found when it started, over a connection just attached. A worker attached
// to several replicas runs one session each, all calling this at once: the
// pass claims the ids pending when it starts (takes them out of the set), so
// one session sends each. A notice the core answers is done, and so is one
// it refuses (the workspace is gone or no longer this worker's): replicas
// share one store, so every replica would answer the same, and the id is
// dropped for every session. Either way its marker is made to say what runs
// now. A notice that failed otherwise (a timeout, a fault of the handler, a
// 5xx) is put back for the next attach, and the pass goes on to the rest; a
// connection that failed (Unavailable, or the session ending) puts back the
// rest too and ends the pass.
//
// At least once, not exactly once: the marker goes only after the answer,
// so a worker stopped between the core's publish and the marker's removal
// sends lost again at its next start.
func (w *worker) sendLostNotices(ctx context.Context, client workspacepb.WorkspaceServiceClient, log *slog.Logger) {
	body, err := json.Marshal(wsspec.LostNotice{Notice: wsspec.NoticeLost})
	if err != nil {
		return
	}
	ids := w.lost.claimAll()
	for i, id := range ids {
		if ctx.Err() != nil {
			w.lost.putBack(ids[i:]...)
			return
		}
		ans, err := w.callNotice(ctx, client, id, body)
		switch {
		case err != nil && (status.Code(err) == codes.Unavailable || ctx.Err() != nil):
			log.Info("the connection failed while reporting linked workspaces lost; trying at the next attach", "workspace_id", id, "err", err)
			w.lost.putBack(ids[i:]...)
			return
		case err != nil && !refused(err):
			log.Info("cannot report a linked workspace lost yet; trying at the next attach", "workspace_id", id, "err", err)
			w.lost.putBack(id)
			continue
		case err == nil && ans.GetStatus() >= 500:
			log.Info("the runtime could not publish a linked workspace's lost yet; trying at the next attach", "workspace_id", id, "status", ans.GetStatus())
			w.lost.putBack(id)
			continue
		case err != nil:
			log.Info("the runtime refused a linked workspace's lost; not sending it again", "workspace_id", id, "err", err)
		case ans.GetStatus() < 300:
			log.Info("reported a linked workspace lost: its servers died with the worker's last run", "workspace_id", id)
		default:
			log.Info("the runtime refused a linked workspace's lost; not sending it again", "workspace_id", id, "status", ans.GetStatus())
		}
		w.syncLinkMarker(id)
	}
}

// claimAll takes every pending id out of the set, so no other session sends
// them; a put-back id waits for the next pass rather than this one.
func (l *lostNotices) claimAll() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	ids := make([]string, 0, len(l.ids))
	for id := range l.ids {
		ids = append(ids, id)
	}
	l.ids = nil
	return ids
}

// putBack returns claimed ids whose notices did not get through.
func (l *lostNotices) putBack(ids ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ids == nil {
		l.ids = map[string]bool{}
	}
	for _, id := range ids {
		l.ids[id] = true
	}
}

// callNotice sends one notice for workspace id as a Link stream and returns
// the core's answer. ctx already carries the worker's bearer (outgoing): a
// session's does, and a second copy of the header is read as none.
func (w *worker) callNotice(ctx context.Context, client workspacepb.WorkspaceServiceClient, id string, body []byte) (*workspacepb.LinkAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, noticeTimeout)
	defer cancel()
	s, err := client.Link(ctx)
	if err == nil {
		err = s.Send(&workspacepb.LinkStart{WorkerId: w.opt.ID, WorkspaceId: id, Call: wsspec.LinkCallNotice, Body: body})
	}
	if err == nil {
		err = s.CloseSend()
	}
	if err != nil {
		return nil, err
	}
	return s.Recv()
}

func (w *worker) logNotice(msg, id string, err error, attrs ...any) {
	if w.log == nil {
		return
	}
	attrs = append(attrs, "workspace_id", id)
	if err != nil {
		attrs = append(attrs, "err", err)
	}
	w.log.Warn(msg, attrs...)
}
