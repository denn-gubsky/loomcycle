package config

import (
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// AgentMedia is an agent's `media:` block (yaml, and the AgentDef create/fork
// overlay): which of the operator's profiles its Media calls may name, which
// answers a call that names none, and lower caps.
//
// IT ONLY NARROWS, like AgentDecision: a profile outside the operator's list
// and a cap above the operator's are refused when the agent is authored. The
// grant is the Media tool itself; unset, the agent may use every profile under
// the operator's caps. Content-identifying.
type AgentMedia struct {
	// Profiles are the profiles a call may name. Empty = the operator's list.
	Profiles []string `json:"profiles,omitempty" yaml:"profiles"`
	// Defaults names a profile per value of makes; each must be one the agent
	// may use.
	Defaults map[string]string `json:"defaults,omitempty" yaml:"defaults"`
	// MaxPicturesPerRun bounds this agent's own run. 0 = the operator's.
	MaxPicturesPerRun int `json:"max_pictures_per_run,omitempty" yaml:"max_pictures_per_run"`
	// MaxAudioSecondsPerRun bounds the sound this agent's own run asks for.
	// 0 = the operator's.
	MaxAudioSecondsPerRun int `json:"max_audio_seconds_per_run,omitempty" yaml:"max_audio_seconds_per_run"`
	// MaxCostPerRun bounds what this agent's own run spends. 0 = the
	// operator's: an agent cannot lift a cap, so 0 needs no meaning of its own.
	MaxCostPerRun float64 `json:"max_cost_per_run,omitempty" yaml:"max_cost_per_run"`
}

func (a *AgentMedia) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "media", nil, reflect.TypeOf(*a)); err != nil {
		return err
	}
	type plain AgentMedia
	return n.Decode((*plain)(a))
}

// IsZero reports whether nothing is set, so an empty block collapses to nil and
// an agent that never mentions it keeps its content hash.
func (a *AgentMedia) IsZero() bool {
	return a == nil || (len(a.Profiles) == 0 && len(a.Defaults) == 0 && a.MaxPicturesPerRun == 0 &&
		a.MaxAudioSecondsPerRun == 0 && a.MaxCostPerRun == 0)
}

// Clone returns a copy that shares nothing with a, or nil for an empty block.
func (a *AgentMedia) Clone() *AgentMedia {
	if a.IsZero() {
		return nil
	}
	out := *a
	out.Profiles = slices.Clone(a.Profiles)
	out.Defaults = maps.Clone(a.Defaults)
	return &out
}

// Validate checks the block against itself.
func (a *AgentMedia) Validate() error {
	if a.IsZero() {
		return nil
	}
	seen := map[string]bool{}
	for _, p := range a.Profiles {
		if strings.TrimSpace(p) == "" {
			return fmt.Errorf("media.profiles: an entry is empty")
		}
		if seen[p] {
			return fmt.Errorf("media.profiles: %q is listed twice", p)
		}
		seen[p] = true
	}
	for _, makes := range sortedKeys(a.Defaults) {
		if _, ok := mediaMakes[makes]; !ok {
			return fmt.Errorf("media.defaults: %q is not one of %s", makes, strings.Join(sortedKeys(mediaMakes), ", "))
		}
		if name := a.Defaults[makes]; len(a.Profiles) > 0 && !seen[name] {
			return fmt.Errorf("media.defaults.%s: %q is not one of media.profiles %v", makes, name, a.Profiles)
		}
	}
	if a.MaxPicturesPerRun < 0 {
		return fmt.Errorf("media.max_pictures_per_run must be >= 0, got %d", a.MaxPicturesPerRun)
	}
	if a.MaxAudioSecondsPerRun < 0 {
		return fmt.Errorf("media.max_audio_seconds_per_run must be >= 0, got %d", a.MaxAudioSecondsPerRun)
	}
	if a.MaxCostPerRun < 0 || math.IsNaN(a.MaxCostPerRun) || math.IsInf(a.MaxCostPerRun, 0) {
		return fmt.Errorf("media.max_cost_per_run must be an amount >= 0, got %v", a.MaxCostPerRun)
	}
	return nil
}

