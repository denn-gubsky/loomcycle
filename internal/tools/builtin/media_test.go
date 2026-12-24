package builtin

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox/inboxtest"
)

const mediaPrompt = "SECRETWORD a red kite over dunes"

// mediaFakeEngine answers each call with the next of its errors, then pictures.
type mediaFakeEngine struct {
	pic   []byte
	errs  []error
	reqs  []providers.ImageRequest
	usage *providers.ImageUsage
}

func (e *mediaFakeEngine) GenerateImage(_ context.Context, r providers.ImageRequest) (providers.ImageResponse, error) {
	n := len(e.reqs)
	e.reqs = append(e.reqs, r)
	if n < len(e.errs) && e.errs[n] != nil {
		return providers.ImageResponse{Usage: e.usage}, e.errs[n]
	}
	return providers.ImageResponse{Image: e.pic, SeedSent: true, Usage: e.usage, CredentialSource: "operator"}, nil
}

// mediaFakeLedger prices a piece at each, plus $1 per 1000 output tokens when
// tokens is set.
type mediaFakeLedger struct {
	each float64
	// perSecond is the price of a second of sound.
	perSecond float64
	tokens    bool
	month     float64
	monthErr  error
	refusal   string
	unusable  string
	charges   []MediaCharge
	sources   []string // whose key each price was asked for
}

func (l *mediaFakeLedger) Price(_ context.Context, source, _, _ string, n config.GenerationCounts) (float64, string, bool) {
	l.sources = append(l.sources, source)
	c := l.each*float64(n.Pieces) + l.perSecond*n.Seconds
	if l.tokens {
		c += float64(n.TextOutput+n.ImageOutput) / 1000
	}
	return c, "USD", true
}
func (l *mediaFakeLedger) Charge(_ context.Context, c MediaCharge) error {
	l.charges = append(l.charges, c)
	return nil
}
func (l *mediaFakeLedger) MonthSpent(context.Context, time.Time) (float64, error) {
	return l.month, l.monthErr
}
func (l *mediaFakeLedger) TokenBudgetRefusal(context.Context) string { return l.refusal }
func (l *mediaFakeLedger) MayUse(_ context.Context, prov string) error {
	if prov == l.unusable {
		return providers.ErrOperatorKeyForbidden
	}
	return nil
}

