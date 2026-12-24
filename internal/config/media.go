package config

import (
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// media.go — the operator's `media:` block (RFC IT): which models make
// pictures and sounds for an agent's Media tool, under names the operator chose, and what
// a run and a tenant may spend on them. The per-agent block is in
// agent_media.go.

// What a profile makes.
const (
	MediaMakesPicture = "picture"
	MediaMakesVector  = "vector"
	MediaMakesSound   = "sound"
	MediaMakesMusic   = "music"
)

// mediaMakes is every value of makes, with the kind of alias that serves it.
var mediaMakes = map[string]string{
	MediaMakesPicture: ModelKindImageGenerator,
	MediaMakesVector:  ModelKindImageGenerator,
	MediaMakesSound:   ModelKindAudioGenerator,
	MediaMakesMusic:   ModelKindAudioGenerator,
}

// mediaDrivers is, for each value of makes, the drivers that make it. A profile
// on another one is refused at load: that no call could serve it is an error
// the operator should read at boot, not a model on its first call.
var mediaDrivers = map[string][]string{
	MediaMakesPicture: {"gemini", "openai"},
	MediaMakesVector:  {"gemini"},
	MediaMakesSound:   {"openai"},
	MediaMakesMusic:   {"gemini"},
}

// MediaDrivers are the provider drivers that make what makes names.
func MediaDrivers(makes string) []string { return mediaDrivers[makes] }

// IsMediaKind reports whether an alias of kind makes pictures or sounds.
func IsMediaKind(kind string) bool {
	return kind == ModelKindImageGenerator || kind == ModelKindAudioGenerator
}

// MediaMakesAudio reports whether makes is measured in seconds.
func MediaMakesAudio(makes string) bool { return mediaMakes[makes] == ModelKindAudioGenerator }

// The sizes a profile may offer, by the longer side's nominal pixels.
const (
	MediaSize1K = "1k"
	MediaSize2K = "2k"
)

var mediaSizes = []string{MediaSize1K, MediaSize2K}

// Defaults and bounds of the media block.
const (
	MediaDefaultMaxPicturesPerRun     = 20
	MediaDefaultMaxAudioSecondsPerRun = 600
	MediaDefaultMaxCostPerRun         = 2.00
	MediaDefaultMaxCostPerTenantMonth = 20.00
	MediaDefaultTimeoutSeconds        = 300
	// MediaMaxReferences bounds the pictures one call may send along.
	MediaMaxReferences = 16
	// MediaDefaultSoundSeconds is a sound profile's max_seconds when it names
	// none, and MediaMaxSoundSeconds the most it may say: an interface sound or
	// a jingle is short, and longer files do not fit the bytes kept.
	MediaDefaultSoundSeconds = 10
	MediaMaxSoundSeconds     = 180
	// The same for music, whose engines write a few minutes at most.
	MediaDefaultMusicSeconds = 180
	MediaMaxMusicSeconds     = 300
)

// mediaProfileName is what a profile may be called: a model names it in a
// call, so it is a plain word.
var mediaProfileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// MediaConfig is the top-level `media:` block. nil (absent) is off: nothing is
// generated and the Media tool is offered to no agent.
type MediaConfig struct {
	// Defaults names, per value of makes, the profile a call gets that names
	// none. Needed where more than one profile makes the same thing; a single
	// profile is its own default.
	Defaults map[string]string `yaml:"defaults"`
	// Profiles are what an agent may ask for, by the operator's own words. A
	// model sees these names and their about, never a provider or a model.
	Profiles map[string]MediaProfile `yaml:"profiles"`
	// MaxPicturesPerRun bounds the pictures of a run and, as the same number,
	// of its whole tree. 0 = 20.
	MaxPicturesPerRun int `yaml:"max_pictures_per_run"`
	// MaxAudioSecondsPerRun bounds the seconds of sound of a run and its
	// tree, asked for or made, whichever is more: money does not bound an engine that costs nothing. 0 = 600.
	MaxAudioSecondsPerRun int `yaml:"max_audio_seconds_per_run"`
	// MaxCostPerRun is the money a run and its tree may spend on generation,
	// in pricing.currency. Unset = 2.00; 0 = no money cap. A pointer, so the
	// written 0 is not mistaken for unset.
	MaxCostPerRun *float64 `yaml:"max_cost_per_run"`
	// MaxCostPerTenantMonth is what all generation of one tenant may cost in
	// a UTC calendar month, whoever's key paid. Unset = 20.00; 0 = no limit.
	MaxCostPerTenantMonth *float64 `yaml:"max_cost_per_tenant_month"`
	// TimeoutSeconds bounds one engine call, not its wait for a slot in the
	// provider's lane. 0 = 300.
	TimeoutSeconds int `yaml:"timeout_s"`
}

// MediaProfile is one entry of media.profiles.
type MediaProfile struct {
	// Model is the models: alias that serves the profile, tagged with the kind
	// makes needs.
	Model string `yaml:"model"`
	// Makes is what comes back: picture, vector, sound or music.
	Makes string `yaml:"makes"`
	// About tells an agent's model what the profile is for.
	About string `yaml:"about"`
	// Sizes, of a picture only, are the sizes a call may ask for; the first is
	// what a call gets that names none. Omitted = [1k].
	Sizes []string `yaml:"sizes"`
	// Transparent states that the engine returns a real alpha channel. It is
	// the operator's word, checked before a call: an engine without one
	// answers such a request with an opaque picture. Of a picture only.
	Transparent bool `yaml:"transparent"`
	// References is how many pictures a call may send along. 0 refuses them:
	// sending a person's picture to a vendor is the operator's explicit choice.
	References int `yaml:"references"`
	// MaxSeconds, of a sound or of music, is the longest one a call may ask
	// for. 0 = 10 for a sound, 180 for music.
	MaxSeconds int `yaml:"max_seconds"`
	// Terms is the operator's sentence about the licence, copied to the result
	// and the file's record. The runtime does not interpret it.
	Terms string `yaml:"terms"`
}

func (m *MediaConfig) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "media", nil, reflect.TypeOf(*m)); err != nil {
		return err
	}
	type plain MediaConfig
	return n.Decode((*plain)(m))
}

