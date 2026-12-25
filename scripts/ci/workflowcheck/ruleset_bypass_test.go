package workflowcheck

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestRulesetFile_MainDeclaresNoBypass: ruleset-bypass-history.sh accepts the
// bypass a ruleset's file declares, so a bypass written into main-protect.json
// would switch that check off for `main`.
func TestRulesetFile_MainDeclaresNoBypass(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "rulesets", "main-protect.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rs struct {
		Bypass *[]json.RawMessage `json:"bypass_actors"`
	}
	if err := json.Unmarshal(raw, &rs); err != nil {
		t.Fatal(err)
	}
	if rs.Bypass == nil || len(*rs.Bypass) != 0 {
		t.Fatal("main-protect.json must declare an empty bypass_actors list")
	}
}

// TestRulesetBypassHistory_AcceptsOnlyTheDeclaredBypass runs the script against
// a fake gh serving one ruleset with one saved version.
func TestRulesetBypassHistory_AcceptsOnlyTheDeclaredBypass(t *testing.T) {
	for _, bin := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is not installed", bin)
		}
	}
	const admin = `{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"always"}`
	const writer = `{"actor_id":4,"actor_type":"RepositoryRole","bypass_mode":"always"}`
	cases := []struct {
		name, ruleset, bypass string
		wantOK                bool
	}{
		{"main with none", "main-protect", `[]`, true},
		{"main with the admin", "main-protect", `[` + admin + `]`, false},
		{"tags with the admin", "tags-protect", `[` + admin + `]`, true},
		{"tags with none", "tags-protect", `[]`, true},
		{"tags with one more", "tags-protect", `[` + admin + `,` + writer + `]`, false},
		{"tags with another", "tags-protect", `[` + writer + `]`, false},
		{"tags unreadable", "tags-protect", `null`, false},
		{"a ruleset with no file", "other", `[` + admin + `]`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			gh := fmt.Sprintf(`#!/usr/bin/env bash
case "$*" in
*history/7*) echo '{"updated_at":"%[1]s","state":{"bypass_actors":%[2]s}}' ;;
*history*) echo '[{"version_id":7,"updated_at":"%[1]s"}]' ;;
*rulesets/1*) echo '%[3]s' ;;
*) echo 1 ;;
esac
`, time.Now().UTC().Format(time.RFC3339), tc.bypass, tc.ruleset)
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", filepath.Join("..", "ruleset-bypass-history.sh"))
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "LOOKBACK_DAYS=8")
			out, err := cmd.CombinedOutput()
			if _, exited := err.(*exec.ExitError); err != nil && !exited {
				t.Fatal(err)
			}
			if (err == nil) != tc.wantOK {
				t.Fatalf("passed = %v, want %v\n%s", err == nil, tc.wantOK, out)
			}
		})
	}
}