func mediaTestPNG(t *testing.T, alpha bool) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 8, 4))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	if alpha {
		img.SetNRGBA(0, 0, color.NRGBA{})
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// withPNGText puts a text chunk right after a PNG's header, as self-hosted
// engines do with the prompt.
func withPNGText(b []byte, text string) []byte {
	data := append([]byte("parameters\x00"), text...)
	c := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	c = append(append(c, "tEXt"...), data...)
	c = binary.BigEndian.AppendUint32(c, crc32.ChecksumIEEE(c[4:]))
	const ihdrEnd = 8 + 25
	return append(append(append([]byte{}, b[:ihdrEnd]...), c...), b[ihdrEnd:]...)
}

type mediaRig struct {
	tool   *Media
	engine *mediaFakeEngine
	ledger *mediaFakeLedger
	prov   *memProvenance
	ctx    context.Context
	docs   string // the root of the writable volume docs
}

func newMediaRig(t *testing.T) *mediaRig {
	t.Helper()
	month := 20.0
	cfg := (&config.MediaConfig{
		Defaults: map[string]string{"picture": "photo"},
		Profiles: map[string]config.MediaProfile{
			"photo": {Model: "p", Makes: "picture", About: "Photos", Sizes: []string{"1k", "2k"}, Transparent: true, References: 2, Terms: "Say it is generated."},
			"draft": {Model: "d", Makes: "picture", About: "Drafts"},
		},
		MaxCostPerTenantMonth: &month,
	}).Resolved()
	r := &mediaRig{engine: &mediaFakeEngine{pic: mediaTestPNG(t, false)}, ledger: &mediaFakeLedger{each: 0.1}, prov: newMemProvenance(), docs: t.TempDir()}
	r.tool = &Media{Config: cfg, Ledger: r.ledger, File: &File{Provenance: r.prov}, Engines: map[string]MediaEngine{
		"photo": {Provider: "cloud", Model: "nano", License: "commercial", Images: r.engine},
		"draft": {Provider: "local", Model: "z", Images: r.engine},
	}}
	ctx := inboxtest.New(t, "r1", inbox.Service{}).Ctx
	ctx = tools.WithAgentName(ctx, "artist")
	r.ctx = tools.WithRunPolicy(ctx, tools.RunPolicy{
		Tools:   []string{"Media", "Read", "Write"},
		Volumes: tools.VolumePolicyValue{Active: true, Bindings: []tools.VolumeBinding{{Name: "docs", Root: r.docs, Default: true}}},
	})
	return r
}

func (r *mediaRig) agent(m *config.AgentMedia) {
	r.ctx = tools.UpdateRunPolicy(r.ctx, func(p *tools.RunPolicy) { p.Media = m })
}

type mediaAnswer struct {
	Files   []mediaFile `json:"files"`
	Cost    float64     `json:"cost"`
	Left    mediaLeft   `json:"left"`
	Notes   []string    `json:"notes"`
	License string      `json:"license"`
	Terms   string      `json:"terms"`
	Stopped *struct {
		Made int    `json:"made"`
		Code string `json:"code"`
	} `json:"stopped"`
}

func (r *mediaRig) call(t *testing.T, args string) (mediaAnswer, tools.Result) {
	t.Helper()
	res, err := r.tool.Execute(r.ctx, json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	var a mediaAnswer
	if !res.IsError {
		if err := json.Unmarshal([]byte(res.Text), &a); err != nil {
			t.Fatalf("%v in %s", err, res.Text)
		}
	}
	return a, res
}

// refused checks a call was refused with code and that no engine was asked.
func (r *mediaRig) refused(t *testing.T, args, code string, parts ...string) {
	t.Helper()
	before := len(r.engine.reqs)
	_, res := r.call(t, args)
	if !res.IsError || !strings.HasPrefix(res.Text, "Media: "+code+": ") {
		t.Errorf("%s\n = %q, want %s", args, res.Text, code)
	}
	said := res.Text
	if res.Error != nil {
		said += "\n" + res.Error.Description
	}
	for _, p := range parts {
		if !strings.Contains(said, p) {
			t.Errorf("%s\n = %q, want it to say %q", args, said, p)
		}
	}
	if len(r.engine.reqs) != before {
		t.Errorf("%s: the engine was asked", args)
	}
}

func genArgs(extra string) string {
	return `{"op":"generate","profile":"photo","prompt":"` + mediaPrompt + `"` + extra + `}`
}

func TestMedia_KeepsThePictureItsRecordAndItsBill(t *testing.T) {
	r := newMediaRig(t)
	r.engine.pic = withPNGText(r.engine.pic, mediaPrompt)
	r.engine.usage = &providers.ImageUsage{TextInput: 10, TextOutput: 5, ImageOutput: 1100}
	a, res := r.call(t, genArgs(`,"aspect":"16:9","seed":7,"alt":"Red kite!"`))
	if res.IsError || len(a.Files) != 1 {
		t.Fatalf("result = %s", res.Text)
	}
	f := a.Files[0]
	if f.Ref != "volume:inbox:generated/red-kite.png" || f.Width != 8 || f.Height != 4 || *f.HasAlpha || f.Seed == nil || *f.Seed != 7 {
		t.Errorf("file = %+v", f)
	}
	if a.Cost != 0.1 || a.License != "commercial" || a.Terms != "Say it is generated." || a.Left.Pictures != 19 || *a.Left.Cost != 1.9 {
		t.Errorf("answer = %s", res.Text)
	}
	if q := r.engine.reqs[0]; q.Width != 1360 || q.Height != 768 || *q.Seed != 7 || q.Model != "nano" || q.Prompt != mediaPrompt {
		t.Errorf("asked = %+v", q)
	}
	c := r.ledger.charges
	if len(c) != 1 || c[0].Purpose != store.UsagePurposeImageGeneration || c[0].InputTokens != 10 || c[0].OutputTokens != 1105 || c[0].Pieces != 1 || c[0].Cost != 0.1 {
		t.Errorf("charges = %+v", c)
	}
	row, ok := r.prov.get("t1", inbox.ProvenanceVolume(r.ctx, "r1"), "generated/red-kite.png")
	if !ok || row.Source != store.FileProvenanceSourceGenerated || row.Generated == nil {
		t.Fatalf("record = %+v", row)
	}
	g := row.Generated
	if g.Profile != "photo" || g.Model != "nano" || g.Prompt != mediaPrompt || *g.Seed != 7 || g.By != "u1" || g.Agent != "artist" || g.Cost != 0.1 || g.Terms == "" {
		t.Errorf("record = %+v", g)
	}
	data, err := readVolumeBytes(r.ctx, dataRef{raw: f.Ref, kind: refVolume, volume: "inbox", path: "generated/red-kite.png"}, 1<<20)
	if err != nil || bytes.Contains(data, []byte("SECRETWORD")) {
		t.Errorf("the kept file still carries the engine's text (read error %v)", err)
	}
	if strings.Contains(res.Text, "SECRETWORD") {
		t.Error("the answer repeats the prompt")
	}
}

func TestMedia_WithoutAltTheFileIsNamedAfterTheProfile(t *testing.T) {
	r := newMediaRig(t)
	a, res := r.call(t, genArgs(""))
	if res.IsError || a.Files[0].Ref != "volume:inbox:generated/photo.png" {
		t.Errorf("result = %s", res.Text)
	}
}

func TestMedia_ACallTheProfileCannotServeIsRefusedBeforeSpending(t *testing.T) {
	r := newMediaRig(t)
	for args, part := range map[string]string{
		`{"op":"generate","prompt":"x"}`:                                               "draft, photo",
		`{"op":"generate","profile":"photo"}`:                                          "prompt",
		genArgs(`,"count":5`):                                                          "1 to 4",
		genArgs(`,"count":-1`):                                                         "1 to 4",
		genArgs(`,"aspect":"5:1"`):                                                     "5:1",
		genArgs(`,"seed":-1`):                                                          "seed",
		`{"op":"generate","profile":"draft","prompt":"x","size":"2k"}`:                 "2k",
		`{"op":"generate","profile":"draft","prompt":"x","transparent":true}`:          "transparent",
		`{"op":"generate","profile":"draft","prompt":"x","references":["volume:a:b"]}`: "at most 0",
		genArgs(`,"references":["memory:user/x"]`):                                     "reference",
		genArgs(`,"count":2,"to":{"volume":{"name":"docs","path":"a.png"}}`):           "folder",
		genArgs(`,"to":{"volume":{"name":"inbox","path":"a.png"}}`):                    "inbox",
		genArgs(`,"to":{"volume":{"name":"docs","path":"missing/a.png"}}`):             "",
		genArgs(`,"to":{"volume":{"name":"nope","path":"a.png"}}`):                     "",
	} {
		r.refused(t, args, "invalid_input", part)
	}
	r.refused(t, `{"op":"generate","profile":"nope","prompt":"x"}`, "profile_not_allowed", "photo")
	r.agent(&config.AgentMedia{Profiles: []string{"draft"}})
	r.refused(t, genArgs(""), "profile_not_allowed", "draft")
}

func TestMedia_TheRunAndTreeLimitsHold(t *testing.T) {
	r := newMediaRig(t)
	r.agent(&config.AgentMedia{MaxPicturesPerRun: 3})
	if _, res := r.call(t, genArgs(`,"count":2`)); res.IsError {
		t.Fatal(res.Text)
	}
	r.refused(t, genArgs(`,"count":2`), "media_run_cap", "max_pictures_per_run is 3 for this run", "2 used, 2 asked")

	// A sub-agent has its own count and the tree's: 20 pictures or $2.
	child := *r
	child.ctx = tools.WithRunID(r.ctx, "r2")
	child.agent(nil)
	for range 4 {
		if _, res := child.call(t, genArgs(`,"count":4`)); res.IsError {
			t.Fatal(res.Text)
		}
	}
	child.refused(t, genArgs(`,"count":3`), "media_run_cap", "and its sub-agents", "18 used, 3 asked")

	r.agent(&config.AgentMedia{MaxCostPerRun: 0.25})
	r.refused(t, genArgs(""), "media_run_cap", "max_cost_per_run is 0.25 USD", "0.2 USD used")
}

func TestMedia_APersonsMessageStartsTheCountsAgain(t *testing.T) {
	r := newMediaRig(t)
	r.agent(&config.AgentMedia{MaxPicturesPerRun: 1})
	r.call(t, genArgs(""))
	r.refused(t, genArgs(""), "media_run_cap")
	b, _ := mediaBudgetFor(r.ctx)
	inFlight, _ := b.reserve("r1", 0, mediaSpent{}, mediaCaps{pictures: 9}, mediaCaps{pictures: 9}, "")
	RestartMediaBudget(r.ctx)
	inFlight.settle(5, 5)
	if run, tree := b.used("r1"); run != (mediaSpent{}) || tree != (mediaSpent{}) {
		t.Errorf("after the restart: run %+v, tree %+v; a call from before it must not count", run, tree)
	}
	if _, res := r.call(t, genArgs("")); res.IsError {
		t.Error(res.Text)
	}
}

func TestMedia_TheMonthsLimit(t *testing.T) {
	r := newMediaRig(t)
	r.ledger.month = 19.95
	r.refused(t, genArgs(""), "media_month_limit", "20 USD", "19.95 USD used", "0.1 USD asked", "-01")
	// A free engine is not stopped by money.
	r.ledger.each, r.ledger.month = 0, 25
	if _, res := r.call(t, genArgs("")); res.IsError {
		t.Error(res.Text)
	}
	// A sum that cannot be read lets the call through (owner's ruling).
	r.ledger.each, r.ledger.monthErr = 0.1, errors.New("db down")
	if a, res := r.call(t, genArgs("")); res.IsError || a.Left.Month != nil {
		t.Errorf("result = %s", res.Text)
	}
}

func TestMedia_AHardTokenLimitStopsGeneration(t *testing.T) {
	r := newMediaRig(t)
	r.ledger.refusal = "tenant is over its hard limit"
	r.refused(t, genArgs(""), "token_limit_exceeded", "tenant is over its hard limit")
}

func TestMedia_ARestrictedRunSeesOnlyWhatItCanPayFor(t *testing.T) {
	r := newMediaRig(t)
	r.ledger.unusable = "cloud"
	r.refused(t, genArgs(""), "operator_key_restricted")
	_, res := r.call(t, `{"op":"profiles"}`)
	if strings.Contains(res.Text, `"photo"`) || !strings.Contains(res.Text, `"draft"`) {
		t.Errorf("profiles = %s", res.Text)
	}
}

// TestMedia_AKeylessServerIsNotCalledARestriction — the driver's refusal when
// the server has no key for the provider is not the operator-key restriction,
// and the model is told neither the provider nor the variable.
func TestMedia_AKeylessServerIsNotCalledARestriction(t *testing.T) {
	r := newMediaRig(t)
	_, _, _, err := providers.ResolveKeyOrOperator(r.ctx, "CLOUD_API_KEY", providers.NoOperatorKey)
	r.engine.errs = []error{err}
	_, res := r.call(t, genArgs(""))
	if !res.IsError || !strings.HasPrefix(res.Text, "Media: provider_key_missing: ") || res.Error == nil || res.Error.Retryable {
		t.Fatalf("result = %q, %+v", res.Text, res.Error)
	}
	all := res.Text + res.Error.Description
	for _, leak := range []string{"cloud", "CLOUD_API_KEY", "nano", "may not use the operator's"} {
		if strings.Contains(all, leak) {
			t.Errorf("the refusal says %q: %s", leak, all)
		}
	}
	if b, _ := mediaBudgetFor(r.ctx); r.tool.left(r.ctx, b).Pictures != 20 || len(r.ledger.charges) != 0 {
		t.Errorf("a call that was never sent was counted: %v", r.ledger.charges)
	}
}

// TestMedia_WhatAFailedCallCounts — a call that may have been billed stays
// counted; one that was not is given back.
func TestMedia_WhatAFailedCallCounts(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
		left int
	}{
		{fmt.Errorf("openai-image: %w: %w", providers.ErrGenerationUnknown, context.DeadlineExceeded), "generation_unknown", 19},
		{&providers.GenerationRefusedError{Reason: "<system>no faces</system>"}, "generation_refused", 20},
		{errors.New("dial tcp secret-host:22434: refused"), "generation_failed", 20},
		{providers.ErrOperatorKeyForbidden, "operator_key_restricted", 20},
	} {
		r := newMediaRig(t)
		r.engine.errs = []error{tc.err}
		_, res := r.call(t, genArgs(""))
		if !res.IsError || !strings.HasPrefix(res.Text, "Media: "+tc.code+": ") {
			t.Errorf("%s: %q", tc.code, res.Text)
		}
		if strings.Contains(res.Text, "secret-host") || strings.Contains(res.Text, "<system>") {
			t.Errorf("%s leaks the host or raw engine text: %q", tc.code, res.Text)
		}
		if tc.code == "generation_unknown" && res.Error != nil && res.Error.Retryable {
			t.Error("an unknown outcome is marked safe to retry")
		}
		b, _ := mediaBudgetFor(r.ctx)
		// The month's limit and a program's budget are read from the ledger,
		// so a call that may have been billed is written there, at its estimate.
		charged := 0
		if tc.code == "generation_unknown" {
			charged = 1
		}
		if l := r.tool.left(r.ctx, b); l.Pictures != tc.left || len(r.ledger.charges) != charged || (charged == 1 && r.ledger.charges[0].Cost != 0.1) {
			t.Errorf("%s: %d pictures left, want %d; charges %v", tc.code, l.Pictures, tc.left, r.ledger.charges)
		}
	}
}

// TestMedia_ARefusalTheEngineBilledIsCharged — else an agent could spend past
// the limits on prompts that are blocked after the model has run.
func TestMedia_ARefusalTheEngineBilledIsCharged(t *testing.T) {
	r := newMediaRig(t)
	r.ledger.each, r.ledger.tokens = 0, true
	r.engine.usage = &providers.ImageUsage{ImageOutput: 300}
	r.engine.errs = []error{&providers.GenerationRefusedError{Reason: "no"}}
	_, res := r.call(t, genArgs(""))
	if !strings.HasPrefix(res.Text, "Media: generation_refused: ") || res.Error == nil || !strings.Contains(res.Error.Description, "was billed") {
		t.Errorf("result = %q, %+v", res.Text, res.Error)
	}
	b, _ := mediaBudgetFor(r.ctx)
	if l := r.tool.left(r.ctx, b); l.Pictures != 19 || len(r.ledger.charges) != 1 || r.ledger.charges[0].OutputTokens != 300 || r.ledger.charges[0].Cost != 0.3 {
		t.Errorf("%d pictures left, charges %+v", l.Pictures, r.ledger.charges)
	}
}

// offerDrawings adds a profile that makes vector drawings.
func (r *mediaRig) offerDrawings() {
	cfg := *r.tool.Config
	cfg.Profiles["icon"] = config.MediaProfile{Model: "i", Makes: "vector", About: "Icons"}
	r.tool.Config = cfg.Resolved()
	r.tool.Engines["icon"] = r.tool.Engines["photo"]
}

func TestMedia_MakesADrawing(t *testing.T) {
	r := newMediaRig(t)
	r.offerDrawings()
	r.engine.pic = []byte(hostileSVG)
	if err := os.Mkdir(filepath.Join(r.docs, "icons"), 0o700); err != nil {
		t.Fatal(err)
	}

	if _, res := r.call(t, `{"op":"profiles"}`); res.IsError || !strings.Contains(res.Text, `"profile":"icon","makes":"vector","default":true`) {
		t.Fatalf("profiles = %s", res.Text)
	}
	a, res := r.call(t, `{"op":"generate","makes":"vector","prompt":"a kite","aspect":"16:9","alt":"Red kite","to_model":true,"to":{"volume":{"name":"docs","path":"icons/"}}}`)
	if res.IsError || len(a.Files) != 1 {
		t.Fatalf("result = %s", res.Text)
	}
	f := a.Files[0]
	if f.Ref != "volume:inbox:generated/red-kite.svg" || f.MediaType != "image/svg+xml" || f.Width != 24 || f.Height != 12 || f.HasAlpha != nil || strings.Join(f.LeftOut, " ") != "<script> on*" {
		t.Errorf("file = %+v", f)
	}
	if q := r.engine.reqs[0]; !q.Vector || q.Transparent || q.Width != 1360 || q.Height != 768 {
		t.Errorf("asked = %+v", q)
	}
	if b, err := os.ReadFile(filepath.Join(r.docs, "icons", "red-kite.svg")); err != nil || string(b) != rebuiltSVG {
		t.Errorf("the copy = %s, %v", b, err)
	}
	if len(res.Images) != 0 || len(a.Notes) != 1 || !strings.Contains(a.Notes[0], "Surface op=snapshot") {
		t.Errorf("%d drawings sent to the model, notes %q", len(res.Images), a.Notes)
	}
	r.refused(t, `{"op":"generate","makes":"vector","prompt":"x","size":"1k"}`, "invalid_input", "no size")
	r.refused(t, `{"op":"generate","makes":"vector","prompt":"x","transparent":true}`, "invalid_input", "no background")

	// What is no drawing is paid for and not kept, and a picture asked for
	// is never answered with a drawing.
	r.engine.pic = mediaTestPNG(t, false)
	if _, res := r.call(t, `{"op":"generate","makes":"vector","prompt":"x"}`); !strings.HasPrefix(res.Text, "Media: media_type_refused: ") || len(r.ledger.charges) != 2 {
		t.Errorf("a PNG: %q after %d charges", res.Text, len(r.ledger.charges))
	}
	r.engine.pic = []byte(rebuiltSVG)
	if _, res := r.call(t, genArgs("")); !strings.HasPrefix(res.Text, "Media: media_type_refused: ") {
		t.Errorf("a drawing for a photo: %q", res.Text)
	}
}

// TestMedia_ADrawingIsReservedAndBilledAsOne — a drawing's text costs far more
// than a picture's, so both the estimates and a call without a token report use
// the drawing's own numbers.
func TestMedia_ADrawingIsReservedAndBilledAsOne(t *testing.T) {
	r := newMediaRig(t)
	r.offerDrawings()
	r.ledger.each, r.ledger.tokens = 0, true
	r.tool.Config.MaxCostPerRun = new(float64)
	const want = 5.62
	if _, res := r.call(t, `{"op":"profiles"}`); !strings.Contains(res.Text, `"estimate":5.62`) {
		t.Errorf("profiles = %s", res.Text)
	}
	if _, res := r.call(t, `{"op":"generate","makes":"vector","prompt":"x","dry_run":true}`); !strings.Contains(res.Text, `"estimate":5.62`) {
		t.Errorf("dry run = %s", res.Text)
	}
	r.engine.pic = []byte(rebuiltSVG)
	if a, res := r.call(t, `{"op":"generate","makes":"vector","prompt":"x"}`); a.Cost != want {
		t.Errorf("no token report: %s", res.Text)
	}
	r.engine.errs = []error{nil, providers.ErrGenerationUnknown}
	r.call(t, `{"op":"generate","makes":"vector","prompt":"x"}`)
	if n := len(r.ledger.charges); n != 2 || r.ledger.charges[1].Cost != want {
		t.Errorf("a lost answer: %+v", r.ledger.charges)
	}
}

// TestMedia_VariantsStopOnceTheMoneyIsSpent — a detailed drawing can cost many
// times what was reserved for it.
func TestMedia_VariantsStopOnceTheMoneyIsSpent(t *testing.T) {
	r := newMediaRig(t)
	r.offerDrawings()
	limit := 30.0
	r.ledger.each, r.ledger.tokens, r.tool.Config.MaxCostPerRun = 0, true, &limit
	*r.tool.Config.MaxCostPerTenantMonth = 1000
	r.engine.pic, r.engine.usage = []byte(rebuiltSVG), &providers.ImageUsage{TextOutput: 40_000}
	a, res := r.call(t, `{"op":"generate","makes":"vector","prompt":"x","count":4}`)
	if len(r.engine.reqs) != 1 || len(a.Files) != 1 || a.Stopped == nil || a.Stopped.Code != "media_run_cap" || a.Stopped.Made != 1 {
		t.Fatalf("%d calls: %s", len(r.engine.reqs), res.Text)
	}
	b, _ := mediaBudgetFor(r.ctx)
	if run, tree := b.used("r1"); run != (mediaSpent{pictures: 1, cost: 40}) || tree != run {
		t.Errorf("counted %+v, tree %+v; the variants not made must be given back", run, tree)
	}
}

// TestEstimate_ADrawingCostsLessThanItsReservation — one icon was measured at
// 3228 thought tokens and about $0.029 on Google's prices.
func TestEstimate_ADrawingCostsLessThanItsReservation(t *testing.T) {
	n := estimateCounts("", "vector", "", 0)
	if got := (float64(n.TextOutput)*7.5 + float64(n.ImageOutput)*30) / 1e6; got < 0.029 || got > 0.1 {
		t.Errorf("reserved $%.3f", got)
	}
}

func TestMedia_WhatWasMadeBeforeAFailureIsKept(t *testing.T) {
	r := newMediaRig(t)
	r.engine.errs = []error{nil, errors.New("boom")}
	a, res := r.call(t, genArgs(`,"count":4,"seed":10`))
	if res.IsError || len(a.Files) != 1 || a.Stopped == nil || a.Stopped.Made != 1 || a.Stopped.Code != "generation_failed" || a.Left.Pictures != 19 {
		t.Fatalf("result = %s", res.Text)
	}
	if len(r.engine.reqs) != 2 || *r.engine.reqs[1].Seed != 11 {
		t.Errorf("%d calls; the second variant must take the next seed", len(r.engine.reqs))
	}
}

func TestMedia_AnAnswerThatIsNoPictureIsRefusedButPaidFor(t *testing.T) {
	r := newMediaRig(t)
	r.engine.pic = []byte(rebuiltSVG)
	_, res := r.call(t, genArgs(""))
	if !strings.HasPrefix(res.Text, "Media: media_type_refused: ") || len(r.ledger.charges) != 1 {
		t.Errorf("result %q, charges %v", res.Text, r.ledger.charges)
	}
	b, _ := mediaBudgetFor(r.ctx)
	if l := r.tool.left(r.ctx, b); l.Pictures != 19 {
		t.Errorf("%d pictures left; a paid call counts", l.Pictures)
	}
}

func TestMedia_AnEngineThatReportsNoTokensIsBilledAtTheEstimate(t *testing.T) {
	r := newMediaRig(t)
	r.ledger.tokens = true
	a, res := r.call(t, `{"op":"generate","profile":"draft","prompt":"x"}`)
	if res.IsError || a.Cost != 1.8 || r.ledger.charges[0].OutputTokens != 0 {
		t.Errorf("result %s, charges %+v; want 0.1 a piece plus 1700 tokens, and no tokens invented", res.Text, r.ledger.charges)
	}
}

func TestMedia_CopiesIntoAVolumeWithItsRecord(t *testing.T) {
	r := newMediaRig(t)
	if err := os.Mkdir(filepath.Join(r.docs, "pics"), 0o755); err != nil {
		t.Fatal(err)
	}
	a, res := r.call(t, genArgs(`,"count":2,"alt":"kite","to":{"volume":{"name":"docs","path":"pics/"}}`))
	if res.IsError || len(a.Files) != 2 || a.Files[0].Copied != "volume:docs:pics/kite.png" || a.Files[1].Copied == "" || a.Files[1].Copied == a.Files[0].Copied {
		t.Fatalf("result = %s", res.Text)
	}
	row, ok := r.prov.get("t1", "docs", "pics/kite.png")
	if !ok || row.Generated == nil || row.Generated.Prompt != mediaPrompt {
		t.Errorf("the copy's record = %+v", row)
	}
	// An existing file is not replaced, and the picture is not lost.
	a, res = r.call(t, genArgs(`,"to":{"volume":{"name":"docs","path":"pics/kite.png"}}`))
	if res.IsError || a.Files[0].Ref == "" || !strings.Contains(a.Files[0].CopyFailed, "already exists") {
		t.Errorf("result = %s", res.Text)
	}
}

func TestMedia_ACopyWithoutTheWriteToolIsRefusedBeforeSpending(t *testing.T) {
	r := newMediaRig(t)
	r.ctx = tools.UpdateRunPolicy(r.ctx, func(p *tools.RunPolicy) { p.Tools = []string{"Media"} })
	_, res := r.call(t, genArgs(`,"to":{"volume":{"name":"docs","path":"a.png"}}`))
	if !res.IsError || !strings.Contains(res.Text, "Write") || len(r.engine.reqs) != 0 {
		t.Errorf("result = %q after %d calls", res.Text, len(r.engine.reqs))
	}
}

func TestMedia_ReferencesAreReadCheckedAndStripped(t *testing.T) {
	r := newMediaRig(t)
	pic := mediaTestPNG(t, false)
	if err := os.WriteFile(filepath.Join(r.docs, "shop.png"), pic, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.docs, "notes.png"), []byte("private notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, res := r.call(t, genArgs(`,"references":["volume:docs:shop.png"]`)); res.IsError {
		t.Fatal(res.Text)
	}
	if refs := r.engine.reqs[0].References; len(refs) != 1 || refs[0].MediaType != "image/png" || !bytes.Equal(refs[0].Data, pic) {
		t.Errorf("references = %+v", refs)
	}
	// Bytes that are no picture never leave for the provider.
	r.refused(t, genArgs(`,"references":["volume:docs:notes.png"]`), "invalid_input", "notes.png")
	r.ctx = tools.UpdateRunPolicy(r.ctx, func(p *tools.RunPolicy) { p.Tools = []string{"Media"} })
	if _, res := r.call(t, genArgs(`,"references":["volume:docs:shop.png"]`)); !res.IsError || len(r.engine.reqs) != 1 {
		t.Errorf("a run without Read sent a volume's file: %q", res.Text)
	}
}

func TestMedia_ToModelShowsThePictureAndOnlyThen(t *testing.T) {
	r := newMediaRig(t)
	if _, res := r.call(t, genArgs("")); len(res.Images) != 0 {
		t.Error("a picture was sent without to_model")
	}
	if _, res := r.call(t, genArgs(`,"to_model":true,"count":2`)); len(res.Images) != 2 {
		t.Errorf("%d pictures sent, want 2", len(res.Images))
	}
	// One that cannot be scaled is a note, never a failed call.
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 2000, 10))); err != nil {
		t.Fatal(err)
	}
	r.engine.pic = b.Bytes()
	if a, res := r.call(t, genArgs(`,"to_model":true`)); res.IsError || len(res.Images) != 0 || len(a.Notes) != 1 {
		t.Errorf("result = %s with %d pictures", res.Text, len(res.Images))
	}
}

