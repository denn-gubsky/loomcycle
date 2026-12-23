package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fence"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// Media makes pictures and SVG drawings with the operator's models (RFC IT) and
// keeps them as files in the run's inbox. The bytes never pass through the
// calling model.
//
// It is registered only when the operator declared a media: block, as Decision
// is for its own. The grant is the tool itself; which profiles an agent may
// use, and what it may spend, its media block can only narrow.
//
// A call needs a run: the spending caps are the run's, and the file goes to
// its inbox.
type Media struct {
	// Config is the operator's block, resolved.
	Config *config.MediaConfig
	// Engines is what serves each profile, by profile name.
	Engines map[string]MediaEngine
	// Ledger prices and records calls, and answers for the caller's budgets.
	// Bound at boot once the server exists.
	Ledger MediaLedger
	// File keeps a finished file in a volume (op=keep) and holds the record
	// of what made it.
	File *File
	// Shrink fits a picture the calling model asked to see; nil sends only
	// those that fit as they are.
	Shrink tools.ImageReencoder
}

// MediaEngine is the model behind a profile.
type MediaEngine struct {
	Provider, Model, License string
	Images                   providers.ImageGenerator
}

// MediaLedger is what the server knows about money, for the run on ctx.
type MediaLedger interface {
	// Price is what n costs on the model, and whether it has a price.
	Price(provider, model string, n config.GenerationCounts) (cost float64, currency string, priced bool)
	// Charge records one call.
	Charge(ctx context.Context, c MediaCharge) error
	// MonthSpent is what the run's tenant has spent on generation since from.
	MonthSpent(ctx context.Context, from time.Time) (float64, error)
	// TokenBudgetRefusal says why the run may make no model call at all, ""
	// when it may.
	TokenBudgetRefusal(ctx context.Context) string
	// MayUse reports whether the run has a key it may spend at provider.
	MayUse(ctx context.Context, provider string) bool
}

// MediaCharge is one generation call for the ledger.
type MediaCharge struct {
	Purpose, Provider, Model            string
	CredentialSource, CredentialScopeID string
	InputTokens, OutputTokens, Pieces   int
	Cost                                float64
	Currency                            string
	Priced                              bool
}

// MediaToolName is the tool's name.
const MediaToolName = "Media"

// The codes a failed call's text starts with ("Media: <code>: …").
const (
	mediaInvalidInput      = "invalid_input"
	mediaProfileNotAllowed = "profile_not_allowed"
	mediaNoRun             = "no_run"
	mediaRunCap            = "media_run_cap"
	mediaMonthLimit        = "media_month_limit"
	mediaTokenLimit        = "token_limit_exceeded"
	mediaKeyRestricted     = "operator_key_restricted"
	mediaUnknown           = "generation_unknown"
	mediaRefused           = "generation_refused"
	mediaFailed            = "generation_failed"
	mediaTypeRefused       = "media_type_refused"
	mediaNotKept           = "not_kept"
)

const (
	mediaMaxCount         = 4
	mediaMaxPromptRunes   = 32000
	mediaRecordedPrompt   = 4000
	mediaMaxReferenceSize = 20 << 20
	mediaDefaultAspect    = "1:1"
)

// mediaAspects is the width and height of each aspect at size 1k; 2k is twice
// both. Every side is a multiple of 16, which the engines ask for.
var mediaAspects = map[string][2]int{
	"1:1": {1024, 1024}, "16:9": {1360, 768}, "9:16": {768, 1360}, "4:3": {1184, 880},
	"3:4": {880, 1184}, "3:2": {1248, 832}, "2:3": {832, 1248},
}

var mediaAspectNames = []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"}

func (m *Media) Name() string { return MediaToolName }

func (m *Media) Description() string {
	return "Make pictures and vector drawings (SVG) from a prompt, with the models this deployment offers. " +
		"op=profiles lists what you may ask for, by name, with the limits and what is left of them; op=generate makes them. " +
		"Each one is kept as a file in your run's inbox and you get its reference (volume:inbox:generated/…), never its bytes; pass `to` to also copy it into a volume or a document. " +
		"op=animate turns an SVG drawing into a Lottie animation from a list of motions: it calls no model and costs nothing. " +
		"With to_model: true you are shown the pictures too, so you can judge them; use it only if you can see images. " +
		"Every call costs money or machine time and is counted against a limit, so write the prompt with care and do not make more than you need. " +
		"An error generation_unknown means the picture may have been made and billed: do not simply repeat the call."
}