func (p *MediaProfile) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "media.profiles", nil, reflect.TypeOf(*p)); err != nil {
		return err
	}
	type plain MediaProfile
	return n.Decode((*plain)(p))
}

// Enabled reports whether the deployment generates anything.
func (m *MediaConfig) Enabled() bool { return m != nil && len(m.Profiles) > 0 }

// Resolved returns a copy with every default applied, nil for nil.
func (m *MediaConfig) Resolved() *MediaConfig {
	if m == nil {
		return nil
	}
	out := *m
	out.MaxPicturesPerRun = orDefaultInt(out.MaxPicturesPerRun, MediaDefaultMaxPicturesPerRun)
	out.MaxAudioSecondsPerRun = orDefaultInt(out.MaxAudioSecondsPerRun, MediaDefaultMaxAudioSecondsPerRun)
	out.TimeoutSeconds = orDefaultInt(out.TimeoutSeconds, MediaDefaultTimeoutSeconds)
	out.MaxCostPerRun = moneyOr(m.MaxCostPerRun, MediaDefaultMaxCostPerRun)
	out.MaxCostPerTenantMonth = moneyOr(m.MaxCostPerTenantMonth, MediaDefaultMaxCostPerTenantMonth)
	out.Profiles = make(map[string]MediaProfile, len(m.Profiles))
	made := map[string][]string{}
	for _, name := range sortedKeys(m.Profiles) {
		p := m.Profiles[name]
		if len(p.Sizes) == 0 && p.Makes == MediaMakesPicture {
			p.Sizes = []string{MediaSize1K}
		}
		if p.Makes == MediaMakesSound {
			p.MaxSeconds = orDefaultInt(p.MaxSeconds, MediaDefaultSoundSeconds)
		}
		if p.Makes == MediaMakesMusic {
			p.MaxSeconds = orDefaultInt(p.MaxSeconds, MediaDefaultMusicSeconds)
		}
		out.Profiles[name] = p
		made[p.Makes] = append(made[p.Makes], name)
	}
	out.Defaults = make(map[string]string, len(made))
	for makes, name := range m.Defaults {
		out.Defaults[makes] = name
	}
	for makes, names := range made {
		if out.Defaults[makes] == "" && len(names) == 1 {
			out.Defaults[makes] = names[0]
		}
	}
	return &out
}