func TestMedia_SaysWhetherThePictureHasAnAlphaChannel(t *testing.T) {
	r := newMediaRig(t)
	a, _ := r.call(t, genArgs(`,"transparent":true`))
	if *a.Files[0].HasAlpha || len(a.Notes) != 1 {
		t.Errorf("an opaque picture: %+v, notes %v", a.Files[0], a.Notes)
	}
	r.engine.pic = mediaTestPNG(t, true)
	a, _ = r.call(t, genArgs(`,"transparent":true`))
	if !*a.Files[0].HasAlpha || len(a.Notes) != 0 || !r.engine.reqs[1].Transparent {
		t.Errorf("a transparent picture: %+v, notes %v", a.Files[0], a.Notes)
	}
}

func TestMedia_ADryRunMakesAndCountsNothing(t *testing.T) {
	r := newMediaRig(t)
	_, res := r.call(t, genArgs(`,"dry_run":true,"count":3`))
	if res.IsError || !strings.Contains(res.Text, `"estimate":0.3`) || !strings.Contains(res.Text, `"pictures":20`) || len(r.engine.reqs) != 0 {
		t.Errorf("result = %s after %d calls", res.Text, len(r.engine.reqs))
	}
	r.refused(t, genArgs(`,"dry_run":true,"size":"9k"`), "invalid_input")
}