// CheckAgentMedia refuses a block that names a profile the operator does not
// offer or raises a cap. The one check both planes share: operator yaml at
// load, a runtime-authored definition at create/fork.
func (c *Config) CheckAgentMedia(a *AgentMedia) error {
	if a.IsZero() {
		return nil
	}
	if err := a.Validate(); err != nil {
		return err
	}
	op := c.Media.Resolved()
	if !op.Enabled() {
		return fmt.Errorf("media: this deployment declares no media profiles, so an agent cannot narrow them")
	}
	for _, p := range a.Profiles {
		if _, ok := op.Profiles[p]; !ok {
			return fmt.Errorf("media.profiles: %q is not one of the operator's profiles %v", p, op.ProfileNames())
		}
	}
	for _, makes := range sortedKeys(a.Defaults) {
		name := a.Defaults[makes]
		p, ok := op.Profiles[name]
		if !ok {
			return fmt.Errorf("media.defaults.%s: %q is not one of the operator's profiles %v", makes, name, op.ProfileNames())
		}
		if p.Makes != makes {
			return fmt.Errorf("media.defaults.%s: profile %q makes %s", makes, name, p.Makes)
		}
	}
	if a.MaxPicturesPerRun > op.MaxPicturesPerRun {
		return fmt.Errorf("media.max_pictures_per_run (%d) is above the operator's media.max_pictures_per_run (%d): an agent may only lower it", a.MaxPicturesPerRun, op.MaxPicturesPerRun)
	}
	if a.MaxAudioSecondsPerRun > op.MaxAudioSecondsPerRun {
		return fmt.Errorf("media.max_audio_seconds_per_run (%d) is above the operator's media.max_audio_seconds_per_run (%d): an agent may only lower it", a.MaxAudioSecondsPerRun, op.MaxAudioSecondsPerRun)
	}
	if a.MaxCostPerRun == 0 {
		return nil
	}
	if limit, on := MediaMoneyCap(op.MaxCostPerRun); on && a.MaxCostPerRun > limit {
		return fmt.Errorf("media.max_cost_per_run (%v) is above the operator's media.max_cost_per_run (%v): an agent may only lower it", a.MaxCostPerRun, limit)
	}
	// With the operator's own money limits off, load asked no profile for a
	// price; this agent's cap needs one for each profile it may use.
	names := a.Profiles
	if len(names) == 0 {
		names = op.ProfileNames()
	}
	for _, name := range names {
		if err := c.requireMediaPrice("media.max_cost_per_run: profile "+name, op.Profiles[name].Model); err != nil {
			return err
		}
	}
	return nil
}

// Allowed are the profiles the agent may name, in the operator's name order or
// its own list's: its list less what the operator no longer offers (a stored
// definition can outlive a profile), or with no list the operator's.
func (a *AgentMedia) Allowed(op *MediaConfig) []string {
	if a == nil || len(a.Profiles) == 0 {
		return op.ProfileNames()
	}
	var out []string
	for _, p := range a.Profiles {
		if _, ok := op.Profiles[p]; ok {
			out = append(out, p)
		}
	}
	return out
}

// Pick resolves the profile one call uses from what it named (asked) or only
// what it makes. With no name the call gets, in order, the agent's default, the
// operator's, and the first of the agent's profiles that makes it, each only if
// the agent may use it. op is the resolved operator block. ok is false when
// nothing the agent may use fits.
func (a *AgentMedia) Pick(op *MediaConfig, asked, makes string) (name string, ok bool) {
	allowed := a.Allowed(op)
	fits := func(p string) bool {
		return slices.Contains(allowed, p) && (makes == "" || op.Profiles[p].Makes == makes)
	}
	if asked != "" {
		return asked, fits(asked)
	}
	if makes == "" {
		return "", false
	}
	candidates := []string{op.Defaults[makes]}
	if a != nil {
		candidates = []string{a.Defaults[makes], op.Defaults[makes]}
	}
	for _, p := range append(candidates, allowed...) {
		if fits(p) {
			return p, true
		}
	}
	return "", false
}
