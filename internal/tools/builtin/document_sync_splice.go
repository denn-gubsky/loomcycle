package builtin

// document_sync_splice.go — RFC IC P3: the file a git sync writes, spliced from
// the file it read instead of written whole.
//
// P2 wrote the document's clean export over the file. That loses whatever the
// file's own writers put there that the export does not reproduce (spacing, a
// line before the first heading) and, in both directions, the parts the file
// keeps that this side does not hold: a part removed here (ruling Q6 never
// propagates a removal) and a part a hold conflict leaves as the remote has it.
//
// So the file is cut at its headings into segments, as parseLoomMarkdown reads
// headings (fenced code is literal), and the output is built in the local
// document's order: each local part takes the remote's own segment, bytes
// unchanged, when the remote's part already holds the same text at the same
// heading level, and the local export's segment otherwise; a remote part kept
// without a local counterpart follows the remote part it followed there. When
// every segment is the remote's, in the remote's order, the output is the
// remote's text byte for byte, and nothing is written.
//
// The output is read back before it is used: its parts must be exactly the
// intended ones, title and text, in order. A text that does not read back (a
// heading level the splice could not express) is refused, never written.

import (
	"errors"
	"strings"
)

// mdSegment is one heading of a Markdown text and the lines up to the next.
type mdSegment struct {
	level int
	title string
	raw   string
}

// splitMarkdownSegments cuts text at the headings parseLoomMarkdown reads,
// returning what precedes the first heading and one segment per heading. ok is
// false when the segments do not match the parsed chunks one for one (a
// loom-edges trailer swallowing a heading, say): such a text is not spliced.
func splitMarkdownSegments(text string) (pre string, segs []mdSegment, ok bool) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	var fence mdFence
	var b strings.Builder
	var cur *mdSegment
	flush := func() {
		if cur == nil {
			pre = b.String()
		} else {
			cur.raw = b.String()
			segs = append(segs, *cur)
		}
		b.Reset()
	}
	for i, line := range lines {
		nl := "\n"
		if i == len(lines)-1 {
			nl = ""
		}
		if c, run := mdFenceDelim(line); run > 0 {
			switch {
			case fence.run == 0:
				fence = mdFence{char: c, run: run}
			case c == fence.char && run >= fence.run:
				fence = mdFence{}
			}
		} else if fence.run == 0 {
			if m := mdHeadingRe.FindStringSubmatch(line); m != nil {
				flush()
				cur = &mdSegment{level: len(m[1]), title: strings.TrimSpace(m[2])}
			}
		}
		b.WriteString(line + nl)
	}
	flush()
	chunks, _ := parseLoomMarkdown(text)
	if len(chunks) != len(segs) {
		return pre, segs, false
	}
	for i := range chunks {
		if chunks[i].title != segs[i].title || chunks[i].level != segs[i].level {
			return pre, segs, false
		}
	}
	return pre, segs, true
}

// relevel rewrites a segment's heading to level.
func (s mdSegment) relevel(level int) string {
	if level == s.level {
		return s.raw
	}
	if level > 6 {
		level = 6
	}
	return strings.Repeat("#", level) + strings.TrimLeft(s.raw, "#")
}

// errGitSyncNoSplice: the file, or the document's export, cannot be cut into
// parts as it reads, or the spliced text does not read back as the parts meant.
var errGitSyncNoSplice = errors.New("the file cannot be merged part by part (its headings do not read back as its parts), so nothing was written")

// gitSpliceIn is what a splice is built from.
type gitSpliceIn struct {
	local gitLocalDoc
	// The remote as read: its text, parts and head.
	remoteText  string
	remoteParts []incomingPart
	remoteHead  mdChunk
	// localToRemote: a local part's remote part, by chunk id.
	localToRemote map[string]int
	// keepRemote: local parts whose remote version the file keeps (a hold).
	keepRemote map[string]bool
	// skipLocal: local parts the file does not get (removed there, Q6).
	skipLocal map[string]bool
	// keepUnmatched: a remote part with no local counterpart stays in the file
	// (both directions, Q6); a push drops it, as P2's whole-file write did.
	keepUnmatched bool
	// headRemote: the file keeps its own title and opening text.
	headRemote bool
}

// gitSpliceOut is the file a sync writes and how it maps back.
type gitSpliceOut struct {
	text string
	// partLocal names, for each part of text (in order, title excluded), the
	// local chunk it is ("" for a remote part kept with no local counterpart).
	partLocal []string
	changed   bool
	// written counts the parts the file takes from this side (replaced or
	// added) and dropped the parts it loses: what the mass-change guard counts.
	written, dropped int
}

type spliceItem struct {
	raw         string
	title, body string
	chunk       string
	remote      int // the remote segment index it reuses, -1 for none
}

