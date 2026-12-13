package config

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSpawnAllows_MatchesTheListTheRFCDescribes(t *testing.T) {
	list := func(e ...string) *SpawnList { l := SpawnList(e); return &l }
	for _, tc := range []struct {
		list  *SpawnList
		child string
		want  bool
	}{
		{nil, "agent/assistant", true},
		{list(), "chat/local", false},
		{list("chat/*"), "chat/local", true},
		{list("chat/*"), "agent/assistant", false},
		{list("chat/*"), "chat/a/b", false},
		{list("chat/**"), "chat/a/b", true},
		{list("chat/*", "-chat/admin"), "chat/admin", false},
		{list("-chat/admin", "chat/*"), "chat/local", true},
		{list("-chat/admin"), "chat/local", false}, // deny entries alone allow nothing
		{list("reviewer"), "reviewer", true},
		{list("*"), "agent/assistant", true},
	} {
		if got := SpawnAllows(tc.list, tc.child); got != tc.want {
			t.Errorf("SpawnAllows(%v, %q) = %v, want %v", tc.list, tc.child, got, tc.want)
		}
	}
}

// A pointer to a nil list is "spawn nothing": it must not encode as null,
// which reads back as unset (any child).
func TestSpawnList_NilListEncodesAsEmptyNotNull(t *testing.T) {
	var none SpawnList
	b, err := json.Marshal(struct {
		Spawn *SpawnList `json:"spawn,omitempty"`
	}{&none})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"spawn":[]}` {
		t.Errorf("encoded %s, want {\"spawn\":[]}", b)
	}
}

func TestSpawnList_YAMLKeepsUnsetAndEmptyApart(t *testing.T) {
	var a struct {
		Spawn *SpawnList `yaml:"spawn,omitempty"`
	}
	if err := yaml.Unmarshal([]byte("spawn: []\n"), &a); err != nil || a.Spawn == nil || len(*a.Spawn) != 0 {
		t.Errorf("spawn: [] decoded to %v (%v), want an empty list", a.Spawn, err)
	}
	a.Spawn = nil
	if err := yaml.Unmarshal([]byte("tools: [Agent]\n"), &a); err != nil || a.Spawn != nil {
		t.Errorf("no spawn key decoded to %v (%v), want unset", a.Spawn, err)
	}
}

func TestValidateSpawn_RefusesEntriesThatNameNoAgent(t *testing.T) {
	for _, bad := range []string{"", "-", "+", "chat//x", "/chat", "./local", "chat/..", "a b", "tab\tx"} {
		l := SpawnList{bad}
		if err := ValidateSpawn(&l); err == nil || !strings.Contains(err.Error(), "spawn[0]") {
			t.Errorf("entry %q: err = %v, want refused naming spawn[0]", bad, err)
		}
	}
	good := SpawnList{"chat/*", "-chat/admin", "+worker/**", "reviewer", "gpt-4.1-agent"}
	if err := ValidateSpawn(&good); err != nil {
		t.Errorf("valid list refused: %v", err)
	}
}

const spawnHead = `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  chat/local:
    system_prompt: local
  chat/medium:
    system_prompt: medium
    tools: [Agent]
`

func TestLoad_SpawnReachesTheAgentAndAMalformedEntryIsRefused(t *testing.T) {
	cfg, err := loadYAMLString(t, spawnHead+"    spawn: [chat/*, worker/*, -chat/admin]\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Agents["chat/medium"].Spawn; got == nil || strings.Join(*got, ",") != "chat/*,worker/*,-chat/admin" {
		t.Errorf("Spawn = %v, want the declared list", got)
	}
	if cfg.Agents["chat/local"].Spawn != nil {
		t.Errorf("an agent with no spawn key has Spawn %v, want unset", *cfg.Agents["chat/local"].Spawn)
	}
	var warned []string
	for _, w := range cfg.Warnings {
		if strings.Contains(w, "spawn entry") {
			warned = append(warned, w)
		}
	}
	if len(warned) != 1 || !strings.Contains(warned[0], `"worker/*"`) {
		t.Errorf("spawn warnings = %v, want one naming worker/* only", warned)
	}

	if _, err := loadYAMLString(t, spawnHead+"    spawn: [\"chat//x\"]\n"); err == nil || !strings.Contains(err.Error(), "spawn[0]") {
		t.Errorf("load accepted a malformed spawn entry: %v", err)
	}
}