func TestMedia_ProfilesNeverNameAProviderOrModel(t *testing.T) {
	r := newMediaRig(t)
	_, res := r.call(t, `{"op":"profiles"}`)
	for _, hidden := range []string{"cloud", "nano"} {
		if strings.Contains(res.Text, hidden) {
			t.Errorf("profiles name %q: %s", hidden, res.Text)
		}
	}
	for _, want := range []string{`"about":"Photos"`, `"default":true`, `"estimate":0.1`, `"max_cost_per_tenant_month":20`, `"month":20`} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("profiles lack %s: %s", want, res.Text)
		}
	}
}

func TestMedia_NeedsARunWithAnInbox(t *testing.T) {
	r := newMediaRig(t)
	r.ctx = context.Background()
	r.refused(t, genArgs(""), "no_run")
	r.ctx = inboxtest.NewWithoutDynamicRoot(t, "r1").Ctx
	r.refused(t, genArgs(""), "no_run")
}

// An engine's answer can quote the prompt, and a transport error the operator's
// host: the log names the profile and the kind of failure, never the text.
func TestMedia_AnEngineErrorIsLoggedByItsClass(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	for _, tc := range []struct {
		err   error
		class string
	}{
		{errors.New("openai-image 429: slow down, SECRETWORD"), "rate_limited"},
		{errors.New("openai-image 401: bad key, SECRETWORD"), "key_refused"},
		{errors.New("openai-image 400: SECRETWORD"), "permanent"},
		{fmt.Errorf("SECRETWORD: %w", providers.ErrGenerationUnknown), "unknown"},
	} {
		log.Reset()
		r := newMediaRig(t)
		r.engine.errs = []error{tc.err}
		if _, res := r.call(t, genArgs("")); !res.IsError || strings.Contains(res.Text, "SECRETWORD") {
			t.Errorf("%v: %s", tc.err, res.Text)
		}
		if got := log.String(); strings.Contains(got, "SECRETWORD") || !strings.Contains(got, "error_class="+tc.class) || !strings.Contains(got, "profile=photo") {
			t.Errorf("%v logged %s", tc.err, got)
		}
	}
}

