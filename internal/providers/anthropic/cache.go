package anthropic

import (
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// cache.go — where the prompt-cache breakpoints go (RFC IL §3.2).
//
// The prefix is tools, then system, then messages, so the system breakpoint
// caches the tools as well. The API takes at most four breakpoints and reads a
// cached prefix only where one of them, or one of the 20 positions before it,
// ends exactly where an earlier call wrote one. The slots are spent in this
// order:
//
//  1. the last cacheable system block: one breakpoint for the whole group (the
//     oauth driver's identity block is in it);
//  2. the last block of the last message: this call writes everything up to
//     here, so the next call reads it. With UncachedTail, the last block of
//     the message before the last: a suggestion call's appended instruction
//     is read by no later call, so it is left out of what the call writes;
//  3. a lookback breakpoint when the messages added since the previous call's
//     conversation breakpoint span more than lookbackSpan positions: at that
//     distance the conversation breakpoint's own lookback no longer reaches the
//     previous write, and the read falls back to the system prompt alone (RFC
//     IL §8, arm B). One lookback breakpoint is enough: it reads the previous
//     write and the conversation breakpoint writes the rest;
//  4. the caller's own Cacheable flags on message blocks, latest first, while a
//     slot is free. The rest are dropped.
//
// The marking is done from the final message list of each request, with no
// state kept between calls, so a request whose prefix the loop rewrote
// (compaction, a fallback to another model) simply gets fresh breakpoints.
//
// Breakpoints on a prefix below the model's minimum cacheable size write
// nothing and cost nothing; the API decides that, so no tokens are counted
// here.

// maxBreakpoints is the API's limit on cache_control breakpoints per request.
const maxBreakpoints = 4

// lookbackSpan is how many positions past the previous call's breakpoint the
// lookback breakpoint goes. The API looks back about 20 positions from a
// breakpoint; 15 leaves a margin under that.
const lookbackSpan = 15

// cacheTTL1h is the only TTL sent; the API's default is 5m.
const cacheTTL1h = "1h"

// placeBreakpoints marks the request's breakpoints. cacheableSystem[i] says
// whether w.System[i] came from a Cacheable block. With opts.Conversation
// unset only the system breakpoint is placed, the request before RFC IL.
func placeBreakpoints(w *wireRequest, cacheableSystem []bool, opts providers.PromptCacheOptions) {
	cc := func() *wireCacheControl {
		c := &wireCacheControl{Type: "ephemeral"}
		if opts.TTL == cacheTTL1h {
			c.TTL = cacheTTL1h
		}
		return c
	}
	used := 0
	for i := len(cacheableSystem) - 1; i >= 0; i-- {
		if cacheableSystem[i] {
			w.System[i].CacheControl = cc()
			used++
			break
		}
	}

	callerFlags := 0
	for _, m := range w.Messages {
		for _, b := range m.Content {
			if b.callerCacheable {
				callerFlags++
			}
		}
	}
	if !opts.Conversation {
		if callerFlags > 0 {
			slog.Debug("anthropic: dropped cacheable flags on message blocks; prompt_cache.conversation is off",
				"dropped", callerFlags)
		}
		return
	}

	ps := messagePositions(w.Messages)
	mark := func(p blockPos) bool {
		b := &w.Messages[p.msg].Content[p.block]
		if b.CacheControl != nil || used >= maxBreakpoints {
			return false
		}
		b.CacheControl = cc()
		used++
		return true
	}

	last := len(ps.list) - 1
	if opts.UncachedTail && len(w.Messages) >= 2 {
		// The conversation breakpoint goes on the message before the last
		// (RFC IS §4.3): its last markable position at the latest.
		last = ps.lastOf[len(w.Messages)-2]
		for k := len(w.Messages) - 3; last < 0 && k >= 0; k-- {
			last = ps.lastOf[k]
		}
	}
	for last >= 0 && !ps.list[last].markable {
		last--
	}
	if last < 0 {
		return
	}
	mark(ps.list[last].end)

	if prev := ps.previousBreakpoint(); last-prev > lookbackSpan {
		// The latest markable position at or before prev+lookbackSpan, and
		// still after prev: a position that is a thinking block alone cannot
		// carry a breakpoint, so step back from it.
		for t := prev + lookbackSpan; t > prev; t-- {
			if ps.list[t].markable {
				mark(ps.list[t].end)
				break
			}
		}
	}

	dropped := 0
	for i := len(w.Messages) - 1; i >= 0; i-- {
		content := w.Messages[i].Content
		for j := len(content) - 1; j >= 0; j-- {
			if !content[j].callerCacheable || content[j].CacheControl != nil {
				continue
			}
			if !markableBlock(content[j]) || !mark(blockPos{msg: i, block: j}) {
				dropped++
			}
		}
	}
	if dropped > 0 {
		slog.Debug("anthropic: dropped cacheable flags on message blocks beyond the breakpoint limit",
			"dropped", dropped, "limit", maxBreakpoints)
	}
}

// blockPos names one block of the request's messages.
type blockPos struct{ msg, block int }

// position is one position of the conversation as the lookback counts them:
// a block, or a run of consecutive tool_use blocks, or a run of consecutive
// tool_result blocks. A breakpoint for it goes on its last block.
type position struct {
	end      blockPos
	markable bool
}

type positions struct {
	list []position
	// lastOf[i] is the index in list of message i's last position, or -1 when
	// the message has no content.
	lastOf []int
	msgs   []wireMessage
}

// messagePositions counts the messages' positions in order. A run never spans
// two messages: a tool_use run ends its assistant message, and the
// tool_result run starts the next user message.
func messagePositions(msgs []wireMessage) positions {
	ps := positions{lastOf: make([]int, len(msgs)), msgs: msgs}
	for i, m := range msgs {
		ps.lastOf[i] = -1
		for j, b := range m.Content {
			n := len(ps.list)
			runs := b.Type == "tool_use" || b.Type == "tool_result"
			if j > 0 && runs && m.Content[j-1].Type == b.Type {
				ps.list[n-1].end = blockPos{msg: i, block: j}
				ps.list[n-1].markable = markableBlock(b)
			} else {
				ps.list = append(ps.list, position{end: blockPos{msg: i, block: j}, markable: markableBlock(b)})
			}
			ps.lastOf[i] = len(ps.list) - 1
		}
	}
	return ps
}

// previousBreakpoint is the position the previous call's conversation
// breakpoint was on, or -1 (only the system prompt is cached) on a first call.
//
// No state is kept between calls; it is read off the messages. The previous
// call ended with the message the latest assistant turn answered, so its
// breakpoint was on the last block of the message before that turn. If that
// block could not carry one, the real breakpoint sat a position earlier: the
// count here is one short, which the 15-of-20 margin absorbs.
func (ps positions) previousBreakpoint() int {
	for i := len(ps.msgs) - 2; i >= 1; i-- {
		if ps.msgs[i].Role != "assistant" {
			continue
		}
		for k := i - 1; k >= 0; k-- {
			if ps.lastOf[k] >= 0 {
				return ps.lastOf[k]
			}
		}
		return -1
	}
	return -1
}

// markableBlock reports whether a block may carry cache_control. A thinking
// block may not, and an empty text block is refused by the API whatever it
// carries.
func markableBlock(b wireContentBlock) bool {
	switch b.Type {
	case "thinking", "redacted_thinking":
		return false
	case "text":
		return b.Text != ""
	}
	return true
}