// spliceGitFile builds the file. segs of the local document are its export cut
// at its headings, aligned with local.parts (segs[0] is the title's).
func spliceGitFile(in gitSpliceIn) (gitSpliceOut, error) {
	_, lsegs, lok := splitMarkdownSegments(in.local.text)
	if !lok || len(lsegs) != len(in.local.parts)+1 {
		return gitSpliceOut{}, errGitSyncNoSplice
	}
	rpre, rsegs, rok := splitMarkdownSegments(in.remoteText)
	if !rok || len(rsegs) != len(in.remoteParts)+1 {
		return gitSpliceOut{}, errGitSyncNoSplice
	}
	remoteTaken := map[int]bool{}
	for _, ri := range in.localToRemote {
		remoteTaken[ri] = true
	}
	var items []spliceItem
	out := gitSpliceOut{}
	// The title and opening text.
	if in.headRemote || (sameHead(in.local.headTitle, in.local.headBody, in.remoteHead.title, in.remoteHead.body) && rsegs[0].level == 1) {
		items = append(items, spliceItem{raw: rsegs[0].raw, title: in.remoteHead.title, body: in.remoteHead.body, remote: 0})
	} else {
		items = append(items, spliceItem{raw: lsegs[0].raw, title: in.local.headTitle, body: in.local.headBody, remote: -1})
		out.written++
	}
	// Remote parts with no local counterpart, kept after the part they followed.
	emitUnmatchedAfter := func(from int) {
		if !in.keepUnmatched {
			return
		}
		for rj := from; rj < len(in.remoteParts) && !remoteTaken[rj]; rj++ {
			rp := in.remoteParts[rj]
			items = append(items, spliceItem{raw: rsegs[rj+1].raw, title: rp.c.title, body: rp.c.body, remote: rj + 1})
			remoteTaken[rj] = true
		}
	}
	emitUnmatchedAfter(0)
	for i, lp := range in.local.parts {
		id := lp.c.oldID
		level := lsegs[i+1].level
		ri, mapped := in.localToRemote[id]
		switch {
		case mapped && in.keepRemote[id]:
			rp := in.remoteParts[ri]
			items = append(items, spliceItem{raw: rsegs[ri+1].relevel(level), title: rp.c.title, body: rp.c.body, chunk: id, remote: ri + 1})
		case mapped && sameGitPart(lp, in.remoteParts[ri]) && rsegs[ri+1].level == level:
			rp := in.remoteParts[ri]
			items = append(items, spliceItem{raw: rsegs[ri+1].raw, title: rp.c.title, body: rp.c.body, chunk: id, remote: ri + 1})
		case !mapped && in.skipLocal[id]:
			continue
		default:
			items = append(items, spliceItem{raw: lsegs[i+1].raw, title: lp.c.title, body: lp.c.body, chunk: id, remote: -1})
			out.written++
		}
		if mapped {
			emitUnmatchedAfter(ri + 1)
		}
	}
	for rj := range in.remoteParts {
		if !remoteTaken[rj] {
			emitUnmatchedAfter(rj)
		}
	}
	for ri := range in.remoteParts {
		if !remoteTaken[ri] {
			out.dropped++
		}
	}
	// Unchanged: every remote segment, each once, in the remote's order.
	same := len(items) == len(rsegs)
	for i, it := range items {
		if !same {
			break
		}
		same = it.remote == i && it.raw == rsegs[i].raw
	}
	if same {
		out.text = in.remoteText
	} else {
		out.changed = true
		// Each segment keeps its own trailing lines; one that has no blank
		// line before the next heading (the file's last, moved up) gets one.
		var b strings.Builder
		b.WriteString(rpre)
		for i, it := range items {
			raw := it.raw
			if !strings.HasSuffix(raw, "\n") {
				raw += "\n"
			}
			if i < len(items)-1 && !strings.HasSuffix(raw, "\n\n") {
				raw += "\n"
			}
			b.WriteString(raw)
		}
		out.text = strings.TrimRight(b.String(), "\n") + "\n"
	}
	// Read the text back: its parts must be exactly the items, in order.
	chunks, _ := parseLoomMarkdown(out.text)
	if len(chunks) != len(items) {
		return gitSpliceOut{}, errGitSyncNoSplice
	}
	for i, it := range items {
		if strings.TrimSpace(chunks[i].title) != strings.TrimSpace(it.title) || strings.TrimSpace(chunks[i].body) != strings.TrimSpace(it.body) {
			return gitSpliceOut{}, errGitSyncNoSplice
		}
		if i > 0 {
			out.partLocal = append(out.partLocal, it.chunk)
		}
	}
	return out, nil
}

// sameHead compares two titles and opening texts as sameGitPart compares parts.
func sameHead(t1, b1, t2, b2 string) bool {
	return strings.TrimSpace(t1) == strings.TrimSpace(t2) && strings.TrimSpace(b1) == strings.TrimSpace(b2)
}