// moneyOr is a copy of v, or def when v is unset.
func moneyOr(v *float64, def float64) *float64 {
	if v != nil {
		def = *v
	}
	return &def
}

// MediaMoneyCap reads a resolved money limit: its value, and whether there is
// one (an explicit 0 is none).
func MediaMoneyCap(v *float64) (float64, bool) {
	if v == nil || *v <= 0 {
		return 0, false
	}
	return *v, true
}

// resolveMedia validates the block and stores the resolved form on c. Runs
// after models: and providers: are validated and before the agents loop,
// whose lower-only checks read the resolved caps.
func resolveMedia(c *Config) error {
	if c.Media == nil {
		return nil
	}
	if err := c.validateMedia(c.Media); err != nil {
		return err
	}
	c.Media = c.Media.Resolved()
	return nil
}

func (c *Config) validateMedia(m *MediaConfig) error {
	if len(m.Profiles) == 0 {
		return fmt.Errorf("media.profiles is required when the media block is set (e.g. picture: {model: <a kind: %s alias>, makes: picture})", ModelKindImageGenerator)
	}
	if m.MaxPicturesPerRun < 0 {
		return fmt.Errorf("media.max_pictures_per_run must be >= 0 (0 = %d), got %d", MediaDefaultMaxPicturesPerRun, m.MaxPicturesPerRun)
	}
	if m.MaxAudioSecondsPerRun < 0 {
		return fmt.Errorf("media.max_audio_seconds_per_run must be >= 0 (0 = %d), got %d", MediaDefaultMaxAudioSecondsPerRun, m.MaxAudioSecondsPerRun)
	}
	if m.TimeoutSeconds < 0 {
		return fmt.Errorf("media.timeout_s must be >= 0 (0 = %d), got %d", MediaDefaultTimeoutSeconds, m.TimeoutSeconds)
	}
	if err := checkMoney("media.max_cost_per_run", m.MaxCostPerRun); err != nil {
		return err
	}
	if err := checkMoney("media.max_cost_per_tenant_month", m.MaxCostPerTenantMonth); err != nil {
		return err
	}
	// Every call keeps its file in the run's inbox, which only such a volume
	// gives; the tool refuses without one.
	inboxes := false
	for _, v := range c.Volumes {
		inboxes = inboxes || v.DynamicRoot
	}
	if !inboxes {
		c.Warnings = append(c.Warnings, "media is set and no volume has dynamic_root: true, so runs have no inbox to keep a file in and every Media call will be refused (no_run)")
	}
	r := m.Resolved()
	_, perRun := MediaMoneyCap(r.MaxCostPerRun)
	_, perMonth := MediaMoneyCap(r.MaxCostPerTenantMonth)
	count := map[string]int{}
	for _, name := range sortedKeys(m.Profiles) {
		p := m.Profiles[name]
		if err := c.validateMediaProfile(name, p); err != nil {
			return err
		}
		count[p.Makes]++
		if perRun || perMonth {
			if err := c.requireMediaPrice("media.profiles."+name, p.Model); err != nil {
				return fmt.Errorf("%w; or set media.max_cost_per_run and media.max_cost_per_tenant_month to 0", err)
			}
		}
		if ref := c.Models[p.Model]; ref.License == ModelLicenseNoncommercial {
			c.Warnings = append(c.Warnings, fmt.Sprintf("media.profiles.%s uses models.%s, which is license: noncommercial: what it makes may not be used commercially", name, p.Model))
		}
	}
	for _, makes := range sortedKeys(m.Defaults) {
		name := m.Defaults[makes]
		if _, ok := mediaMakes[makes]; !ok {
			return fmt.Errorf("media.defaults: %q is not one of %s", makes, strings.Join(sortedKeys(mediaMakes), ", "))
		}
		p, ok := m.Profiles[name]
		if !ok {
			return fmt.Errorf("media.defaults.%s: %q is not one of media.profiles (%s)", makes, name, strings.Join(sortedKeys(m.Profiles), ", "))
		}
		if p.Makes != makes {
			return fmt.Errorf("media.defaults.%s: profile %q makes %s", makes, name, p.Makes)
		}
	}
	for _, makes := range sortedKeys(count) {
		if count[makes] > 1 && m.Defaults[makes] == "" {
			return fmt.Errorf("media.defaults.%s is required: %d profiles make %s, so a call that names none needs to know which", makes, count[makes], aMedia(makes))
		}
	}
	return nil
}