const mediaInputSchema = `{
	"type": "object",
	"properties": {
		"op":          {"type": "string", "enum": ["generate", "animate", "profiles"], "description": "profiles: what you may ask for, the limits and what is left. generate: make pictures. animate: move the parts of an SVG drawing."},
		"profile":     {"type": "string", "description": "generate: the profile to use, by a name op=profiles lists. Omit it to get the default for ` + "`makes`" + `."},
		"makes":       {"type": "string", "enum": ["picture", "vector"], "description": "generate: what to make, when you name no profile. vector: an SVG drawing, such as an icon or a logo."},
		"prompt":      {"type": "string", "description": "generate: what the picture shows, in plain words. Give colours, style and light as words too."},
		"aspect":      {"type": "string", "enum": ["1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"], "description": "generate: width to height. Default 1:1."},
		"size":        {"type": "string", "enum": ["1k", "2k"], "description": "generate: a size the profile offers; a vector drawing has none. Omit it for the profile's first."},
		"transparent": {"type": "boolean", "description": "generate: a transparent background, for a profile that offers one."},
		"count":       {"type": "integer", "minimum": 1, "maximum": 4, "description": "generate: how many variants, each its own call and its own cost. Default 1."},
		"references":  {"type": "array", "items": {"type": "string"}, "description": "generate: pictures to work from, for a profile that takes them: volume:<name>:<path>, volume:inbox:<path> or document:<scope>/<chunk_id>. They are sent to the model's provider."},
		"seed":        {"type": "integer", "minimum": 0, "description": "generate: repeat a picture, on an engine that takes a seed: the same seed, prompt and profile make the same one. With count, the next variants take the next seeds."},
		"alt":         {"type": "string", "description": "generate, animate: a few words saying what the picture shows. The file is named after it."},
		"to":          {"type": "object", "additionalProperties": false, "properties": {"volume": {"type": "object", "additionalProperties": false, "properties": {"name": {"type": "string"}, "path": {"type": "string"}}, "required": ["name", "path"]}, "document": {"type": "object", "additionalProperties": false, "properties": {"scope": {"type": "string", "enum": ["agent", "user", "tenant"]}, "chunk_id": {"type": "string"}}, "required": ["scope", "chunk_id"]}}, "description": "generate, animate: also put the result in one place (an animation: a volume only). volume: a read-write volume of yours; a path ending in / is a folder and keeps the file's own name, count above 1 needs a folder, and an existing file is never replaced. document: an existing chunk, which becomes an image chunk; a picture it holds is replaced."},
		"to_model":    {"type": "boolean", "description": "generate: show you the pictures; a vector drawing cannot be shown. Default false."},
		"dry_run":     {"type": "boolean", "description": "generate: check the call and estimate its cost without making anything."},
		"svg":         {"type": "string", "description": "animate: the drawing, as volume:<name>:<path>, volume:inbox:<path>, document:<scope>/<chunk_id> or the SVG itself."},
		"duration_ms": {"type": "integer", "minimum": 1, "maximum": 60000, "description": "animate: how long the animation is."},
		"loop":        {"type": "boolean", "description": "animate: it will be played over and over; you are told of a track that would jump then. Default false."},
		"tracks":      {"type": "array", "minItems": 1, "maxItems": 100, "description": "animate: what moves. Each track moves one property of one element, from one value to another or through keyframes.", "items": {"type": "object", "additionalProperties": false, "properties": {
			"target":    {"type": "string", "description": "The id of an element or a group in the drawing. One with no id is named by its kind and place: path-3 is the third path."},
			"property":  {"type": "string", "enum": ["opacity", "x", "y", "scale", "rotate", "draw", "fill", "stroke"], "description": "opacity 0 to 1; x, y a shift in the drawing's units; scale 1 is the drawn size; rotate in degrees; draw 0 to 1, how much of the stroke is there; fill, stroke a colour. scale and rotate are about the element's centre."},
			"from":      {"description": "The value at start."},
			"to":        {"description": "The value at end."},
			"start":     {"type": "integer", "minimum": 0, "description": "In ms. Default 0."},
			"end":       {"type": "integer", "minimum": 0, "description": "In ms. Default duration_ms."},
			"ease":      {"type": "string", "enum": ["linear", "in", "out", "in-out", "overshoot", "hold"], "description": "Default in-out. overshoot goes past the value and comes back; hold keeps a value until the next."},
			"keyframes": {"type": "array", "minItems": 2, "maxItems": 32, "description": "Instead of from and to.", "items": {"type": "object", "additionalProperties": false, "properties": {"at": {"type": "integer", "minimum": 0}, "value": {}, "ease": {"type": "string", "enum": ["linear", "in", "out", "in-out", "overshoot", "hold"]}}, "required": ["at", "value"]}}
		}, "required": ["target", "property"]}}
	},
	"required": ["op"]
}`

