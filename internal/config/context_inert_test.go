package config

import (
	"strings"
	"testing"
)

// A compaction setting that does nothing in the agent's context mode is
// reported with the knob that works instead; one that works, or that the
// agent never wrote, is not. An advisory on a live or default setting is the
// noise this channel has already been rescued from twice.
func TestInertContextSettings_ReportsOnlyASettingThatDoesNothing(t *testing.T) {
	const flush, harvest = "compaction.memory_flush", "context.harvest_to_memory"
	mode := func(m string) *Context { return &Context{Mode: &m} }
	for _, c := range []struct {
		name       string
		context    *Context
		compaction *Compaction
		want       []InertContextSetting
	}{
		// append is the one mode where the whole compaction path is live.
		{"no context block", nil, &Compaction{AutoCompactAtPct: new(70), MemoryFlush: new(true)}, nil},
		{"append", mode(ContextModeAppend), &Compaction{AutoCompactAtPct: new(70), MemoryFlush: new(true)}, nil},
		// memory_flush installs the banking callback, but the recap and stateful
		// paths both gate the actual bank on harvest_to_memory: the flag alone banks
		// nothing. With harvest on it is merely redundant, not dead.
		{"memory_flush without harvest", mode(ContextModeRecap), &Compaction{MemoryFlush: new(true)}, []InertContextSetting{{Setting: flush, Fix: harvest}}},
		{"memory_flush with harvest", &Context{Mode: new(ContextModeRecap), HarvestToMemory: new(true)}, &Compaction{MemoryFlush: new(true)}, nil},
		{"recap, no compaction block", mode(ContextModeRecap), nil, nil},
		{"recap, empty compaction block", mode(ContextModeRecap), &Compaction{}, nil},
		// ⚠️ autocompact_at_pct is live in EVERY mode. An advisory here once said it
		// "does nothing" outside append, which was true while compaction was
		// reachable only from append. It is now the BACKSTOP for every mode, and in
		// stateful it is what drives Σ eviction: telling an operator to delete it
		// would break the only bound that mode has. These rows keep the advisory from
		// being "restored" from the old RFC text.
		{"threshold, recap", mode(ContextModeRecap), &Compaction{AutoCompactAtPct: new(70)}, nil},
		{"threshold, stateful", mode(ContextModeStateful), &Compaction{AutoCompactAtPct: new(70)}, nil},
		{"threshold, auto", mode(ContextModeAuto), &Compaction{AutoCompactAtPct: new(80)}, nil},
	} {
		got := InertContextSettings(AgentDef{Context: c.context, Compaction: c.compaction})
		if len(got) != len(c.want) || len(got) == 1 && (got[0].Setting != c.want[0].Setting || got[0].Fix != c.want[0].Fix) {
			t.Errorf("%s: reported %+v, want %+v", c.name, got, c.want)
		}
	}
}

// The boot advisory names the agent, the dead setting and the fix: the three
// things an operator needs to act without opening the source. An advisory that
// does not name the live knob leaves the operator hunting.
func TestContextCompactionWarnings_NameTheAgentSettingAndFix(t *testing.T) {
	w := contextCompactionWarnings("chat/local", AgentDef{
		Context:    &Context{Mode: new(ContextModeRecap)},
		Compaction: &Compaction{AutoCompactAtPct: new(70), MemoryFlush: new(true)},
	})
	if len(w) != 1 {
		t.Fatalf("advisories = %q, want the memory_flush one alone", w)
	}
	for _, want := range []string{`agent "chat/local"`, "compaction.memory_flush", "context.harvest_to_memory"} {
		if !strings.Contains(w[0], want) {
			t.Errorf("advisory %q does not mention %q", w[0], want)
		}
	}
}