func (c *Config) validateMediaProfile(name string, p MediaProfile) error {
	place := "media.profiles." + name
	if !mediaProfileName.MatchString(name) {
		return fmt.Errorf("media.profiles: %q is not a profile name (lower-case letters, digits, - and _, at most 64)", name)
	}
	if p.Makes == "" {
		return fmt.Errorf("%s.makes is required (one of %s)", place, strings.Join(sortedKeys(mediaMakes), ", "))
	}
	kind, ok := mediaMakes[p.Makes]
	if !ok {
		return fmt.Errorf("%s.makes: %q is not one of %s", place, p.Makes, strings.Join(sortedKeys(mediaMakes), ", "))
	}
	drivers := mediaDrivers[p.Makes]
	if p.Model == "" {
		return fmt.Errorf("%s.model is required (a models: alias with kind: %s)", place, kind)
	}
	ref, ok := c.Models[p.Model]
	if !ok {
		return fmt.Errorf("%s.model: %q is not a models: alias (it must be one tagged kind: %s)", place, p.Model, kind)
	}
	// The tag is required, as for a synthesizer: no alias predates the kind.
	if ref.Kind != kind {
		have := ref.Kind
		if have == "" {
			have = "untagged (chat)"
		}
		return fmt.Errorf("%s.model: models.%s is kind: %s, and a model of kind: %s is needed here", place, p.Model, have, kind)
	}
	if ref.Model == "" {
		return fmt.Errorf("%s.model: models.%s must name its model with model:; a media model is not chosen from a provider's catalog", place, p.Model)
	}
	if ref.Provider == "" {
		return fmt.Errorf("%s.model: models.%s must name its provider:", place, p.Model)
	}
	pc, ok := c.Providers[ref.Provider]
	if !ok {
		return fmt.Errorf("%s.model: models.%s is served by provider %q, which is not declared in providers (declared: %s)", place, p.Model, ref.Provider, strings.Join(sortedKeys(c.Providers), ", "))
	}
	if !slices.Contains(drivers, pc.Driver) {
		return fmt.Errorf("%s.model: models.%s is served by provider %q on the %q driver, which does not make %s (drivers that do: %s)", place, p.Model, ref.Provider, pc.Driver, aMedia(p.Makes), strings.Join(drivers, ", "))
	}
	if p.Makes != MediaMakesPicture && len(p.Sizes) > 0 {
		return fmt.Errorf("%s.sizes is for a picture; %s has none", place, aMedia(p.Makes))
	}
	if p.Makes != MediaMakesPicture && p.Transparent {
		return fmt.Errorf("%s.transparent is for a picture; %s has no background to leave out", place, aMedia(p.Makes))
	}
	if MediaMakesAudio(p.Makes) && p.References != 0 {
		return fmt.Errorf("%s.references is for a picture; %s is made from words alone", place, aMedia(p.Makes))
	}
	if p.Makes == MediaMakesSound && pc.BaseURL == "" {
		return fmt.Errorf("%s.model: models.%s is served by provider %q, which names no base_url: OpenAI itself makes no sounds, so this needs your own server", place, p.Model, ref.Provider)
	}
	if p.MaxSeconds != 0 && !MediaMakesAudio(p.Makes) {
		return fmt.Errorf("%s.max_seconds is for a sound or music; %s has no length", place, aMedia(p.Makes))
	}
	most, def := MediaMaxSoundSeconds, MediaDefaultSoundSeconds
	if p.Makes == MediaMakesMusic {
		most, def = MediaMaxMusicSeconds, MediaDefaultMusicSeconds
	}
	if p.MaxSeconds < 0 || p.MaxSeconds > most {
		return fmt.Errorf("%s.max_seconds must be 1 to %d (0 = %d), got %d", place, most, def, p.MaxSeconds)
	}
	seen := map[string]bool{}
	for _, s := range p.Sizes {
		if !slices.Contains(mediaSizes, s) {
			return fmt.Errorf("%s.sizes: %q is not one of %s", place, s, strings.Join(mediaSizes, ", "))
		}
		if seen[s] {
			return fmt.Errorf("%s.sizes: %q is listed twice", place, s)
		}
		seen[s] = true
	}
	if p.References < 0 || p.References > MediaMaxReferences {
		return fmt.Errorf("%s.references must be 0 to %d, got %d", place, MediaMaxReferences, p.References)
	}
	return nil
}