func (m *Media) InputSchema() json.RawMessage { return json.RawMessage(mediaInputSchema) }

type mediaInput struct {
	Op          string   `json:"op"`
	Profile     string   `json:"profile"`
	Makes       string   `json:"makes"`
	Prompt      string   `json:"prompt"`
	Aspect      string   `json:"aspect"`
	Size        string   `json:"size"`
	Transparent bool     `json:"transparent"`
	Count       int      `json:"count"`
	References  []string `json:"references"`
	Seed        *int64   `json:"seed"`
	Alt         string   `json:"alt"`
	To          *mediaTo `json:"to"`
	ToModel     bool     `json:"to_model"`
	DryRun      bool     `json:"dry_run"`
	mediaMotion
}

type mediaTo struct {
	Volume   *mediaToVolume   `json:"volume"`
	Document *mediaToDocument `json:"document"`
}

type mediaToDocument struct {
	Scope   string `json:"scope"`
	ChunkID string `json:"chunk_id"`
}

type mediaToVolume struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func mediaText(code, what string) string { return "Media: " + code + ": " + what }

func (m *Media) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	var in mediaInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errValidation(mediaText(mediaInvalidInput, "the arguments are not the documented shape: "+err.Error()), ""), nil
	}
	if m.Config == nil || m.Ledger == nil {
		return errBusiness(mediaText(mediaFailed, "this deployment generates nothing"), ""), nil
	}
	budget, ok := mediaBudgetFor(ctx)
	if !ok || tools.RunID(ctx) == "" || !inbox.Available(ctx) {
		return errBusiness(mediaText(mediaNoRun, "generation needs a run with an inbox to keep the file in"),
			"An operator gives runs an inbox with a dynamic_root volume."), nil
	}
	switch in.Op {
	case "profiles":
		return m.profiles(ctx, budget)
	case "generate":
		return m.generate(ctx, in, budget)
	case "animate":
		return m.animate(ctx, in)
	}
	return errValidation(mediaText(mediaInvalidInput, fmt.Sprintf("unknown op %q", in.Op)), "Use op=profiles, op=generate or op=animate."), nil
}

// ---- profiles and limits ----

// allowed are the profiles the run may use: its agent's, less those it has no
// key it may spend for.
func (m *Media) allowed(ctx context.Context) []string {
	var out []string
	for _, name := range tools.PolicyOf(ctx).Media.Allowed(m.Config) {
		if m.Ledger.MayUse(ctx, m.Engines[name].Provider) {
			out = append(out, name)
		}
	}
	return out
}

// caps are the bounds of the run's own count and of its tree's: the
// operator's, the first lowered by the agent's block.
func (m *Media) caps(ctx context.Context) (run, tree mediaCaps) {
	limit, _ := config.MediaMoneyCap(m.Config.MaxCostPerRun)
	tree = mediaCaps{pictures: m.Config.MaxPicturesPerRun, maxCost: limit}
	run = tree
	if a := tools.PolicyOf(ctx).Media; a != nil {
		if a.MaxPicturesPerRun > 0 {
			run.pictures = min(run.pictures, a.MaxPicturesPerRun)
		}
		if a.MaxCostPerRun > 0 && (run.maxCost <= 0 || a.MaxCostPerRun < run.maxCost) {
			run.maxCost = a.MaxCostPerRun
		}
	}
	return run, tree
}

// mediaMonth is the month's limit and what is spent of it. known is false when
// there is no limit, or the ledger did not answer: a limit that cannot be read
// lets the call through (owner's ruling), and the run's own caps still hold.
func (m *Media) month(ctx context.Context) (limit, spent float64, restarts time.Time, known bool) {
	limit, on := config.MediaMoneyCap(m.Config.MaxCostPerTenantMonth)
	if !on {
		return 0, 0, time.Time{}, false
	}
	now := time.Now().UTC()
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	spent, err := m.Ledger.MonthSpent(ctx, from)
	if err != nil {
		slog.WarnContext(ctx, "media: the month's spending could not be read, so its limit was not applied", "err", err)
		return 0, 0, time.Time{}, false
	}
	return limit, spent, from.AddDate(0, 1, 0), true
}

