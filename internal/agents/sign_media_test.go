package agents

import (
	"encoding/json"
	"testing"
)

// TestSign_Media_IsContentIdentifyingAndAbsentIsStable — an agent's media block
// changes what its runs make and spend, so it changes the hash; an agent
// without it, or with the empty object a substrate read can produce, hashes as
// before the field existed.
func TestSign_Media_IsContentIdentifyingAndAbsentIsStable(t *testing.T) {
	base := AgentContent{Name: "researcher", SystemPrompt: "be thorough", Tools: []string{"WebFetch", "Read"}, MaxTokens: 8192}
	const pinned = "sha256:e03953f0f2b43b6e9521b0c5e3f31cdddad6c3d3e907deb8172cd4c959de105e" // TestSign_KnownVector
	if got := Sign(base); got != pinned {
		t.Fatalf("an agent without media re-hashed: %s", got)
	}
	read, err := FromOverlay(json.RawMessage(`{"name":"researcher","system_prompt":"be thorough","tools":["WebFetch","Read"],"max_tokens":8192,"media":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := Sign(read); got != pinned {
		t.Errorf(`"media":{} hashes %s, want the absent hash`, got)
	}
	seen := map[string]string{pinned: "absent"}
	for name, m := range map[string]Media{
		"profiles": {Profiles: []string{"photo"}},
		"defaults": {Defaults: map[string]string{"picture": "photo"}},
		"pictures": {MaxPicturesPerRun: 3},
		"seconds":  {MaxAudioSecondsPerRun: 3},
		"cost":     {MaxCostPerRun: 0.5},
	} {
		c := base
		c.Media = &m
		h := Sign(c)
		if prev, dup := seen[h]; dup {
			t.Errorf("%s hashes as %s", name, prev)
		}
		seen[h] = name
	}
}