// aMedia is what a profile makes, as a sentence names one of it.
func aMedia(makes string) string {
	if makes == MediaMakesMusic {
		return makes
	}
	return "a " + makes
}

// requireMediaPrice refuses a model a money limit could not count: one with no
// price, or one priced in another currency than the limit's. A model listed at
// 0 has a price.
func (c *Config) requireMediaPrice(place, alias string) error {
	ref := c.Models[alias]
	_, currency, ok := c.Pricing.lookup(ref.Provider, ref.Model)
	key := ref.Provider + "/" + ref.Model
	if !ok {
		return fmt.Errorf("%s: a money limit on generation is in force and pricing.models has no %q, so its cost could not be counted: add it (%s: 0 for a model of your own)", place, key, mediaPriceUnit(ref.Kind))
	}
	if want := c.Pricing.DefaultCurrency(); currency != want {
		return fmt.Errorf("%s: pricing.models %q is in %s and the money limits on generation are in %s", place, key, currency, want)
	}
	return nil
}

// mediaPriceUnit is the price a model of kind is most likely to have.
func mediaPriceUnit(kind string) string {
	if kind == ModelKindAudioGenerator {
		return "per_minute"
	}
	return "per_piece"
}

// checkMoney refuses a limit that is not an amount.
func checkMoney(place string, v *float64) error {
	if v != nil && (*v < 0 || math.IsNaN(*v) || math.IsInf(*v, 0)) {
		return fmt.Errorf("%s must be an amount >= 0 (0 = no limit), got %v", place, *v)
	}
	return nil
}

// CapsMoney reports whether a resolved block limits what generation may cost, a
// limit that can count only a model with a price.
func (m *MediaConfig) CapsMoney() bool {
	_, perRun := MediaMoneyCap(m.MaxCostPerRun)
	_, perMonth := MediaMoneyCap(m.MaxCostPerTenantMonth)
	return perRun || perMonth
}

// ProfileNames are the block's profiles in name order.
func (m *MediaConfig) ProfileNames() []string {
	if m == nil {
		return nil
	}
	return sortedKeys(m.Profiles)
}
