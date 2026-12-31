package loop

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// context_evict_auto.go — what the runtime evicts without being asked (RFC JN
// P2): tool results by age and size, and the extra copies a repeated call
// leaves. Both are worked out from the history alone, so a resumed run picks
// the same results, and both are carried out by the code an agent's own
// request goes through.

const (
	evictSameOpen  = "[same result as an earlier call of "
	evictSameClose = " It is not repeated here. Call the tool again if that copy is no longer in context.]"

	evictReasonSuperseded = "a newer result of the same call follows"
)

// evictSameStub stands in for a result that repeated an earlier one. It makes
// no claim that the earlier copy is still there: that one can be evicted later.
func evictSameStub(toolName string, input json.RawMessage) string {
	return evictSameOpen + evictShownCall(toolName, input) + "." + evictSameClose
}

// isSameStub reports whether a tool_result is the stub of its own call's
// repeated result.
func isSameStub(c, call providers.ContentBlock) bool {
	return c.Text == evictSameStub(call.ToolName, call.ToolInput)
}

func evictReasonOlder(calls int) string {
	return fmt.Sprintf("older than %d model calls", calls)
}

// evictCallKey identifies a call by its tool and input, "" when the input is
// not JSON. The input is decoded and written again so that key order and
// spacing do not make two calls differ.
func evictCallKey(tool string, input json.RawMessage) string {
	var v any
	if len(input) == 0 {
		return tool + "\x00"
	}
	if json.Unmarshal(input, &v) != nil {
		return ""
	}
	return tool + "\x00" + compactJSON(v)
}

// evictCallOp is the call's `op`, "" when it has none.
func evictCallOp(input json.RawMessage) string {
	var in struct {
		Op string `json:"op"`
	}
	if json.Unmarshal(input, &in) != nil {
		return ""
	}
	return in.Op
}

// evictToolListed reports whether names holds the call: its tool, or its tool
// and op as `Tool.op`.
func evictToolListed(names []string, tool string, input json.RawMessage) bool {
	if len(names) == 0 {
		return false
	}
	withOp := ""
	if op := evictCallOp(input); op != "" {
		withOp = tool + "." + op
	}
	for _, n := range names {
		if n == tool || (withOp != "" && n == withOp) {
			return true
		}
	}
	return false
}

// callsAfterMessages is, for each message, how many model calls were answered
// after it: the age of what it holds.
func callsAfterMessages(msgs []providers.Message) []int {
	out, n := make([]int, len(msgs)), 0
	for i := len(msgs) - 1; i >= 0; i-- {
		out[i] = n
		if msgs[i].Role == "assistant" {
			n++
		}
	}
	return out
}

// repeatOf returns the index in refs of the full result that refs[i] repeats:
// the nearest earlier result of the same call, looking through stubs that say
// "same as before". -1 when there is none, or when that result was evicted.
func repeatOf(refs []toolResultRef, keys []string, i int) int {
	if keys[i] == "" {
		return -1
	}
	for j := i - 1; j >= 0; j-- {
		if keys[j] != keys[i] {
			continue
		}
		if refs[j].same {
			continue
		}
		if refs[j].evicted {
			return -1
		}
		return j
	}
	return -1
}

// sameResultEvictions lists the results of the round just answered that repeat
// an earlier result of the same call word for word. Only that round: its
// results are not in any cache yet, so replacing them costs nothing. A result
// whose earlier copy the agent has asked to evict is kept, or both would go.
func sameResultEvictions(msgs []providers.Message, asked PendingEvictions) PendingEvictions {
	lastAnswer := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			lastAnswer = i
			break
		}
	}
	refs := evictableResults(msgs)
	if len(refs) < 2 || refs[len(refs)-1].msg < lastAnswer {
		return nil
	}
	leaving := map[string]bool{}
	for _, p := range asked {
		leaving[p.ToolUseID] = true
	}
	keys := make([]string, len(refs))
	for i, r := range refs {
		keys[i] = evictCallKey(r.tool, r.input)
	}
	var out PendingEvictions
	for i, r := range refs {
		if r.msg < lastAnswer || r.evicted || r.images > 0 {
			continue
		}
		j := repeatOf(refs, keys, i)
		if j < 0 || refs[j].images > 0 || refs[j].text != r.text || leaving[refs[j].id] {
			continue
		}
		if _, shrinks := r.freesWith(evictSameStub(r.tool, r.input)); !shrinks {
			continue
		}
		out = append(out, PendingEviction{ToolUseID: r.id, Trigger: evictTriggerDuplicate})
		// The next one in this round compares with the copy that stays.
		refs[i].evicted, refs[i].same = true, true
	}
	return out
}

