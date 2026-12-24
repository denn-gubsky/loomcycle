package config

import (
	"math"
	"reflect"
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

func loadMedia(t *testing.T, y string) (*Config, error) {
	t.Helper()
	return loadMediaRaw(mediaBase + y)
}

// TestMedia_ResolvesDefaults — what the block leaves out is filled at load: the
// caps, the size, and a lone profile as its own default. A written 0 stays 0.
func TestMedia_ResolvesDefaults(t *testing.T) {
	cfg, err := loadMedia(t, mediaPrices+"media: { profiles: { picture: { model: img-z, makes: picture } } }\n")
	if err != nil {
		t.Fatal(err)
	}
	m := cfg.Media
	if m.MaxPicturesPerRun != 20 || m.TimeoutSeconds != 300 || *m.MaxCostPerRun != 2 || *m.MaxCostPerTenantMonth != 20 {
		t.Errorf("caps = %d %d %v %v", m.MaxPicturesPerRun, m.TimeoutSeconds, *m.MaxCostPerRun, *m.MaxCostPerTenantMonth)
	}
	if m.Defaults["picture"] != "picture" || !reflect.DeepEqual(m.Profiles["picture"].Sizes, []string{"1k"}) {
		t.Errorf("defaults = %v, sizes = %v", m.Defaults, m.Profiles["picture"].Sizes)
	}
	// Both money limits written as 0: no price is needed.
	cfg, err = loadMedia(t, "media: { max_cost_per_run: 0, max_cost_per_tenant_month: 0, profiles: { picture: { model: img-z, makes: picture } } }\n")
	if err != nil {
		t.Fatalf("no money limit needs no price: %v", err)
	}
	if _, on := MediaMoneyCap(cfg.Media.MaxCostPerRun); on {
		t.Error("a written 0 became a cap")
	}
	if cfg, err = loadMedia(t, ""); err != nil || cfg.Media != nil || cfg.Media.Enabled() {
		t.Errorf("no block: media = %v, err = %v", cfg.Media, err)
	}
}

// TestMedia_LoadRefuses — every mistake is named at load, not at a call.
func TestMedia_LoadRefuses(t *testing.T) {
	profile := func(p string) string { return mediaPrices + "media: { profiles: { picture: " + p + " } }\n" }
	for name, c := range map[string]struct{ yaml, want string }{
		"no profiles":        {"media: { timeout_s: 5 }\n", "media.profiles is required"},
		"unknown key":        {"media: { profile: {} }\n", `unknown key "profile"`},
		"unknown sub key":    {profile("{ model: img-z, makes: picture, size: 1k }"), `unknown key "size"`},
		"no model":           {profile("{ makes: picture }"), "media.profiles.picture.model is required"},
		"no makes":           {profile("{ model: img-z }"), "media.profiles.picture.makes is required"},
		"unknown makes":      {profile("{ model: img-z, makes: video }"), `"video" is not one of music, picture, sound, vector`},
		"music's driver":     {profile("{ model: sfx, makes: music }"), "drivers that do: gemini"},
		"sound, no price":    {"media: { profiles: { fx: { model: sfx, makes: sound } } }\n", `no "media-local/sfx", so its cost could not be counted: add it (per_minute: 0`},
		"sound at OpenAI":    {profile("{ model: sfx-oai, makes: sound }"), "names no base_url"},
		"sound size":         {profile("{ model: sfx, makes: sound, sizes: [1k] }"), "sizes is for a picture"},
		"sound references":   {profile("{ model: sfx, makes: sound, references: 1 }"), "references is for a picture"},
		"sound length":       {profile("{ model: sfx, makes: sound, max_seconds: 181 }"), "max_seconds must be 1 to 180"},
		"picture length":     {profile("{ model: img-z, makes: picture, max_seconds: 5 }"), "max_seconds is for a sound or music"},
		"negative seconds":   {mediaPrices + "media: { max_audio_seconds_per_run: -1, profiles: { picture: { model: img-z, makes: picture } } }\n", "max_audio_seconds_per_run must be >= 0"},
		"not an alias":       {profile("{ model: nope, makes: picture }"), "is not a models: alias"},
		"untagged alias":     {profile("{ model: plain, makes: picture }"), "untagged (chat)"},
		"another kind":       {profile("{ model: sfx, makes: picture }"), "is kind: audio_generator"},
		"pattern":            {profile("{ model: img-glob, makes: picture }"), "must name its model"},
		"driver":             {profile("{ model: img-anth, makes: picture }"), `"anthropic" driver, which does not make a picture`},
		"size":               {profile("{ model: img-z, makes: picture, sizes: [8k] }"), `"8k" is not one of 1k, 2k`},
		"vector driver":      {profile("{ model: img-z, makes: vector }"), `"openai" driver, which does not make a vector (drivers that do: gemini)`},
		"vector size":        {profile("{ model: img-goog, makes: vector, sizes: [1k] }"), "sizes is for a picture"},
		"vector transparent": {profile("{ model: img-goog, makes: vector, transparent: true }"), "transparent is for a picture"},
		"references":         {profile("{ model: img-z, makes: picture, references: 17 }"), "references must be 0 to 16"},
		"profile name":       {mediaPrices + "media: { profiles: { \"My Pic\": { model: img-z, makes: picture } } }\n", "is not a profile name"},
		"no price":           {"media: { profiles: { picture: { model: img-z, makes: picture } } }\n", `pricing.models has no "media-local/mannix/z-image:turbo"`},
		"no price, one off":  {"media: { max_cost_per_run: 0, profiles: { picture: { model: img-z, makes: picture } } }\n", "pricing.models has no"},
		"currency":           {"pricing: { currency: USD, models: { \"media-local/mannix/z-image:turbo\": { per_piece: 1, currency: EUR } } }\nmedia: { profiles: { picture: { model: img-z, makes: picture } } }\n", "is in EUR and the money limits on generation are in USD"},
		"negative money":     {mediaPrices + "media: { max_cost_per_run: -1, profiles: { picture: { model: img-z, makes: picture } } }\n", "max_cost_per_run must be an amount"},
		"not a number":       {mediaPrices + "media: { max_cost_per_tenant_month: .nan, profiles: { picture: { model: img-z, makes: picture } } }\n", "max_cost_per_tenant_month must be an amount"},
		"two, no default":    {mediaPrices + "media: { profiles: { a: { model: img-z, makes: picture }, b: { model: img-flux, makes: picture } } }\n", "media.defaults.picture is required"},
		"default unknown":    {mediaPrices + "media: { defaults: { picture: c }, profiles: { a: { model: img-z, makes: picture } } }\n", `"c" is not one of media.profiles`},
		"default wrong kind": {mediaPrices + "media: { defaults: { sound: a }, profiles: { a: { model: img-z, makes: picture } } }\n", `profile "a" makes picture`},
		"as chat model":      {"agents: { a: { model: img-z } }\n", "img-z"},
	} {
		if _, err := loadMedia(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to contain %q", name, err, c.want)
		}
	}
}

// TestMedia_AGeminiPictureProfileLoads — with a price that tells text and
// picture tokens apart.
func TestMedia_AGeminiPictureProfileLoads(t *testing.T) {
	cfg, err := loadMedia(t, `
pricing: { models: { "goog/gemini-nano-banana-3": { input: 1.50, output: 7.50, image_output: 30 } } }
media: { profiles: { photo: { model: img-goog, makes: picture, sizes: [1k, 2k], transparent: true, references: 14 }, icon: { model: img-goog, makes: vector } } }
`)
	if err != nil {
		t.Fatal(err)
	}
	// RFC IT §12: a 1k picture with 1,714 thought tokens.
	cost, _, ok := cfg.Pricing.CostGeneration("goog", "gemini-nano-banana-3", GenerationCounts{TextInput: 100, TextOutput: 1714, ImageOutput: 1120, Pieces: 1})
	if !ok || math.Abs(cost-0.046605) > 1e-9 {
		t.Errorf("cost = %v, priced %v", cost, ok)
	}
}

// TestMedia_ASoundProfileLoads — with its length and the run's seconds filled in,
// and a price per minute.
func TestMedia_ASoundProfileLoads(t *testing.T) {
	cfg, err := loadMedia(t, `
pricing: { models: { "media-local/sfx": { per_minute: 0.12 } } }
media: { profiles: { fx: { model: sfx, makes: sound } } }
agents: { a: { model: plain, media: { max_audio_seconds_per_run: 60 } } }
`)
	if err != nil {
		t.Fatal(err)
	}
	if m := cfg.Media; m.Profiles["fx"].MaxSeconds != 10 || m.MaxAudioSecondsPerRun != 600 || len(m.Profiles["fx"].Sizes) != 0 || m.Defaults["sound"] != "fx" {
		t.Errorf("media = %+v", m)
	}
	if cost, _, ok := cfg.Pricing.CostGeneration("media-local", "sfx", GenerationCounts{Pieces: 1, Seconds: 30}); !ok || math.Abs(cost-0.06) > 1e-9 {
		t.Errorf("cost = %v, priced %v", cost, ok)
	}
}

// TestMedia_NoncommercialModelWarns — informational, as for a speech voice.
func TestMedia_NoncommercialModelWarns(t *testing.T) {
	cfg, err := loadMedia(t, mediaPrices+"media: { profiles: { picture: { model: img-nc, makes: picture } } }\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Warnings, "\n"); !strings.Contains(got, "media.profiles.picture uses models.img-nc, which is license: noncommercial") {
		t.Errorf("warnings = %s", got)
	}
}

// TestMedia_WarnsWithoutADynamicRoot — every call of the tool needs the run's
// inbox, which only a dynamic_root volume gives.
func TestMedia_WarnsWithoutADynamicRoot(t *testing.T) {
	const block = mediaPrices + "media: { profiles: { picture: { model: img-z, makes: picture } } }\n"
	dir := t.TempDir()
	for name, tc := range map[string]struct {
		volumes string
		want    bool
	}{
		"no volume":      {"", true},
		"another volume": {"volumes: { docs: { path: " + dir + " } }\n", true},
		"a dynamic root": {"volumes: { pool: { path: " + dir + ", dynamic_root: true } }\n", false},
	} {
		cfg, err := loadMedia(t, block+tc.volumes)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := strings.Contains(strings.Join(cfg.Warnings, "\n"), "dynamic_root: true"); got != tc.want {
			t.Errorf("%s: warned %v, want %v: %v", name, got, tc.want, cfg.Warnings)
		}
	}
}

// TestMedia_LaneKinds — both kinds take a lane and may be left out of the
// models-in-flight count.
func TestMedia_LaneKinds(t *testing.T) {
	cfg, err := loadMediaRaw(`
providers:
  media-local:
    driver: openai
    base_url: "http://xollama:22434/v1"
    max_models_in_flight: 1
    models_in_flight_exempt_kinds: [audio_generator]
    lanes: { image_generator: { max_concurrent: 1 }, audio_generator: { max_concurrent: 2 } }
`)
	if err != nil {
		t.Fatal(err)
	}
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
	cfg, err := loadMedia(t, mediaOperator+"  artist: { model: plain, media: { profiles: [draft], defaults: { picture: draft }, max_pictures_per_run: 10, max_cost_per_run: 1.5 } }\n  plain: { model: plain }\n")
	if err != nil {
		t.Fatal(err)
	}
	want := &AgentMedia{Profiles: []string{"draft"}, Defaults: map[string]string{"picture": "draft"}, MaxPicturesPerRun: 10, MaxCostPerRun: 1.5}
	if got := cfg.Agents["artist"].Media; !reflect.DeepEqual(got, want) {
		t.Errorf("media = %+v, want %+v", got, want)
	}
	if cfg.Agents["plain"].Media != nil {
		t.Error("an agent without the block has one")
	}
	for block, want := range map[string]string{
		"{ profiles: [other] }":                               "is not one of the operator's profiles",
		"{ profiles: [draft, draft] }":                        "listed twice",
		"{ profiles: [draft], defaults: { picture: photo } }": `"photo" is not one of media.profiles`,
		"{ defaults: { sound: photo } }":                      `profile "photo" makes picture`,
		"{ max_pictures_per_run: 11 }":                        "is above the operator's media.max_pictures_per_run (10)",
		"{ max_cost_per_run: 1.51 }":                          "is above the operator's media.max_cost_per_run (1.5)",
		"{ max_cost_per_run: -1 }":                            "must be an amount",
		"{ max_cost_per_tenant_month: 1 }":                    "unknown key",
	} {
		if _, err := loadMedia(t, mediaOperator+"  artist: { model: plain, media: "+block+" }\n"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", block, err, want)
		}
	}
	if _, err := loadMedia(t, "agents: { artist: { model: plain, media: { max_pictures_per_run: 1 } } }\n"); err == nil || !strings.Contains(err.Error(), "declares no media profiles") {
		t.Errorf("no operator block: err = %v", err)
	}
}

// TestAgentMedia_MoneyCapNeedsAPrice — with the operator's money limits off no
// profile had to have a price; an agent that sets its own cap needs one.
func TestAgentMedia_MoneyCapNeedsAPrice(t *testing.T) {
	const op = "media: { max_cost_per_run: 0, max_cost_per_tenant_month: 0, profiles: { picture: { model: img-z, makes: picture } } }\nagents: { artist: { model: plain, media: { max_cost_per_run: 5 } } }\n"
	if _, err := loadMedia(t, op); err == nil || !strings.Contains(err.Error(), "pricing.models has no") {
		t.Errorf("err = %v", err)
	}
	if _, err := loadMedia(t, mediaPrices+op); err != nil {
		t.Errorf("a priced model: %v", err)
	}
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

func loadMediaRaw(y string) (*Config, error) {
	return LoadLayers(Layer{Name: "op", Data: []byte(y)})
}

// TestMedia_AnAgentListingTheToolWithoutABlockIsWarnedOf — the tool is not
// registered then, so the agent would silently go without it.
func TestMedia_AnAgentListingTheToolWithoutABlockIsWarnedOf(t *testing.T) {
	const agent = "agents: { artist: { provider: claude, model: x, system_prompt: draw, tools: [Media] } }\n"
	warned := func(y string) bool {
		t.Helper()
		cfg, err := loadMedia(t, y)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(strings.Join(cfg.Warnings, "\n"), "tools includes Media but no media: block")
	}
	if !warned(agent) {
		t.Error("no warning without a media: block")
	}
	if warned(mediaPrices + agent + "media: { profiles: { picture: { model: img-z, makes: picture } } }\n") {
		t.Error("warned although the block is there")
	}
}