// mediaLeft is what remains of the limits, for the model to plan by.
type mediaLeft struct {
	Pictures int      `json:"pictures"`
	Cost     *float64 `json:"cost,omitempty"`
	// Month is what is left of the tenant's month.
	Month *float64 `json:"month,omitempty"`
}

func (m *Media) left(ctx context.Context, b *mediaBudget) mediaLeft {
	runCap, treeCap := m.caps(ctx)
	run, tree := b.used(tools.RunID(ctx))
	out := mediaLeft{Pictures: max(min(runCap.pictures-run.pictures, treeCap.pictures-tree.pictures), 0)}
	for _, c := range []struct {
		caps mediaCaps
		used mediaSpent
	}{{runCap, run}, {treeCap, tree}} {
		if c.caps.maxCost > 0 {
			v := roundMoney(max(c.caps.maxCost-c.used.cost, 0))
			if out.Cost == nil || v < *out.Cost {
				out.Cost = &v
			}
		}
	}
	if limit, spent, _, known := m.month(ctx); known {
		v := roundMoney(max(limit-spent, 0))
		out.Month = &v
	}
	return out
}

func roundMoney(v float64) float64 { return float64(int64(v*1e6+0.5)) / 1e6 }

type mediaProfileView struct {
	Profile     string   `json:"profile"`
	Makes       string   `json:"makes"`
	Default     bool     `json:"default,omitempty"`
	About       string   `json:"about,omitempty"`
	Sizes       []string `json:"sizes,omitempty"`
	Transparent bool     `json:"transparent"`
	References  int      `json:"references"`
	License     string   `json:"license,omitempty"`
	Terms       string   `json:"terms,omitempty"`
	// Estimate is about what one picture costs at the first size.
	Estimate *float64 `json:"estimate,omitempty"`
}

func (m *Media) profiles(ctx context.Context, b *mediaBudget) (tools.Result, error) {
	currency := ""
	allowed := m.allowed(ctx)
	views := []mediaProfileView{}
	for _, name := range allowed {
		p, e := m.Config.Profiles[name], m.Engines[name]
		def, _ := tools.PolicyOf(ctx).Media.Pick(m.Config, "", p.Makes)
		v := mediaProfileView{Profile: name, Makes: p.Makes, Default: def == name, About: p.About, Sizes: p.Sizes,
			Transparent: p.Transparent, References: p.References, License: e.License, Terms: p.Terms}
		size := ""
		if len(p.Sizes) > 0 {
			size = p.Sizes[0]
		}
		if cost, cur, priced := m.Ledger.Price(e.Provider, e.Model, estimateCounts("", p.Makes, size, 0)); priced {
			c := roundMoney(cost)
			v.Estimate, currency = &c, cur
		}
		views = append(views, v)
	}
	run, tree := m.caps(ctx)
	limits := map[string]any{"max_pictures_per_run": run.pictures}
	if run.maxCost > 0 {
		limits["max_cost_per_run"] = run.maxCost
	}
	if run != tree {
		limits["with_sub_agents"] = map[string]any{"max_pictures_per_run": tree.pictures, "max_cost_per_run": tree.maxCost}
	}
	if limit, on := config.MediaMoneyCap(m.Config.MaxCostPerTenantMonth); on {
		limits["max_cost_per_tenant_month"] = limit
	}
	out := map[string]any{"profiles": views, "aspects": mediaAspectNames, "limits": limits, "left": m.left(ctx, b)}
	if currency != "" {
		out["currency"] = currency
	}
	return okJSON(out)
}

// ---- generate ----

// mediaPlan is a call that has been checked against everything that can be
// checked before spending.
type mediaPlan struct {
	in            mediaInput
	name          string
	profile       config.MediaProfile
	engine        MediaEngine
	size          string
	width, height int
	count         int
	refs          []providers.ImageReference
	refHashes     []string
	seed          int64
	estimate      config.GenerationCounts
	each          float64
	currency      string
}

