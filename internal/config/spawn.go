package config

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/skillmatch"
)

// SpawnList is an agent's `spawn:` list (RFC HV): the agent names, or
// `/`-globs, its Agent tool may start a child under. An entry is matched by
// the `skills:` matcher (`*` one segment, `**` any number); a `-pattern` entry
// denies and beats every allow entry.
//
// It is tri-state, so it is always held as a *SpawnList:
//   - nil: no bound from the definition (the default, as before the field);
//   - an empty list: the agent may start no child;
//   - a list: a child starts only under a name one allow entry matches and no
//     deny entry does. A list of deny entries alone allows nothing.
type SpawnList []string

// MarshalJSON writes an empty list as [] even when it is a nil slice: a
// pointer to a nil list means "spawn nothing", and null would read back as an
// unset field — unbounded. The widening would depend on every producer
// building the slice with make.
func (s SpawnList) MarshalJSON() ([]byte, error) {
	if s == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]string(s))
}

// SpawnAllows reports whether an agent whose `spawn:` list is s may start a
// child that runs under the name child. A nil list allows every name.
func SpawnAllows(s *SpawnList, child string) bool {
	if s == nil {
		return true
	}
	// skillmatch.Allowed treats a list with no allow entry as a blacklist;
	// spawn: does not. A list names what may start, so with no allow entry
	// nothing may.
	return skillmatch.HasPositive(*s) && skillmatch.Allowed(*s, child)
}

// CloneSpawn returns a copy of s that shares no backing array with it.
func CloneSpawn(s *SpawnList) *SpawnList {
	if s == nil {
		return nil
	}
	out := make(SpawnList, len(*s))
	copy(out, *s)
	return &out
}

// ValidateSpawn refuses a `spawn:` entry that is not an agent name or a
// `/`-glob over agent names: empty, a sign with nothing after it, an empty
// segment, a `.` or `..` segment (a team-local `./x` name is resolved to the
// team's full name before it is matched, so it would never match), or a space
// or control character.
func ValidateSpawn(s *SpawnList) error {
	if s == nil {
		return nil
	}
	for i, entry := range *s {
		if err := validateSpawnEntry(entry); err != nil {
			return fmt.Errorf("spawn[%d]: %w", i, err)
		}
	}
	return nil
}

func validateSpawnEntry(entry string) error {
	pat := entry
	if pat != "" && (pat[0] == '+' || pat[0] == '-') {
		pat = pat[1:]
	}
	if pat == "" {
		return fmt.Errorf("entry %q names no agent", entry)
	}
	for _, seg := range strings.Split(pat, "/") {
		if seg == "" {
			return fmt.Errorf("entry %q has an empty segment", entry)
		}
		if seg == "." || seg == ".." {
			return fmt.Errorf("entry %q has a %q segment; name the agent by its full name", entry, seg)
		}
		for i := 0; i < len(seg); i++ {
			if c := seg[i]; c < 0x21 || c == 0x7f {
				return fmt.Errorf("entry %q has a space or control character", entry)
			}
		}
	}
	return nil
}

// spawnWarnings names each allow entry of agent name's `spawn:` list that
// matches no agent this configuration declares. Advisory only: the agent it
// names may be registered at run time.
func spawnWarnings(name string, a AgentDef, agents map[string]AgentDef) []string {
	if a.Spawn == nil {
		return nil
	}
	names := make([]string, 0, len(agents))
	for n := range agents {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []string
	for _, entry := range *a.Spawn {
		if strings.HasPrefix(entry, "-") {
			continue
		}
		matched := false
		for _, n := range names {
			if skillmatch.Allowed([]string{entry}, n) {
				matched = true
				break
			}
		}
		if !matched {
			out = append(out, fmt.Sprintf("agent %q: spawn entry %q matches no agent this configuration declares; it may still match one registered at run time", name, entry))
		}
	}
	return out
}
