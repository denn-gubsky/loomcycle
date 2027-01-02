package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/fsops"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
)

// maxExecTimeout bounds the timeout an exec op may carry. The core decides
// the timeout from the operator's workspace.exec bounds; this only keeps a
// malformed op from holding a command for ever.
const maxExecTimeout = 24 * time.Hour

// inWorkspace runs a command or a file op in the workspace whose directory is
// dir. The file ops are the file tools' own code (fsops) with the workspace
// as the root and no fence: the workspace is the whole of what the op may
// reach, and fsops refuses `..`, an absolute path elsewhere and a symlink out
// of it.
func (w *worker) inWorkspace(ctx context.Context, dir, op string, args, input []byte) answer {
	return w.inWorkspaceOf(ctx, filepath.Base(dir), dir, op, args, input, false)
}

// inWorkspaceOf is inWorkspace for workspace id, whose directory dir is not
// <root>/<id> when id is bound to a root (RFC GW §4.5): the quota and the
// session are keyed on the id, never on the directory's name.
// linked is the op's own OpStart.link: an exec it starts is given the link's
// address.
func (w *worker) inWorkspaceOf(ctx context.Context, id, dir, op string, args, input []byte, linked bool) answer {
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() {
		return refuse(workspace.ClassNotFound, "the workspace is not on this worker")
	}
	// fsops resolves only the root; the workspace's real path is derived
	// from the worker's root and the id, and used to keep the worker's own
	// disk layout out of what the op returns.
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return refuse(workspace.ClassFailed, "reading the workspace: %v", err)
	}
	raw := args
	if len(raw) == 0 {
		raw = input
	}
	var a answer
	switch op {
	case workspace.OpExec:
		a = w.execInQuota(ctx, id, real, raw, linked)
	case workspace.OpRead:
		a = readOp(ctx, real, raw)
	case workspace.OpWrite:
		var in workspace.WriteArgs
		if a = decodeArgs(raw, &in); a.class == "" {
			a = w.inQuota(ctx, id, real, in.Path, func(*fsops.VolumeFS, *os.Root, string, os.FileInfo) int64 { return int64(len(in.Content)) }, func() answer {
				return textAnswer(fsops.Write(ctx, real, "", in.Path, in.Content, 0))
			})
		}
	case workspace.OpEdit:
		var in workspace.EditArgs
		if a = decodeArgs(raw, &in); a.class == "" {
			a = w.inQuota(ctx, id, real, in.Path, func(v *fsops.VolumeFS, parent *os.Root, base string, fi os.FileInfo) int64 {
				return editGrowth(v, parent, base, fi, in)
			}, func() answer {
				return textAnswer(fsops.Edit(ctx, real, "", fsops.EditRequest{Path: in.Path, OldString: in.OldString, NewString: in.NewString, ReplaceAll: in.ReplaceAll}))
			})
		}
	case workspace.OpGlob:
		var in workspace.GlobArgs
		if a = decodeArgs(raw, &in); a.class == "" {
			a = countedAnswer(fsops.Glob(ctx, real, "", fsops.GlobRequest{Pattern: in.Pattern, Path: in.Path}))
		}
	case workspace.OpGrep:
		var in workspace.GrepArgs
		if a = decodeArgs(raw, &in); a.class == "" {
			a = countedAnswer(fsops.Grep(ctx, real, "", fsops.GrepRequest{
				Pattern: in.Pattern, Path: in.Path, Glob: in.Glob, OutputMode: in.OutputMode,
				CaseInsensitive: in.CaseInsensitive, Multiline: in.Multiline, HeadLimit: in.HeadLimit,
				Before: in.Before, After: in.After, Context: in.Context,
			}))
		}
	default:
		return refuse(workspace.ClassUnsupportedOp, "this worker does not run %q", op)
	}
	// Only text the runtime wrote is rewritten: a refusal's detail, and the
	// result line of a write or an edit. A file's own text (read, grep) and
	// a command's output are returned as they are, even where they hold the
	// path.
	return hidePaths(a, op == workspace.OpWrite || op == workspace.OpEdit, real, dir)
}

// decodeArgs decodes an op's arguments strictly: an argument the op does not
// take is refused, not dropped, as the Read tool refuses one.
func decodeArgs(raw []byte, into any) answer {
	if len(raw) == 0 {
		return refuse(workspace.ClassInvalid, "the op has no arguments")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return refuse(workspace.ClassInvalid, "arguments: %v", err)
	}
	return answer{}
}

