package fsops

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

// The default bounds of a grep, when GrepRequest leaves them unset.
const (
	DefaultGrepMaxOutputBytes = 256 * 1024 // assembled output
	DefaultGrepHeadLimit      = 100        // result items
)

// MaxGrepContext is the most lines Before, After and Context may each ask
// for; a larger number is lowered to it. It is far more than a reader needs
// around one match, and at ordinary line lengths still a fraction of
// DefaultGrepMaxOutputBytes.
const MaxGrepContext = 1000

// maxGrepLine is the longest line a grep reads. Minified code passes
// bufio.Scanner's own 64 KiB limit.
const maxGrepLine = 1024 * 1024

// grepEmpty is the text of a grep that matched nothing. An empty result is a
// SUCCESS, and has to read like one: "no matches" alone is a fragment that an
// agent can just as easily read as a failure.
const grepEmpty = "no matches — the search completed successfully and the pattern was not found\n"

// GrepRequest is one content search. Pattern is RE2. Path optionally narrows
// it to a file or directory under the root; Glob filters file names (one
// segment). OutputMode is files_with_matches (default), content or count.
// HeadLimit <= 0 means DefaultGrepHeadLimit, MaxOutputBytes <= 0
// DefaultGrepMaxOutputBytes. Context > 0 sets both Before and After; none of
// the three goes above MaxGrepContext.
type GrepRequest struct {
	Pattern         string
	Path            string
	Glob            string
	OutputMode      string
	CaseInsensitive bool
	Multiline       bool
	HeadLimit       int
	MaxOutputBytes  int
	Before          int
	After           int
	Context         int
}

// Grep searches the contents of the files under root. It returns the rendered
// result and how many items it holds, in the mode's unit: files for
// files_with_matches and count, matching lines for content.
//
// Bounds: at most HeadLimit items, and output stops growing once it reaches
// MaxOutputBytes (a truncation line says so). The files are streamed and the
// search ends at the first match past a limit, so memory does not grow with
// the files, the matches or the context: at most the output, the lines around
// the current match (cut at MaxOutputBytes on each side) and one line over
// each of those limits, plus the names in the directories being walked. A
// context line that does not fit in MaxOutputBytes is left out; the matching
// line itself is not, so the output can pass it by that one line. A file
// holding a line longer than 1 MiB, or with a NUL byte in its first 8 KiB
// (binary), yields no matches; the first is known only once that line is read,
// so a search that ended earlier keeps its matches. A symlinked file is
// followed only when it resolves inside the root and outside the fence; a
// symlinked directory is never descended.
//
// Errors: ctx's error when it ends before the search does.
func Grep(ctx context.Context, root, fence string, req GrepRequest) (string, int, error) {
	if req.Pattern == "" {
		return "", 0, ErrPatternRequired
	}
	// Compile with the flags as a prefix group so a pattern that already
	// begins with (?...) does not double-stack.
	flags := ""
	if req.CaseInsensitive {
		flags += "i"
	}
	if req.Multiline {
		flags += "sm"
	}
	pat := req.Pattern
	if flags != "" {
		pat = "(?" + flags + ")" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return "", 0, fmt.Errorf("invalid regex: %v", err)
	}
	// Validate the optional glob filter up-front: a malformed one would make
	// every filepath.Match fail silently and read as "no matches".
	if req.Glob != "" {
		if _, gerr := filepath.Match(req.Glob, ""); gerr != nil {
			return "", 0, fmt.Errorf("invalid glob pattern: %v", gerr)
		}
	}

	// The walk starts at a REAL path: a walk does not descend a root that is
	// itself a symlink. Results are relative to the walk root, so the output
	// is unchanged.
	rootResolved, err := resolveRoot(root)
	if err != nil {
		return "", 0, err
	}
	searchRoot := rootResolved
	if req.Path != "" {
		target := req.Path
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}
		resolved, rerr := resolveUnderShown(rootResolved, target, req.Path)
		if rerr == nil {
			rerr = OutsideFence(fence, resolved)
		}
		if rerr != nil {
			return "", 0, rerr
		}
		searchRoot = resolved
	}

	mode := req.OutputMode
	if mode == "" {
		mode = "files_with_matches"
	}
	switch mode {
	case "files_with_matches", "content", "count":
	default:
		return "", 0, fmt.Errorf("unknown output_mode %q (want files_with_matches|content|count)", mode)
	}
	headLimit := req.HeadLimit
	if headLimit <= 0 {
		headLimit = DefaultGrepHeadLimit
	}
	maxBytes := req.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = DefaultGrepMaxOutputBytes
	}
	// Context overrides Before/After when set (as Claude Code's Grep does).
	before, after := req.Before, req.After
	if req.Context > 0 {
		before, after = req.Context, req.Context
	}
	moreBefore, moreAfter := before > MaxGrepContext, after > MaxGrepContext
	before, after = min(before, MaxGrepContext), min(after, MaxGrepContext)

	vfs, err := openResolved(rootResolved, fence)
	if err != nil {
		return "", 0, err
	}
	defer vfs.Close()
	startRel, err := vfs.Rel(searchRoot)
	if err != nil {
		return "", 0, err
	}
	g := &grepSearch{re: re, mode: mode, headLimit: headLimit, maxBytes: maxBytes, before: before, after: after,
		moreBefore: moreBefore, moreAfter: moreAfter}
	// The walk visits files in the order of their paths, which is the order of
	// the output, so each file is rendered as it is read.
	err = vfs.WalkPaths(ctx, startRel, func(dir *os.Root, path string, d fs.DirEntry) bool {
		if req.Glob != "" {
			if matched, gerr := filepath.Match(req.Glob, d.Name()); gerr != nil || !matched {
				return true
			}
		}
		f, ok := openWalked(vfs, fence, searchRoot, dir, path, d)
		if !ok {
			return true // skip silently: permission / disappeared / swapped / outside
		}
		defer f.Close()
		g.file(ctx, f, path)
		return !g.truncated
	})
	if err != nil {
		return "", 0, err
	}

	if g.lowered {
		fmt.Fprintf(&g.out, "\n[context limited to %d lines before and after each match]\n", MaxGrepContext)
	}
	if g.truncated {
		fmt.Fprintf(&g.out, "\n[truncated at head_limit=%d or max_bytes=%d]\n", headLimit, maxBytes)
	}
	if g.out.Len() == 0 {
		return grepEmpty, 0, nil
	}
	return g.out.String(), g.results, nil
}