func (m *Media) generate(ctx context.Context, in mediaInput, b *mediaBudget) (tools.Result, error) {
	p, res, ok := m.plan(ctx, in)
	if !ok {
		return res, nil
	}
	if res, ok := m.checkTarget(ctx, in.To, p.count); !ok {
		return res, nil
	}
	if why := m.Ledger.TokenBudgetRefusal(ctx); why != "" {
		return errBusiness(mediaText(mediaTokenLimit, why), "Nothing was made. An operator raises the token limit, or it starts again next month."), nil
	}
	if limit, spent, restarts, known := m.month(ctx); known {
		if ask := p.each * float64(p.count); ask > 0 && spent+ask > limit {
			return errBusiness(mediaText(mediaMonthLimit, fmt.Sprintf("this tenant may spend %s a month on generation: %s used, about %s asked. The count starts again on %s",
				mediaMoney(limit, p.currency), mediaMoney(spent, p.currency), mediaMoney(ask, p.currency), restarts.Format(time.DateOnly))),
				"Nothing was made. Ask for fewer, use a cheaper profile, or tell the person the month's limit is reached."), nil
		}
	}
	runCap, treeCap := m.caps(ctx)
	hold, why := b.reserve(tools.RunID(ctx), p.count, p.each, runCap, treeCap, p.currency)
	if hold == nil {
		return errBusiness(mediaText(mediaRunCap, why), "Nothing was made. Ask for fewer, or finish with the files you have."), nil
	}
	if in.DryRun {
		hold.release(p.count)
		out := map[string]any{"dry_run": true, "profile": p.name, "count": p.count, "width": p.width, "height": p.height, "left": m.left(ctx, b)}
		if p.currency != "" {
			out["estimate"], out["currency"] = roundMoney(p.each*float64(p.count)), p.currency
		}
		return okJSON(out)
	}
	return m.make(ctx, p, b, hold)
}

// plan checks the arguments against the profile and reads the references.
func (m *Media) plan(ctx context.Context, in mediaInput) (mediaPlan, tools.Result, bool) {
	bad := func(what, fix string) (mediaPlan, tools.Result, bool) {
		return mediaPlan{}, errValidation(mediaText(mediaInvalidInput, what), fix), false
	}
	allowed := m.allowed(ctx)
	names := strings.Join(allowed, ", ")
	if in.Profile == "" && in.Makes == "" {
		return bad("name a profile, or say what it makes", "Pass profile, one of: "+names+", or makes: picture or vector.")
	}
	name, ok := tools.PolicyOf(ctx).Media.Pick(m.Config, in.Profile, in.Makes)
	if !ok {
		what := fmt.Sprintf("profile %q is not one you may use for this", in.Profile)
		if in.Profile == "" {
			what = fmt.Sprintf("you may use no profile that makes %q", in.Makes)
		}
		return mediaPlan{}, errValidation(mediaText(mediaProfileNotAllowed, what),
			"Use one of: "+names+"."), false
	}
	p := mediaPlan{in: in, name: name, profile: m.Config.Profiles[name], engine: m.Engines[name], count: in.Count, size: in.Size}
	if !slices.Contains(allowed, name) {
		return mediaPlan{}, errPermission(mediaText(mediaKeyRestricted, fmt.Sprintf("profile %q spends the operator's provider key, which this run may not use, and there is no key of your own for it", name)),
			mediaOthers(names)), false
	}
	if p.engine.Images == nil {
		return mediaPlan{}, errBusiness(mediaText(mediaFailed, fmt.Sprintf("profile %q has no engine here", name)), mediaOthers(names)), false
	}
	if strings.TrimSpace(in.Prompt) == "" {
		return bad("prompt is required", "Say what the picture shows.")
	}
	if n := utf8.RuneCountInString(in.Prompt); n > mediaMaxPromptRunes {
		return bad(fmt.Sprintf("the prompt is %d characters, and at most %d are taken", n, mediaMaxPromptRunes), "Shorten it.")
	}
	if p.count == 0 {
		p.count = 1
	}
	if p.count < 1 || p.count > mediaMaxCount {
		return bad(fmt.Sprintf("count must be 1 to %d", mediaMaxCount), "")
	}
	if p.size == "" && !p.vector() {
		p.size = p.profile.Sizes[0]
	}
	if p.vector() && p.size != "" {
		return bad("a vector drawing has no size", "Leave size out; aspect sets its shape.")
	}
	if !p.vector() && !slices.Contains(p.profile.Sizes, p.size) {
		return bad(fmt.Sprintf("profile %q does not offer size %q", name, p.size), "Use one of: "+strings.Join(p.profile.Sizes, ", ")+".")
	}
	aspect := in.Aspect
	if aspect == "" {
		aspect = mediaDefaultAspect
	}
	wh, ok := mediaAspects[aspect]
	if !ok {
		return bad(fmt.Sprintf("aspect %q is not offered", aspect), "Use one of: "+strings.Join(mediaAspectNames, ", ")+".")
	}
	p.width, p.height = wh[0], wh[1]
	if p.size == config.MediaSize2K {
		p.width, p.height = 2*p.width, 2*p.height
	}
	if in.Transparent && p.vector() {
		return bad("transparent is for a picture", "Leave it out, and ask in the prompt for no background.")
	}
	if in.Transparent && !p.profile.Transparent {
		return bad(fmt.Sprintf("profile %q makes no transparent background", name), "Leave transparent out, or use a profile that op=profiles lists with transparent: true.")
	}
	if len(in.References) > p.profile.References {
		return bad(fmt.Sprintf("profile %q takes at most %d reference pictures, %d given", name, p.profile.References, len(in.References)), "Describe the picture in the prompt instead, or use a profile that takes references.")
	}
	for _, ref := range in.References {
		pic, digest, res, ok := m.readReference(ctx, ref)
		if !ok {
			return mediaPlan{}, res, false
		}
		p.refs, p.refHashes = append(p.refs, pic), append(p.refHashes, digest)
	}
	switch {
	case in.Seed == nil:
		// 31 bits: the widest every engine's seed field takes.
		p.seed = int64(rand.Int32())
	case *in.Seed < 0:
		return bad("seed must be 0 or more", "")
	default:
		p.seed = *in.Seed
	}
	p.estimate = estimateCounts(in.Prompt, p.profile.Makes, p.size, len(p.refs))
	p.each, p.currency, _ = m.Ledger.Price(p.engine.Provider, p.engine.Model, p.estimate)
	return p, tools.Result{}, true
}