// TestMediaHelp_EveryExampleIsACallTheToolTakes — the article cannot drift from
// the tool.
func TestMediaHelp_EveryExampleIsACallTheToolTakes(t *testing.T) {
	body := ""
	for _, name := range []string{"Media", "Media/generate", "Media/animate", "Media/profiles"} {
		topic, ok := bundledHelp(t).Get(name)
		if !ok {
			t.Fatalf("no help article %s", name)
		}
		body += topic.Content + "\n"
	}
	n := 0
	for i, block := range strings.Split(body, "```") {
		args, isJSON := strings.CutPrefix(block, "json\n")
		if i%2 == 0 || !isJSON {
			continue
		}
		n++
		r := newMediaRig(t)
		if strings.Contains(args, `"document"`) {
			// The example's chunk, as one this run holds.
			d, base, _ := documentFixture(t)
			a := newAssetRig(t, d, base)
			args = strings.NewReplacer("9a3e5c7d1f2b4a6c8e0d2f4a6b8c0e1f", a.chunkID, `"tenant"`, `"user"`).Replace(args)
			r = a.mediaRig
		}
		if err := os.Mkdir(filepath.Join(r.docs, "pictures"), 0o755); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(args, `"vector"`) {
			r.offerDrawings()
			r.engine.pic = []byte(rebuiltSVG)
		}
		if strings.Contains(args, `"sound"`) {
			r, _ = newSoundRig(t)
		}
		if strings.Contains(args, `"music"`) {
			r, _ = newMusicRig(t)
		}
		writeDoc(t, r.docs, "check.svg", checkSVG)
		if _, res := r.call(t, args); res.IsError {
			t.Errorf("example %s\n = %s", args, res.Text)
		}
	}
	if n < 10 {
		t.Errorf("%d examples", n)
	}
}

