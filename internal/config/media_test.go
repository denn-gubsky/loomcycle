package config

import (
	"math"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

const mediaBase = `
providers:
  media-local: { driver: openai, base_url: "http://xollama:22434/v1" }
  claude: { driver: anthropic, api_key_env: ANTHROPIC_API_KEY }
  oai: { driver: openai, api_key_env: OPENAI_API_KEY }
  goog: { driver: gemini, api_key_env: GEMINI_API_KEY }
models:
  img-z:    { provider: media-local, model: "mannix/z-image:turbo", kind: image_generator, license: commercial }
  img-flux: { provider: media-local, model: "mannix/flux2-klein:4b", kind: image_generator }
  img-nc:   { provider: media-local, model: "nc", kind: image_generator, license: noncommercial }
  img-anth: { provider: claude, model: "x", kind: image_generator }
  img-goog: { provider: goog, model: "gemini-nano-banana-3", kind: image_generator }
  img-glob: { provider: media-local, model_pattern: "z-*", kind: image_generator }
  sfx:      { provider: media-local, model: "sfx", kind: audio_generator }
  sfx-oai:  { provider: oai, model: "sfx", kind: audio_generator }
  plain:    { provider: media-local, model: "chatty" }
`

const mediaPrices = `
pricing:
  models:
    "media-local/mannix/z-image:turbo": { per_piece: 0 }
    "media-local/mannix/flux2-klein:4b": { per_piece: 0.01 }
    "media-local/nc": { per_piece: 0 }
`

// TestMedia_ResolvesDefaults — what the block leaves out is filled at load: the
// caps, the size, and a lone profile as its own default. A written 0 stays 0.
func TestMedia_ResolvesDefaults(t *testing.T) {
	cfg := mustLoadOn(t, mediaBase, mediaPrices+"media: { profiles: { picture: { model: img-z, makes: picture } } }\n")
	m := cfg.Media
	if m.MaxPicturesPerRun != 20 || m.TimeoutSeconds != 300 || *m.MaxCostPerRun != 2 || *m.MaxCostPerTenantMonth != 20 {
		t.Errorf("caps = %d %d %v %v", m.MaxPicturesPerRun, m.TimeoutSeconds, *m.MaxCostPerRun, *m.MaxCostPerTenantMonth)
	}
	if m.Defaults["picture"] != "picture" || !reflect.DeepEqual(m.Profiles["picture"].Sizes, []string{"1k"}) {
		t.Errorf("defaults = %v, sizes = %v", m.Defaults, m.Profiles["picture"].Sizes)
	}
	// Both money limits written as 0: no price is needed.
	cfg = mustLoadOn(t, mediaBase, "media: { max_cost_per_run: 0, max_cost_per_tenant_month: 0, profiles: { picture: { model: img-z, makes: picture } } }\n")
	if _, on := MediaMoneyCap(cfg.Media.MaxCostPerRun); on {
		t.Error("a written 0 became a cap")
	}
	if cfg = mustLoadOn(t, mediaBase, ""); cfg.Media != nil || cfg.Media.Enabled() {
		t.Errorf("no block: media = %v", cfg.Media)
	}
}

// TestMedia_LoadRefuses — every mistake is named at load, not at a call.
func TestMedia_LoadRefuses(t *testing.T) {
	profile := func(p string) string { return mediaPrices + "media: { profiles: { picture: " + p + " } }\n" }
	refuseEach(t, mediaBase, []refusal{
		{"no profiles", "media: { timeout_s: 5 }\n", says{"media.profiles is required"}},
		{"unknown key", "media: { profile: {} }\n", says{`unknown key "profile"`}},
		{"unknown sub key", profile("{ model: img-z, makes: picture, size: 1k }"), says{`unknown key "size"`}},
		{"no model", profile("{ makes: picture }"), says{"media.profiles.picture.model is required"}},
		{"no makes", profile("{ model: img-z }"), says{"media.profiles.picture.makes is required"}},
		{"unknown makes", profile("{ model: img-z, makes: video }"), says{`"video" is not one of music, picture, sound, vector`}},
		{"music's driver", profile("{ model: sfx, makes: music }"), says{"drivers that do: gemini"}},
		{"sound, no price", "media: { profiles: { fx: { model: sfx, makes: sound } } }\n", says{`no "media-local/sfx", so its cost could not be counted: add it (per_minute: 0`}},
		{"sound at OpenAI", profile("{ model: sfx-oai, makes: sound }"), says{"names no base_url"}},
		{"sound size", profile("{ model: sfx, makes: sound, sizes: [1k] }"), says{"sizes is for a picture"}},
		{"sound references", profile("{ model: sfx, makes: sound, references: 1 }"), says{"references is for a picture"}},
		{"sound length", profile("{ model: sfx, makes: sound, max_seconds: 181 }"), says{"max_seconds must be 1 to 180"}},
		{"picture length", profile("{ model: img-z, makes: picture, max_seconds: 5 }"), says{"max_seconds is for a sound or music"}},
		{"negative seconds", mediaPrices + "media: { max_audio_seconds_per_run: -1, profiles: { picture: { model: img-z, makes: picture } } }\n", says{"max_audio_seconds_per_run must be >= 0"}},
		{"not an alias", profile("{ model: nope, makes: picture }"), says{"is not a models: alias"}},
		{"untagged alias", profile("{ model: plain, makes: picture }"), says{"untagged (chat)"}},
		{"another kind", profile("{ model: sfx, makes: picture }"), says{"is kind: audio_generator"}},
		{"pattern", profile("{ model: img-glob, makes: picture }"), says{"must name its model"}},
		{"driver", profile("{ model: img-anth, makes: picture }"), says{`"anthropic" driver, which does not make a picture`}},
		{"size", profile("{ model: img-z, makes: picture, sizes: [8k] }"), says{`"8k" is not one of 1k, 2k`}},
		{"vector driver", profile("{ model: img-z, makes: vector }"), says{`"openai" driver, which does not make a vector (drivers that do: gemini)`}},
		{"vector size", profile("{ model: img-goog, makes: vector, sizes: [1k] }"), says{"sizes is for a picture"}},
		{"vector transparent", profile("{ model: img-goog, makes: vector, transparent: true }"), says{"transparent is for a picture"}},
		{"references", profile("{ model: img-z, makes: picture, references: 17 }"), says{"references must be 0 to 16"}},
		{"profile name", mediaPrices + "media: { profiles: { \"My Pic\": { model: img-z, makes: picture } } }\n", says{"is not a profile name"}},
		{"no price", "media: { profiles: { picture: { model: img-z, makes: picture } } }\n", says{`pricing.models has no "media-local/mannix/z-image:turbo"`}},
		{"no price, one off", "media: { max_cost_per_run: 0, profiles: { picture: { model: img-z, makes: picture } } }\n", says{"pricing.models has no"}},
		{"currency", "pricing: { currency: USD, models: { \"media-local/mannix/z-image:turbo\": { per_piece: 1, currency: EUR } } }\nmedia: { profiles: { picture: { model: img-z, makes: picture } } }\n", says{"is in EUR and the money limits on generation are in USD"}},
		{"negative money", mediaPrices + "media: { max_cost_per_run: -1, profiles: { picture: { model: img-z, makes: picture } } }\n", says{"max_cost_per_run must be an amount"}},
		{"not a number", mediaPrices + "media: { max_cost_per_tenant_month: .nan, profiles: { picture: { model: img-z, makes: picture } } }\n", says{"max_cost_per_tenant_month must be an amount"}},
		{"two, no default", mediaPrices + "media: { profiles: { a: { model: img-z, makes: picture }, b: { model: img-flux, makes: picture } } }\n", says{"media.defaults.picture is required"}},
		{"default unknown", mediaPrices + "media: { defaults: { picture: c }, profiles: { a: { model: img-z, makes: picture } } }\n", says{`"c" is not one of media.profiles`}},
		{"default wrong kind", mediaPrices + "media: { defaults: { sound: a }, profiles: { a: { model: img-z, makes: picture } } }\n", says{`profile "a" makes picture`}},
		{"as chat model", "agents: { a: { model: img-z } }\n", says{"models.img-z is kind: image_generator", "kind: chat is needed"}},
	})
}

// TestMedia_AGeminiPictureProfileLoads — with a price that tells text and
// picture tokens apart.
func TestMedia_AGeminiPictureProfileLoads(t *testing.T) {
	cfg := mustLoadOn(t, mediaBase, `
pricing: { models: { "goog/gemini-nano-banana-3": { input: 1.50, output: 7.50, image_output: 30 } } }
media: { profiles: { photo: { model: img-goog, makes: picture, sizes: [1k, 2k], transparent: true, references: 14 }, icon: { model: img-goog, makes: vector } } }
`)
	// RFC IT §12: a 1k picture with 1,714 thought tokens.
	cost, _, ok := cfg.Pricing.CostGeneration("goog", "gemini-nano-banana-3", GenerationCounts{TextInput: 100, TextOutput: 1714, ImageOutput: 1120, Pieces: 1})
	if !ok || math.Abs(cost-0.046605) > 1e-9 {
		t.Errorf("cost = %v, priced %v", cost, ok)
	}
}

// TestMedia_ASoundProfileLoads — with its length and the run's seconds filled in,
// and a price per minute.
func TestMedia_ASoundProfileLoads(t *testing.T) {
	cfg := mustLoadOn(t, mediaBase, `
pricing: { models: { "media-local/sfx": { per_minute: 0.12 } } }
media: { profiles: { fx: { model: sfx, makes: sound } } }
agents: { a: { model: plain, media: { max_audio_seconds_per_run: 60 } } }
`)
	if m := cfg.Media; m.Profiles["fx"].MaxSeconds != 10 || m.MaxAudioSecondsPerRun != 600 || len(m.Profiles["fx"].Sizes) != 0 || m.Defaults["sound"] != "fx" {
		t.Errorf("media = %+v", m)
	}
	if cost, _, ok := cfg.Pricing.CostGeneration("media-local", "sfx", GenerationCounts{Pieces: 1, Seconds: 30}); !ok || math.Abs(cost-0.06) > 1e-9 {
		t.Errorf("cost = %v, priced %v", cost, ok)
	}
}

// TestMedia_NoncommercialModelWarns — informational, as for a speech voice.
func TestMedia_NoncommercialModelWarns(t *testing.T) {
	cfg := mustLoadOn(t, mediaBase, mediaPrices+"media: { profiles: { picture: { model: img-nc, makes: picture } } }\n")
	if !warned(cfg, "media.profiles.picture uses models.img-nc, which is license: noncommercial") {
		t.Errorf("warnings = %q", cfg.Warnings)
	}
}

// TestMedia_WarnsWhenTheToolCannotWork — every call of the tool needs the run's
// inbox, which only a dynamic_root volume gives; and without a media: block the
// tool is not registered, so an agent listing it would silently go without.
func TestMedia_WarnsWhenTheToolCannotWork(t *testing.T) {
	const (
		block   = mediaPrices + "media: { profiles: { picture: { model: img-z, makes: picture } } }\n"
		agent   = "agents: { artist: { provider: claude, model: x, system_prompt: draw, tools: [Media] } }\n"
		noRoot  = "dynamic_root: true"
		noBlock = "tools includes Media but no media: block"
	)
	dir := t.TempDir()
	for _, c := range []struct {
		name, yaml, says string
		want             bool
	}{
		{"no volume", block, noRoot, true},
		{"another volume", block + "volumes: { docs: { path: " + dir + " } }\n", noRoot, true},
		{"a dynamic root", block + "volumes: { pool: { path: " + dir + ", dynamic_root: true } }\n", noRoot, false},
		{"the tool without the block", agent, noBlock, true},
		{"the tool with the block", block + agent, noBlock, false},
	} {
		if cfg := mustLoadOn(t, mediaBase, c.yaml); warned(cfg, c.says) != c.want {
			t.Errorf("%s: warned = %v, want %v: %q", c.name, !c.want, c.want, cfg.Warnings)
		}
	}
}

// TestMedia_LaneKinds — both kinds take a lane and may be left out of the
// models-in-flight count.
func TestMedia_LaneKinds(t *testing.T) {
	cfg := mustLoadOn(t, "", `
providers:
  media-local:
    driver: openai
    base_url: "http://xollama:22434/v1"
    max_models_in_flight: 1
    models_in_flight_exempt_kinds: [audio_generator]
    lanes: { image_generator: { max_concurrent: 1 }, audio_generator: { max_concurrent: 2 } }
`)
	lanes := cfg.Providers["media-local"].EffectiveLanes()
	if lanes[ModelKindImageGenerator].MaxConcurrent != 1 || lanes[ModelKindAudioGenerator].MaxConcurrent != 2 {
		t.Errorf("lanes = %+v", lanes)
	}
}

const mediaOperator = mediaPrices + `
media:
  defaults: { picture: photo }
  max_pictures_per_run: 10
  max_cost_per_run: 1.5
  profiles:
    photo: { model: img-z, makes: picture }
    draft: { model: img-flux, makes: picture }
agents:
`

// TestAgentMedia_OnlyNarrows — an agent's block may name fewer profiles and
// lower caps; anything else is refused at load, naming both values.
func TestAgentMedia_OnlyNarrows(t *testing.T) {
	cfg := mustLoadOn(t, mediaBase, mediaOperator+"  artist: { model: plain, media: { profiles: [draft], defaults: { picture: draft }, max_pictures_per_run: 10, max_cost_per_run: 1.5 } }\n  plain: { model: plain }\n")
	want := &AgentMedia{Profiles: []string{"draft"}, Defaults: map[string]string{"picture": "draft"}, MaxPicturesPerRun: 10, MaxCostPerRun: 1.5}
	if got := cfg.Agents["artist"].Media; !reflect.DeepEqual(got, want) {
		t.Errorf("media = %+v, want %+v", got, want)
	}
	if cfg.Agents["plain"].Media != nil {
		t.Error("an agent without the block has one")
	}
	refuseTexts(t, mediaBase+mediaOperator+"  artist:\n    model: plain\n    media: ", [][2]string{
		{"{ profiles: [other] }", "is not one of the operator's profiles"},
		{"{ profiles: [draft, draft] }", "listed twice"},
		{"{ profiles: [draft], defaults: { picture: photo } }", `"photo" is not one of media.profiles`},
		{"{ defaults: { sound: photo } }", `profile "photo" makes picture`},
		{"{ max_pictures_per_run: 11 }", "is above the operator's media.max_pictures_per_run (10)"},
		{"{ max_cost_per_run: 1.51 }", "is above the operator's media.max_cost_per_run (1.5)"},
		{"{ max_cost_per_run: -1 }", "must be an amount"},
		{"{ max_cost_per_tenant_month: 1 }", "unknown key"},
	})
	refuseOn(t, mediaBase, "agents: { artist: { model: plain, media: { max_pictures_per_run: 1 } } }\n", "declares no media profiles")
}

// TestAgentMedia_MoneyCapNeedsAPrice — with the operator's money limits off no
// profile had to have a price; an agent that sets its own cap needs one.
func TestAgentMedia_MoneyCapNeedsAPrice(t *testing.T) {
	const op = "media: { max_cost_per_run: 0, max_cost_per_tenant_month: 0, profiles: { picture: { model: img-z, makes: picture } } }\nagents: { artist: { model: plain, media: { max_cost_per_run: 5 } } }\n"
	refuseOn(t, mediaBase, op, "pricing.models has no")
	mustLoadOn(t, mediaBase, mediaPrices+op)
}

// TestAgentMedia_Pick — the order of the RFC: the named profile, else the
// agent's default, the operator's, the first of the agent's own that makes it,
// each only if the agent may use it and the operator still offers it.
func TestAgentMedia_Pick(t *testing.T) {
	op := (&MediaConfig{
		Defaults: map[string]string{"picture": "photo"},
		Profiles: map[string]MediaProfile{"photo": {Makes: "picture"}, "draft": {Makes: "picture"}, "icon": {Makes: "vector"}},
	}).Resolved()
	for name, c := range map[string]struct {
		agent        *AgentMedia
		asked, makes string
		want         string
		ok           bool
	}{
		"named":                       {nil, "draft", "", "draft", true},
		"named, unknown":              {nil, "x", "", "x", false},
		"named, not the agent's":      {&AgentMedia{Profiles: []string{"photo"}}, "draft", "", "draft", false},
		"named, makes something else": {nil, "icon", "picture", "icon", false},
		"operator's default":          {nil, "", "picture", "photo", true},
		"a lone profile":              {nil, "", "vector", "icon", true},
		"agent's default":             {&AgentMedia{Defaults: map[string]string{"picture": "draft"}}, "", "picture", "draft", true},
		"operator's is not allowed":   {&AgentMedia{Profiles: []string{"icon", "draft"}}, "", "picture", "draft", true},
		"removed by the operator":     {&AgentMedia{Profiles: []string{"gone"}, Defaults: map[string]string{"picture": "gone"}}, "", "picture", "", false},
		"nothing makes it":            {nil, "", "music", "", false},
		"neither":                     {nil, "", "", "", false},
	} {
		if got, ok := c.agent.Pick(op, c.asked, c.makes); got != c.want || ok != c.ok {
			t.Errorf("%s: %q %v, want %q %v", name, got, ok, c.want, c.ok)
		}
	}
}

// TestPricing_CostGeneration — text and image tokens at their own prices, the
// image ones at the text price when the table gives none, plus the pieces; an
// absent pair is unpriced and a listed one with no price costs nothing.
func TestPricing_CostGeneration(t *testing.T) {
	p := PricingConfig{Models: map[string]ModelPrice{
		"g/split": {Input: 1.5, Output: 7.5, ImageOutput: 30},
		"r/piece": {PerPiece: 0.08},
		"l/free":  {},
		"e/euro":  {PerPiece: 1, Currency: "EUR"},
	}}
	n := GenerationCounts{TextInput: 1_000_000, ImageInput: 1_000_000, TextOutput: 100_000, ImageOutput: 10_000, Pieces: 2}
	for _, c := range []struct {
		provider, model, currency string
		cost                      float64
		ok                        bool
	}{
		{"g", "split", "USD", 1.5 + 1.5 + 0.75 + 0.3, true},
		{"r", "piece", "USD", 0.16, true},
		{"l", "free", "USD", 0, true},
		{"e", "euro", "EUR", 2, true},
		{"x", "none", "", 0, false},
	} {
		cost, currency, ok := p.CostGeneration(c.provider, c.model, n)
		if math.Abs(cost-c.cost) > 1e-9 || currency != c.currency || ok != c.ok {
			t.Errorf("%s/%s = %v %q %v, want %v %q %v", c.provider, c.model, cost, currency, ok, c.cost, c.currency, c.ok)
		}
	}
}

// The examples an operator copies from the guide have to load, and to give runs
// the inbox the tool needs. The directory they name is the operator's to make.
func TestMedia_TheGuidesExampleLoads(t *testing.T) {
	const dir = "/srv/loomcycle/dynamic"
	for _, page := range []string{"../../docs/MEDIA.md", "../../docs/configuration/generated-media.md"} {
		guide, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile("(?s)```yaml\n(.*?)```").FindSubmatch(guide)
		if m == nil {
			t.Fatalf("%s has no example", page)
		}
		cfg := mustLoadOn(t, "", strings.Replace(string(m[1]), dir, t.TempDir(), 1))
		if n := len(cfg.Media.Profiles); n != 2 {
			t.Errorf("%s: %d profiles", page, n)
		}
		if len(cfg.Warnings) != 0 {
			t.Errorf("%s loads with warnings: %v", page, cfg.Warnings)
		}
	}
}