// openWalked opens one walked file through vfs. A symlinked entry is
// re-checked against the root and the fence before it is opened, so an
// in-root symlink pointing outside the root can't leak out-of-root file
// contents. start is the walk's symlink-free starting path.
func openWalked(vfs *VolumeFS, fence, start string, dir *os.Root, path string, d fs.DirEntry) (*os.File, bool) {
	if d.Type()&fs.ModeSymlink == 0 {
		f, err := vfs.OpenIn(dir, d.Name())
		return f, err == nil
	}
	// Symlink containment: the walk never descends a symlinked DIR, but it
	// still yields a symlinked FILE entry. An in-root symlink to /etc/passwd
	// (plantable via a rw volume, or pre-existing in a mounted dir) must not
	// leak out-of-root file CONTENTS. Resolve the entry and re-assert it is
	// inside the root: an in-root symlink resolves to its real in-root path
	// (still grepped, opened through the root); one that escapes is skipped,
	// never opened.
	abs := filepath.Join(start, path)
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, false // dangling / unreadable symlink
	}
	if RelInsideRoot(vfs.dir, abs, resolved) != nil {
		return nil, false // escapes the root
	}
	if OutsideFence(fence, resolved) != nil {
		return nil, false // a symlink into the fence
	}
	rel, err := vfs.Rel(resolved)
	if err != nil {
		return nil, false
	}
	f, err := vfs.Open(rel)
	return f, err == nil
}

// grepSearch is one search's limits and what it has rendered so far.
type grepSearch struct {
	re            *regexp.Regexp
	mode          string
	headLimit     int
	maxBytes      int
	before, after int
	// More context was asked for than before and after allow.
	moreBefore, moreAfter bool

	out       bytes.Buffer
	results   int
	truncated bool // a limit was reached; the search is over
	lowered   bool // MaxGrepContext left out lines that were asked for
}