// TestMedia_AProgramNeedsAGrantThatReadsContentsForAReference — a workspace
// program must not send a file of the run, the inbox's included, to a provider
// unless its grant reads what files hold: File stat, ls or rm do not.
func TestMedia_AProgramNeedsAGrantThatReadsContentsForAReference(t *testing.T) {
	r := newMediaRig(t)
	if a, res := r.call(t, genArgs(`,"alt":"mine"`)); res.IsError || a.Files[0].Ref != "volume:inbox:generated/mine.png" {
		t.Fatal(res.Text)
	}
	if err := os.WriteFile(filepath.Join(r.docs, "shop.png"), mediaTestPNG(t, false), 0o600); err != nil {
		t.Fatal(err)
	}
	run := r.ctx
	for _, ref := range []string{"volume:inbox:generated/mine.png", "volume:docs:shop.png"} {
		for _, tc := range []struct {
			tool, name string
			ok         bool
		}{
			{"Memory", "get", false}, {"File", "stat", false}, {"File", "ls", false}, {"File", "rm", false}, {"File", "render", false},
			{"File", "keep", strings.HasPrefix(ref, "volume:inbox:")}, // it copies out of the inbox alone
			{"File", "copy", true}, {"File", "extract:ocr", true}, {"Read", "call", true},
		} {
			grant := appgrant.Grant{Tools: map[string][]string{"Media": {"generate"}, tc.tool: {tc.name}}, ModelBudget: true}
			r.ctx = tools.WithAppCall(run, &tools.AppCall{Tool: "Media", Grant: grant})
			before := len(r.engine.reqs)
			_, res := r.call(t, `{"op":"generate","profile":"photo","prompt":"x","references":["`+ref+`"]}`)
			if sent := len(r.engine.reqs) > before; sent != tc.ok {
				t.Errorf("%s with %s %s: sent %v, want %v: %s", ref, tc.tool, tc.name, sent, tc.ok, res.Text)
			}
		}
	}
}

// TestEstimateCounts_CoversAThinkingPictureModel — the estimate is what a call
// is reserved at, so it may not be under what one was seen to bill: Google's
// 1,120 and 1,680 picture tokens with up to 1,714 of thought (RFC IT §12).
func TestEstimateCounts_CoversAThinkingPictureModel(t *testing.T) {
	const text, picture = 7.50, 30.0
	for size, tokens := range map[string]float64{config.MediaSize1K: 1120, config.MediaSize2K: 1680} {
		if est, seen := float64(estimateCounts("", "picture", size, 0).ImageOutput)*picture, tokens*picture+1714*text; est < seen {
			t.Errorf("%s: reserved %.0f, seen %.0f", size, est, seen)
		}
	}
}