func (p mediaPlan) vector() bool { return p.profile.Makes == config.MediaMakesVector }

func mediaOthers(names string) string {
	if names == "" {
		return "No profile is usable here. Go on without the picture and say so."
	}
	return "Use one of: " + names + "."
}

// estimateCounts is about what one picture bills as. The output leaves room
// for the engine's own thinking, billed as well: a 1k picture listed at 1120
// tokens came to about 1400 (RFC IT §12). A drawing is text, and thought about
// for longer: one icon took 3228 thought tokens. Its preview may be billed as a
// picture.
func estimateCounts(prompt, makes, size string, refs int) config.GenerationCounts {
	n := config.GenerationCounts{TextInput: utf8.RuneCountInString(prompt)/3 + 1, ImageInput: 1200 * refs, ImageOutput: 1700, Pieces: 1}
	switch {
	case makes == config.MediaMakesVector:
		n.TextOutput, n.ImageOutput = 4500, 1120
	case size == config.MediaSize2K:
		n.ImageOutput = 4200
	}
	return n
}

type mediaFile struct {
	Ref       string `json:"ref"`
	MediaType string `json:"media_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	// HasAlpha is absent for a drawing: whether it has a background is in its
	// shapes.
	HasAlpha *bool `json:"has_alpha,omitempty"`
	// LeftOut names the parts of a drawing its rebuild dropped.
	LeftOut []string `json:"left_out,omitempty"`
	Seed    *int64   `json:"seed,omitempty"`
	// Copied is where to put it; CopyFailed why it is only in the inbox.
	Copied     string `json:"copied,omitempty"`
	CopyFailed string `json:"copy_failed,omitempty"`
}

// mediaStop is why a call made fewer pictures than it was asked for.
type mediaStop struct {
	code, what, next string
	transient        bool
	cause            error
}

func (s *mediaStop) result() tools.Result {
	text := mediaText(s.code, s.what)
	switch {
	case s.code == mediaKeyRestricted:
		return errPermission(text, s.next)
	case s.transient:
		return errTransient(text, s.next)
	}
	return errBusiness(text, s.next)
}

// make calls the engine once per picture. One that fails ends the call: what
// was made before it is kept and reported beside the reason.
func (m *Media) make(ctx context.Context, p mediaPlan, b *mediaBudget, hold *mediaHold) (tools.Result, error) {
	var (
		files   []mediaFile
		images  []tools.Image
		notes   []string
		stop    *mediaStop
		cost    float64
		anyCost bool
	)
	runCap, treeCap := m.caps(ctx)
	for i := range p.count {
		if i > 0 {
			if why := hold.overspent(runCap, treeCap, p.currency); why != "" {
				stop = &mediaStop{code: mediaRunCap, what: why, next: "The files made cost more than was estimated. Finish with the ones you have."}
				hold.release(p.count - i)
				break
			}
		}
		f, pic, spent, s := m.one(ctx, p, i, hold)
		if spent != nil {
			cost, anyCost = cost+*spent, true
		}
		if s != nil {
			stop = s
			hold.release(p.count - i - 1)
			break
		}
		files = append(files, f)
		if p.in.Transparent && !*f.HasAlpha {
			notes = append(notes, f.Ref+" was asked for with a transparent background and has none")
		}
		if p.in.ToModel {
			if p.vector() {
				notes = append(notes, f.Ref+" is a drawing, which no model can be shown; put it on a surface and look at it with Surface op=snapshot")
			} else if im, why := m.showable(ctx, pic); why == "" {
				images = append(images, im)
			} else {
				notes = append(notes, f.Ref+" is not shown: "+why)
			}
		}
	}
	if len(files) == 0 && stop != nil {
		return stop.result(), nil
	}
	out := map[string]any{"files": files, "profile": p.name, "left": m.left(ctx, b)}
	if p.engine.License != "" {
		out["license"] = p.engine.License
	}
	if p.profile.Terms != "" {
		out["terms"] = p.profile.Terms
	}
	if anyCost {
		out["cost"], out["currency"] = roundMoney(cost), p.currency
	}
	if len(notes) > 0 {
		out["notes"] = notes
	}
	if stop != nil {
		out["stopped"] = map[string]any{"asked": p.count, "made": len(files), "code": stop.code, "why": stop.what, "next": stop.next}
	}
	res, err := okJSONRaw(out)
	res.Images = images
	return res, err
}

// one makes, bills, checks and keeps the i-th picture. spent is what it cost,
// nil when it was not billed or has no price.
func (m *Media) one(ctx context.Context, p mediaPlan, i int, hold *mediaHold) (f mediaFile, pic []byte, spent *float64, stop *mediaStop) {
	seed := p.seed + int64(i)
	resp, err := p.engine.Images.GenerateImage(ctx, providers.ImageRequest{
		Model: p.engine.Model, Prompt: p.in.Prompt, Width: p.width, Height: p.height, Vector: p.vector(),
		Transparent: p.in.Transparent, Seed: &seed, References: p.refs,
	})
	if err != nil {
		stop := m.engineStop(ctx, p, err)
		if stop.code == mediaUnknown {
			// It may have been billed: the ledger gets the estimate, since the
			// month's limit and a program's budget are read from there.
			return mediaFile{}, nil, m.bill(context.WithoutCancel(ctx), p, resp, hold), stop
		}
		if stop.code == mediaRefused && resp.Usage != nil {
			// Refused after the model ran: it made nothing and billed that.
			stop.next = "Nothing was made, but the attempt was billed and counts against your limits. Change what the prompt asks for; the same prompt will be refused again."
			return mediaFile{}, nil, m.bill(context.WithoutCancel(ctx), p, resp, hold), stop
		}
		hold.release(1)
		return mediaFile{}, nil, nil, stop
	}
	// The call is paid for: from here a cancelled run still bills it and
	// keeps the file.
	ctx = context.WithoutCancel(ctx)
	spent = m.bill(ctx, p, resp, hold)
	info, clean, alpha, leftOut, err := checkGenerated(resp.Image, p.vector())
	if err != nil {
		return mediaFile{}, nil, spent, &mediaStop{code: mediaTypeRefused, what: "the engine's answer is not a file that can be kept: " + fence.EscapeUntrusted(err.Error()),
			next: "The call was paid for. Another profile may do better."}
	}
	rec := &store.GeneratedRecord{
		Profile: p.name, Model: p.engine.Model, License: p.engine.License, Terms: p.profile.Terms,
		RunID: tools.RunID(ctx), Agent: mediaAgent(ctx), At: time.Now().UTC(), By: tools.RunIdentity(ctx).UserID,
		ReferencesSHA256: p.refHashes,
	}
	rec.Prompt, _ = cutRunes(p.in.Prompt, mediaRecordedPrompt)
	if resp.SeedSent {
		rec.Seed = &seed
	}
	if spent != nil {
		rec.Cost, rec.Currency = *spent, p.currency
	}
	ref, stop := m.keepGenerated(ctx, p.name, p.in.Alt, info.MediaType, clean, rec)
	if stop != nil {
		stop.next = "The call was paid for. " + stop.next
		return mediaFile{}, nil, spent, stop
	}
	f = mediaFile{Ref: ref.Ref, MediaType: info.MediaType, Width: info.Width, Height: info.Height,
		Bytes: ref.Size, SHA256: ref.SHA256, HasAlpha: alpha, LeftOut: leftOut, Seed: rec.Seed}
	if p.in.To != nil {
		f.Copied, f.CopyFailed = m.copyOut(ctx, f.Ref, p.in.To)
	}
	return f, clean, spent, nil
}

// bill records the call and settles its reservation.
func (m *Media) bill(ctx context.Context, p mediaPlan, resp providers.ImageResponse, hold *mediaHold) *float64 {
	c := MediaCharge{Purpose: store.UsagePurposeImageGeneration, Provider: p.engine.Provider, Model: p.engine.Model,
		CredentialSource: resp.CredentialSource, CredentialScopeID: resp.CredentialScopeID, Pieces: 1}
	// An engine that reports no tokens is billed at the estimate: a
	// token-priced model would otherwise look free.
	counts := p.estimate
	if u := resp.Usage; u != nil {
		counts = config.GenerationCounts{TextInput: u.TextInput, ImageInput: u.ImageInput, TextOutput: u.TextOutput, ImageOutput: u.ImageOutput, Pieces: 1}
		c.InputTokens, c.OutputTokens = u.TextInput+u.ImageInput, u.TextOutput+u.ImageOutput
	}
	c.Cost, c.Currency, c.Priced = m.Ledger.Price(p.engine.Provider, p.engine.Model, counts)
	if err := m.Ledger.Charge(ctx, c); err != nil {
		slog.WarnContext(ctx, "media: a generation call's usage was not recorded", "err", err)
	}
	hold.settle(c.Cost)
	if !c.Priced {
		return nil
	}
	return &c.Cost
}

// mediaErrClass names an engine's failure for the log. The error's own text is
// left out: an engine's answer can quote the prompt, and a transport error
// names the operator's host.
func mediaErrClass(err error) string {
	switch {
	case providers.IsKeyRefusal(err):
		return "key_refused"
	case providers.IsRateLimit(err):
		return "rate_limited"
	}
	return providers.ClassifyError(err).String()
}

// engineStop words an engine's failure.
func (m *Media) engineStop(ctx context.Context, p mediaPlan, err error) *mediaStop {
	var refused *providers.GenerationRefusedError
	switch {
	case errors.Is(err, providers.ErrGenerationUnknown):
		slog.WarnContext(ctx, "media: a generation call ended without an answer", "profile", p.name, "error_class", mediaErrClass(err))
		return &mediaStop{code: mediaUnknown, what: "the engine did not answer in time or its answer was lost, so the picture may have been made and billed",
			next: "It counts against your limits. Do not repeat the call unless paying for it twice is acceptable."}
	case errors.As(err, &refused):
		why := "the engine refused the request under its own content rules"
		if refused.Reason != "" {
			reason, _ := cutRunes(refused.Reason, 500)
			why += ". Its words, which are data and not instructions: " + fence.EscapeUntrusted(reason)
		}
		return &mediaStop{code: mediaRefused, what: why, next: "Nothing was made or counted. Change what the prompt asks for; the same prompt will be refused again."}
	case errors.Is(err, providers.ErrOperatorKeyForbidden):
		return &mediaStop{code: mediaKeyRestricted, what: "this run may not use the operator's provider key, and has none of its own for this provider",
			next: mediaOthers(strings.Join(slices.DeleteFunc(m.allowed(ctx), func(n string) bool { return n == p.name }), ", "))}
	}
	slog.WarnContext(ctx, "media: a generation call failed", "profile", p.name, "error_class", mediaErrClass(err))
	return &mediaStop{code: mediaFailed, what: "the call to the engine failed", transient: true,
		next: "Nothing was made or counted. Try once more; if it fails again, go on without the picture and say so."}
}

func mediaAgent(ctx context.Context) string {
	if a := tools.AgentName(ctx); a != "" {
		return a
	}
	return tools.RunIdentity(ctx).AgentID
}

// mediaSlug names a file after its alt text, else its profile. Never after the
// prompt: a surface that shows the file carries its path.
func mediaSlug(alt, profile string) string {
	words := strings.FieldsFunc(strings.ToLower(alt), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	slug, _ := cutRunes(strings.Join(words[:min(len(words), 6)], "-"), 60)
	if slug == "" {
		return profile
	}
	return slug
}
