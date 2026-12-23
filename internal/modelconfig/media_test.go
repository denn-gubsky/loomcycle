package modelconfig

import (
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// mediaBase is base with one alias for each thing media makes, and no money
// limit unless capped.
func mediaBase(capped bool) *config.Config {
	c := base()
	c.Providers["gemini"] = config.ProviderConfig{Driver: "gemini"}
	c.Providers["studio"] = config.ProviderConfig{Driver: "openai", BaseURL: "https://studio.example/v1"}
	c.Models["img"] = config.ModelRef{Provider: "openai", Model: "img-1", Kind: config.ModelKindImageGenerator, License: "commercial"}
	c.Models["draw"] = config.ModelRef{Provider: "gemini", Model: "draw-1", Kind: config.ModelKindImageGenerator}
	c.Models["fx"] = config.ModelRef{Provider: "studio", Model: "fx-1", Kind: config.ModelKindAudioGenerator}
	c.Models["song"] = config.ModelRef{Provider: "gemini", Model: "song-1", Kind: config.ModelKindAudioGenerator}
	limit := 0.0
	if capped {
		limit = 5
	}
	c.Media = (&config.MediaConfig{MaxCostPerRun: &limit, MaxCostPerTenantMonth: &limit, Profiles: map[string]config.MediaProfile{
		"photo": {Model: "img", Makes: config.MediaMakesPicture}, "icon": {Model: "draw", Makes: config.MediaMakesVector},
		"click": {Model: "fx", Makes: config.MediaMakesSound}, "theme": {Model: "song", Makes: config.MediaMakesMusic},
	}}).Resolved()
	for _, m := range []string{"openai/img-1", "gemini/draw-1", "studio/fx-1", "gemini/song-1", "gemini/priced"} {
		c.Pricing.Models[m] = config.ModelPrice{PerPiece: 0.04}
	}
	return c
}

func TestBuild_AMediaAliasMayMoveToAModelThatMakesTheSame(t *testing.T) {
	own := DefaultPolicy()
	own.OwnProviders = true
	const gateway = `"providers":{"gw":{"driver":"openai","base_url":"https://gw.example/v1"}},`
	for doc, want := range map[string]string{
		`{"models":{"img":{"provider":"gemini","model":"p2","kind":"image_generator"}}}`:         "",
		`{"models":{"img":{"provider":"openai","model":"p2","kind":"image_generator"}}}`:         "",
		`{"models":{"draw":{"provider":"openai","model":"p2","kind":"image_generator"}}}`:        `"icon" makes vector`,
		`{"models":{"img":{"provider":"anthropic","model":"p2","kind":"image_generator"}}}`:      `"photo" makes picture`,
		`{"models":{"song":{"provider":"studio","model":"p2","kind":"audio_generator"}}}`:        `"theme" makes music`,
		`{"models":{"fx":{"provider":"openai","model":"p2","kind":"audio_generator"}}}`:          "with a base_url",
		`{"models":{"img":{"provider":"openai","model":"p2"}}}`:                                  "give the new one that kind",
		`{"models":{"img":{"provider":"openai","model":"p2","kind":"audio_generator"}}}`:         "give the new one that kind",
		`{"models":{"img":{"provider":"openai","model_pattern":"p*","kind":"image_generator"}}}`: "must name its model",
		`{"models":{"new":{"provider":"openai","model":"p2","kind":"image_generator"}}}`:         "no alias of this name",
		`{"models":{"sonnet":{"provider":"openai","model":"p2","kind":"image_generator"}}}`:      "no alias of this name",
		`{"hide":{"models":["img"]}}`: "cannot be hidden",
		`{` + gateway + `"models":{"fx":{"provider":"gw","model":"p2","kind":"audio_generator"}}}`:   "",
		`{` + gateway + `"models":{"song":{"provider":"gw","model":"p2","kind":"audio_generator"}}}`: `"theme" makes music`,
		`{"models":{"judge":{"provider":"openai","model":"p2","kind":"decision"}}}`:                  "only chat, speech, transcription and media",
		`{"tiers":{"low":["img"]}}`: "image_generator",
	} {
		e := Build(mediaBase(false), nil, layer(t, doc), own)
		if p := problemText(e); (p == "") != (want == "") || !strings.Contains(p, want) {
			t.Errorf("%s: %q, want %q", doc, p, want)
		}
	}
	e := Build(mediaBase(false), nil, layer(t, `{"models":{"img":{"provider":"gemini","model":"p2","kind":"image_generator"}}}`), own)
	if ref := e.Config.Models["img"]; !ref.Stored || ref.License != "" {
		t.Errorf("the YAML's word on a licence stands beside another model: %+v", ref)
	}
}

// A limit counts money in the operator's currency, so a model a layer chose needs
// such a price: the operator's on an operator's provider, the tenant's on its own.
func TestBuild_AMediaModelNeedsAPriceWhileAMoneyLimitHolds(t *testing.T) {
	own := DefaultPolicy()
	own.OwnProviders = true
	img := func(provider, model, rest string) string {
		return `{"providers":{"gw":{"driver":"openai","base_url":"https://gw.example/v1"}},"models":{"img":{"provider":"` + provider + `","model":"` + model + `","kind":"image_generator"}}` + rest + `}`
	}
	for _, tc := range []struct {
		doc    string
		capped bool
		want   string
	}{
		{img("gemini", "priced", ""), true, ""},
		{img("gemini", "p2", ""), true, "an operator adds it"},
		{img("gemini", "p2", ""), false, ""},
		{img("gemini", "p2", `,"pricing":{"models":{"gemini/p2":{"per_piece":0}}}`), true, "an operator adds it"},
		{img("gw", "p2", ""), true, "add it under pricing"},
		{img("gw", "p2", ""), false, ""},
		{img("gw", "p2", `,"pricing":{"models":{"gw/p2":{"per_piece":0.1}}}`), true, ""},
		{img("gw", "p2", `,"pricing":{"models":{"gw/p2":{"per_piece":0.1,"currency":"EUR"}}}`), true, "add it under pricing"},
		{img("gw", "p2", `,"pricing":{"models":{"gw/p2":{"per_piece":0.1,"currency":"EUR"}}}`), false, "could not count"},
		// The tenant's price of the operator's own media model.
		{`{"pricing":{"currency":"EUR","models":{"openai/img-1":{"per_piece":0.1}}}}`, false, "could not count"},
		// Its other prices are its own affair.
		{`{"pricing":{"currency":"EUR","models":{"openai/m":{"input":1}}}}`, true, ""},
	} {
		if p := problemText(Build(mediaBase(tc.capped), nil, layer(t, tc.doc), own)); (p == "") != (tc.want == "") || !strings.Contains(p, tc.want) {
			t.Errorf("capped %v %s: %q, want %q", tc.capped, tc.doc, p, tc.want)
		}
	}
	// The deployment layer brings the price with the model.
	dep := layer(t, `{"models":{"img":{"provider":"gemini","model":"p2","kind":"image_generator"}},"pricing":{"models":{"gemini/p2":{"per_piece":0.1}}}}`)
	if p := problemText(Build(mediaBase(true), dep, nil, own)); p != "" {
		t.Errorf("deployment: %s", p)
	}
}