func readOp(ctx context.Context, root string, raw []byte) answer {
	var in workspace.ReadArgs
	if a := decodeArgs(raw, &in); a.class != "" {
		return a
	}
	if in.Offset != nil && *in.Offset < 1 {
		return refuse(workspace.ClassInvalid, "offset must be 1 or more (lines are counted from 1)")
	}
	if in.Limit != nil && *in.Limit < 1 {
		return refuse(workspace.ClassInvalid, "limit must be 1 or more")
	}
	req := fsops.ReadRequest{Path: in.Path}
	if in.Offset != nil || in.Limit != nil || in.LineNumbers {
		win := fsops.LineWindow{Offset: 1, Numbers: in.LineNumbers}
		if in.Offset != nil {
			win.Offset = *in.Offset
		}
		if in.Limit != nil {
			win.Limit = *in.Limit
		}
		req.Lines = &win
	}
	text, err := fsops.Read(ctx, root, "", req)
	if errors.Is(err, fsops.ErrBinaryLineRange) {
		return refuse(workspace.ClassInvalid, "this looks like a binary file; a line range reads text only: read it without offset, limit and line_numbers")
	}
	return textAnswer(text, err)
}

func textAnswer(text string, err error) answer {
	if err != nil {
		return refuse(workspace.ClassFailed, "%v", err)
	}
	out, _ := json.Marshal(workspace.FileAnswer{Text: text})
	return answer{output: out}
}

func countedAnswer(text string, n int, err error) answer {
	if err != nil {
		return refuse(workspace.ClassFailed, "%v", err)
	}
	out, _ := json.Marshal(workspace.FileAnswer{Text: text, Count: &n})
	return answer{output: out}
}

// hidePaths rewrites the workspace's absolute path out of an answer's detail,
// and out of its output text when inOutput, so a result reads relative to
// the workspace and does not tell the agent where the worker keeps it. It is
// presentation, not confinement: a command can still print its directory.
func hidePaths(a answer, inOutput bool, dirs ...string) answer {
	strip := func(s string) string {
		for _, d := range dirs {
			s = strings.ReplaceAll(s, d+string(filepath.Separator), "")
			s = strings.ReplaceAll(s, d, ".")
		}
		return s
	}
	a.detail = strip(a.detail)
	if inOutput && len(a.output) > 0 {
		var fa workspace.FileAnswer
		if json.Unmarshal(a.output, &fa) == nil {
			fa.Text = strip(fa.Text)
			a.output, _ = json.Marshal(fa)
		}
	}
	return a
}

func (w *worker) exec(ctx context.Context, id, root string, raw []byte, linked bool) answer {
	var in workspace.ExecArgs
	if a := decodeArgs(raw, &in); a.class != "" {
		return a
	}
	if in.TimeoutMS <= 0 || time.Duration(in.TimeoutMS)*time.Millisecond > maxExecTimeout {
		return refuse(workspace.ClassInvalid, "timeout_ms must be from 1 to %d", maxExecTimeout.Milliseconds())
	}
	dir := root
	if in.Cwd != "" {
		d, err := fsops.ResolveInsideRoot(root, in.Cwd)
		if err != nil {
			return hidePaths(refuse(workspace.ClassInvalid, "cwd: %v", err), false, root)
		}
		if st, err := os.Stat(d); err != nil || !st.IsDir() {
			return refuse(workspace.ClassInvalid, "cwd: %q is not a directory in the workspace", in.Cwd)
		}
		dir = d
	}
	res, err := w.engine.Exec(ctx, engine.ExecRequest{Workspace: id, Root: root, Dir: dir, Command: in.Command, Timeout: time.Duration(in.TimeoutMS) * time.Millisecond,
		Env: append(w.linkEnv(ctx, id, root, linked), w.apiEnv(ctx, id, root, apiOf(ctx))...), PathPrefix: w.linkPath(linked)})
	switch {
	case errors.Is(err, engine.ErrRefused):
		return refuse(workspace.ClassRefused, "%v", err)
	case err != nil:
		a := refuse(workspace.ClassFailed, "%v", err)
		a.partial = res.Output
		return a
	}
	out, _ := json.Marshal(workspace.ExecAnswer{ExitCode: res.ExitCode, Output: strings.ToValidUTF8(string(res.Output), string(utf8.RuneError)),
		Truncated: res.Truncated, TimedOut: res.TimedOut})
	return answer{output: out, exit: int32(res.ExitCode)}
}