// file searches one opened file and renders its matches under the name rel. A
// file it cannot read to where the search ends is skipped silently: what it
// rendered is taken back.
func (g *grepSearch) file(ctx context.Context, f io.ReadSeeker, rel string) {
	// Binary detection: peek the first 8 KiB; refuse if NUL byte
	// present. Mirrors ripgrep's heuristic.
	peek := make([]byte, 8*1024)
	n, _ := f.Read(peek)
	if bytes.IndexByte(peek[:n], 0) >= 0 {
		return
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return
	}
	sc := bufio.NewScanner(ctxReader{ctx, f})
	sc.Buffer(make([]byte, 64*1024), maxGrepLine)

	outLen, results, lowered := g.out.Len(), g.results, g.lowered
	matched := false
	if g.mode == "content" {
		matched = g.content(sc, rel)
	} else {
		count := 0
		for sc.Scan() {
			// One match is all files_with_matches needs, but the file is still
			// read to its end: a line too long further on skips it.
			if (count == 0 || g.mode == "count") && g.re.Match(sc.Bytes()) {
				count++
			}
		}
		if matched = count > 0 && sc.Err() == nil; matched {
			// The limits are checked BEFORE a write so a result set that
			// exactly fills head_limit gets no spurious truncation marker.
			switch {
			case g.results >= g.headLimit:
				g.truncated = true
				return
			case g.mode == "count":
				fmt.Fprintf(&g.out, "%s:%d\n", rel, count)
			default:
				g.out.WriteString(rel + "\n")
			}
			g.results++
		}
	}
	if sc.Err() != nil {
		g.out.Truncate(outLen)
		g.results, g.lowered, g.truncated = results, lowered, false
		return
	}
	if matched && g.out.Len() >= g.maxBytes {
		g.truncated = true
	}
}

// content renders sc's matching lines with their context, and reports whether
// there was one. It holds only the lines around the current one. Each side
// stops growing once it alone fills maxBytes: output ends there, so a line
// farther out would not be shown.
func (g *grepSearch) content(sc *bufio.Scanner, rel string) bool {
	var (
		prev, next           []string // the lines before, and from, the current one
		prevBytes, nextBytes int
		matched              bool
	)
	read := func() bool {
		if !sc.Scan() {
			return false
		}
		next = append(next, sc.Text())
		nextBytes += len(sc.Bytes())
		return true
	}
	for num := 1; len(next) > 0 || read(); num++ {
		line := next[0]
		next[0] = "" // the array outlives the reslice; the line must not
		next = next[1:]
		nextBytes -= len(line)

		if g.re.MatchString(line) {
			matched = true
			if g.results >= g.headLimit || g.out.Len() >= g.maxBytes {
				g.truncated = true
				return matched
			}
			for len(next) < g.after && nextBytes < g.maxBytes && read() {
			}
			if g.moreBefore && num-1 > g.before || g.moreAfter && len(next) >= g.after && (len(next) > g.after || read()) {
				g.lowered = true
			}
			g.match(rel, num, line, prev, next[:max(0, min(g.after, len(next)))])
			if g.truncated {
				return matched
			}
		}

		if g.before > 0 {
			prev = append(prev, line)
			prevBytes += len(line)
			for len(prev) > g.before || prevBytes-len(prev[0]) >= g.maxBytes {
				prevBytes -= len(prev[0])
				prev[0] = ""
				prev = prev[1:]
			}
		}
	}
	return matched
}

// match renders one matching line with its context. Context that does not fit
// in maxBytes is left out, the lines farthest from the match first, and ends
// the search.
func (g *grepSearch) match(rel string, num int, line string, before, after []string) {
	hit := fmt.Sprintf("%s:%d:%s\n", rel, num, line)
	room := g.maxBytes - g.out.Len() - len(hit)
	fits := func(l string) bool {
		if len(l) > room {
			return false
		}
		room -= len(l)
		return true
	}
	kept := make([]string, 0, len(before)) // nearest first
	for i := len(before) - 1; i >= 0; i-- {
		l := fmt.Sprintf("%s-%d-%s\n", rel, num-len(before)+i, before[i])
		if !fits(l) {
			g.truncated = true
			break
		}
		kept = append(kept, l)
	}
	for i := len(kept) - 1; i >= 0; i-- {
		g.out.WriteString(kept[i])
	}
	g.out.WriteString(hit)
	for i, l := range after {
		l = fmt.Sprintf("%s-%d-%s\n", rel, num+1+i, l)
		if !fits(l) {
			g.truncated = true
			break
		}
		g.out.WriteString(l)
	}
	g.results++
}

// ctxReader ends a read of a large file when ctx does.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