// policyEvictions lists what the block's automatic rules would evict from msgs
// now, leaving out what asked already holds: results past the policy's age and
// size, and earlier results of a read that has since returned something else.
func policyEvictions(msgs []providers.Message, block *config.ContextEvict, readsOnly func(tool string, input json.RawMessage) bool, asked PendingEvictions) PendingEvictions {
	policy, byAge := block.AutoPolicy()
	changed := block.DedupeChanged()
	if !byAge && !changed {
		return nil
	}
	refs := evictableResults(msgs)
	if len(refs) == 0 {
		return nil
	}
	taken := map[string]bool{}
	for _, p := range asked {
		taken[p.ToolUseID] = true
	}
	age := callsAfterMessages(msgs)
	keys := make([]string, len(refs))
	// lastUse is the age of the newest result of each call. A call the agent
	// has just repeated is in use, whatever the age of its first result.
	lastUse := map[string]int{}
	newest := map[string]int{}
	for i, r := range refs {
		keys[i] = evictCallKey(r.tool, r.input)
		if keys[i] != "" {
			lastUse[keys[i]] = age[r.msg] // refs are in order, so the last write is the newest
			newest[keys[i]] = i
		}
	}
	var out PendingEvictions
	add := func(r toolResultRef, reason, trigger string) {
		if taken[r.id] {
			return
		}
		if _, shrinks := r.frees(reason); !shrinks {
			return
		}
		taken[r.id] = true
		out = append(out, PendingEviction{ToolUseID: r.id, Reason: reason, Trigger: trigger})
	}
	if changed {
		for i, r := range refs {
			n, ok := newest[keys[i]]
			// A newest result that is a stub says the call's current answer is
			// an earlier one; which of them is out of date is then unclear.
			if !ok || n == i || r.evicted || refs[n].evicted {
				continue
			}
			if refs[n].text == r.text && refs[n].images == 0 && r.images == 0 {
				continue
			}
			if readsOnly != nil && readsOnly(r.tool, r.input) {
				add(r, evictReasonSuperseded, evictTriggerSuperseded)
			}
		}
	}
	if byAge {
		reason := evictReasonOlder(policy.OlderThanCalls)
		for i, r := range refs {
			if r.evicted || i >= len(refs)-policy.KeepLast || r.weight() < policy.MinChars {
				continue
			}
			used := age[r.msg]
			if u, ok := lastUse[keys[i]]; ok {
				used = u
			}
			if used < policy.OlderThanCalls || evictToolListed(policy.ExcludeTools, r.tool, r.input) {
				continue
			}
			add(r, reason, evictTriggerPolicy)
		}
	}
	return out
}

// callReadsOnly reports whether a call only reads, for the rule that a newer
// result of a read replaces the earlier one. The agent's own list decides
// first; otherwise the tool says (tools.ReadOnlyCaller), and a tool that does
// not say is taken to write.
func (s *runState) callReadsOnly(tool string, input json.RawMessage) bool {
	var add, remove []string
	for _, n := range s.opts.Context.Evict.DuplicatesTools {
		if rest, minus := strings.CutPrefix(n, "-"); minus {
			remove = append(remove, rest)
		} else {
			add = append(add, n)
		}
	}
	if evictToolListed(remove, tool, input) {
		return false
	}
	if evictToolListed(add, tool, input) {
		return true
	}
	for _, t := range s.opts.Tools {
		if t.Name() == tool {
			r, ok := t.(tools.ReadOnlyCaller)
			return ok && r.CallReadsOnly(input)
		}
	}
	return false
}