// execInQuota runs a command unless the workspace is marked full, then
// measures the workspace again (RFC GW P2, ruling Q2): a command may write
// past the quota while it runs, and the next write or command is refused
// until a measurement finds it back under. One still running when the watch
// finds the workspace past its quota is stopped (disk_watch.go).
func (w *worker) execInQuota(ctx context.Context, id, real string, raw []byte, linked bool) answer {
	return w.commandInQuota(ctx, id, real, func(ctx context.Context) answer { return w.exec(ctx, id, real, raw, linked) })
}

// commandInQuota runs run, a command or a kernel's cell, as execInQuota
// describes. run ends what it runs when its context does.
func (w *worker) commandInQuota(ctx context.Context, id, real string, run func(ctx context.Context) answer) answer {
	v, err := fsops.OpenVolumeFS(real, "")
	if err != nil {
		return refuse(workspace.ClassFailed, "opening the workspace: %v", err)
	}
	defer v.Close()
	u, release, err := w.writeLock(ctx, id, v)
	if err != nil {
		return refuse(workspace.ClassFailed, "%v", err)
	}
	full := u.full.Load()
	snap := u.snapshot()
	release()
	if full {
		about := ""
		if snap.Estimate {
			about = " (at least: the count is an estimate)"
		}
		return refuse(workspace.ClassOverQuota, "the workspace holds %d bytes%s, over its quota of %d; remove files before running another command", snap.UsedBytes, about, snap.QuotaBytes)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stopped atomic.Bool
	dw, leave := w.watchDisk(ctx, id, real, func() {
		stopped.Store(true)
		cancel()
	})
	defer leave()
	a := run(runCtx)
	wasStopped := stopped.Load()
	// Measured even when the core stopped waiting: the command may have
	// written before it was killed.
	mctx := context.WithoutCancel(ctx)
	if u, release, err := w.writeLock(mctx, id, v); err == nil {
		w.measureLocked(mctx, u, v)
		if u.full.Load() && !wasStopped {
			// Twice, as the watch does: a file renamed under the walk can
			// be counted at both its names, and no session ends for that.
			w.measureLocked(mctx, u, v)
		}
		snap, full = u.snapshot(), u.full.Load()
		release()
	}
	// Once the workspace is full the next command is refused, so nothing
	// would measure what this one left running: the session ends now.
	if dw != nil && (wasStopped || full) {
		w.endForDisk(mctx, id, dw)
	}
	// One that had ended by itself when the stop came keeps its result.
	if wasStopped && a.class != "" {
		return stoppedForQuota(snap, a.partial)
	}
	return a
}

// maxStoppedOutput bounds the output a stopped command's refusal carries: the
// core keeps 1024 bytes of a detail, the sentence before it included.
const maxStoppedOutput = 640

// stoppedForQuota answers a command stopped for its workspace's quota, with
// the end of what the engine kept of its output (the first MaxOutput bytes).
func stoppedForQuota(snap workspace.Usage, partial []byte) answer {
	a := refuse(workspace.ClassOverQuota, "stopped while it ran: the workspace passed its quota of %d bytes, and now holds %d; what it had written stays, so remove files before running another command", snap.QuotaBytes, snap.UsedBytes)
	if len(partial) == 0 {
		return a
	}
	if tail := outputTail(partial); len(tail) > 0 {
		a.detail += "; its output ended:\n" + strings.ToValidUTF8(string(tail), "")
	}
	return a
}

// outputTail is the last maxStoppedOutput bytes of out, from the first line
// that starts in them: the core masks a secret it finds whole or by its
// start, so a tail that began inside one would show the rest of it. Output
// with no line break there is cut where the bound falls.
func outputTail(out []byte) []byte {
	from := len(out) - maxStoppedOutput
	if from <= 0 {
		return out
	}
	// From the byte before, so a tail that already starts a line stays whole.
	if i := bytes.IndexByte(out[from-1:], '\n'); i >= 0 {
		from += i
	}
	return out[from:]
}

// inQuota runs a write or an edit of the Workspace tool under the
// workspace's write lock (ruling Q2: they are writes): refused with
// workspace_over_quota when the workspace is marked full or when need bytes
// more would pass its quota, nothing written; after it, the count moves by
// the change in size of the entry the op changed.
//
// The entry is found the way the op changes it and never through a link:
// a link anywhere on the path is refused (a write onto a link would replace
// the link while a measure through it counted its target, and an edit
// through one would change the target: either way the count would drift),
// and a FIFO, socket or device is refused unopened, so nothing here can
// block while the lock is held.
func (w *worker) inQuota(ctx context.Context, id, real, path string, need func(v *fsops.VolumeFS, parent *os.Root, base string, fi os.FileInfo) int64, do func() answer) answer {
	v, err := fsops.OpenVolumeFS(real, "")
	if err != nil {
		return refuse(workspace.ClassFailed, "opening the workspace: %v", err)
	}
	defer v.Close()
	u, release, err := w.writeLock(ctx, id, v)
	if err != nil {
		return refuse(workspace.ClassFailed, "%v", err)
	}
	defer release()
	if bad := u.admit(0); bad != nil {
		return *bad
	}
	rel, bad := writePath(real, path)
	if bad != nil {
		return *bad
	}
	parent, err := openDir(v, filepath.Dir(rel), false)
	var nf errPathNotFound
	if errors.As(err, &nf) {
		// The op fails on a missing folder; should it not, the count is
		// measured afresh.
		a := do()
		if a.class == "" {
			w.measureLocked(ctx, u, v)
		}
		return a
	}
	if err != nil {
		return classify(err, "%q", path)
	}
	defer parent.Close()
	base := filepath.Base(rel)
	fi, err := lstatIn(parent, base)
	switch {
	case err != nil:
		return classify(err, "%q", path)
	case fi != nil && fi.Mode()&os.ModeSymlink != 0:
		return refuse(workspace.ClassInvalid, "%q %v; write and edit do not go through links", path, errLink)
	case fi != nil && fi.Mode()&(os.ModeNamedPipe|os.ModeSocket|os.ModeDevice|os.ModeCharDevice|os.ModeIrregular) != 0:
		return refuse(workspace.ClassNotRegular, "%q %v", path, fsops.ErrNotRegular)
	}
	before := entrySize(fi)
	if bad := u.admit(max(need(v, parent, base, fi), 0)); bad != nil {
		return *bad
	}
	a := do()
	if a.class == "" {
		after, _ := lstatIn(parent, base)
		// after is at least 0, so the count drops by no more than the
		// entry held before the op.
		u.used = max(u.used+entrySize(after)-before, 0)
		w.settleLocked(ctx, u, v)
	}
	return a
}

// writePath is path relative to the workspace's real root, cleaned; an
// absolute path is accepted inside the root, as the file tools accept it.
func writePath(real, path string) (string, *answer) {
	p := path
	if filepath.IsAbs(p) {
		r, err := filepath.Rel(real, filepath.Clean(p))
		if err != nil {
			return "", refusal(workspace.ClassInvalid, "path %q is outside the workspace", path)
		}
		p = r
	}
	p = filepath.Clean(p)
	if p == "." || p == ".." || strings.HasPrefix(p, ".."+string(filepath.Separator)) {
		return "", refusal(workspace.ClassInvalid, "path %q is outside the workspace", path)
	}
	return p, nil
}

// entrySize is what the quota counts for an entry: a regular file's size, a
// link's own size (never its target's), nothing for anything else.
func entrySize(fi os.FileInfo) int64 {
	if fi != nil && (fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0) {
		return fi.Size()
	}
	return 0
}

// editGrowth is how many bytes an edit adds to its file, counted without
// building the result. An edit that will fail (no file, no match, a file or a
// result over the edit cap) adds nothing; fsops.Edit refuses it. The file is
// opened through fsops, which never opens a FIFO or a device.
func editGrowth(v *fsops.VolumeFS, parent *os.Root, base string, fi os.FileInfo, in workspace.EditArgs) int64 {
	if fi == nil || !fi.Mode().IsRegular() || fi.Size() > fsops.DefaultEditMaxBytes {
		return 0
	}
	f, err := v.OpenIn(parent, base)
	if err != nil {
		return 0
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, fsops.DefaultEditMaxBytes))
	if err != nil {
		return 0
	}
	_, size, err := fsops.MeasureReplace(string(body), in.OldString, in.NewString, in.ReplaceAll)
	if err != nil || size > fsops.DefaultEditMaxBytes {
		return 0
	}
	return size - int64(len(body))
}
