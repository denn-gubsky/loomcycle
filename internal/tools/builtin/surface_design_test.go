package builtin

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HM Amendment 4: the Surface tool's side of design systems and themes.

// storedDesign is the design the surface's exposure holds; nil when none.
func (f *fluidFixture) storedDesign(t *testing.T, ctx context.Context, ws string) *fluid.DesignState {
	t.Helper()
	_, e := f.storedTree(t, ctx, ws)
	if e.FluidDesign == nil {
		return nil
	}
	d, err := fluid.ParseDesignState([]byte(*e.FluidDesign))
	if err != nil {
		t.Fatal(err)
	}
	return &d
}

// op=designs lists the built-ins and their themes with no workspace and no
// surface, and returns one system whole by name.
func TestSurface_DesignsListsTheBuiltinsWithNoWorkspace(t *testing.T) {
	f := newFluidFixture(t)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	out := f.surfaceOK(t, ctx, `{"op":"designs"}`)
	list, _ := out["designs"].([]any)
	if len(list) != 6 {
		t.Fatalf("designs = %v", out)
	}
	paper, _ := list[4].(map[string]any)
	if paper["name"] != "paper" || paper["default_theme"] != "auto" || len(paper["themes"].([]any)) != 3 {
		t.Errorf("paper = %v", paper)
	}
	one := f.surfaceOK(t, ctx, `{"op":"designs","name":"clear","workspace":"ignored"}`)
	d, _ := one["design"].(map[string]any)
	if d["name"] != "clear" || d["type"].(map[string]any)["body"] != "readable" {
		t.Errorf("designs clear = %v", one)
	}
	if res := f.surfaceCall(t, ctx, `{"op":"designs","name":"neon"}`); refusalClass(res) != fluid.DesignCodeUnknownSystem {
		t.Errorf("an unknown system: %s", res.Text)
	}
	if res := f.surfaceCall(t, ctx, `{"op":"designs","theme":"dark"}`); refusalClass(res) != "invalid_argument" {
		t.Errorf("designs with theme: %s", res.Text)
	}
	// Still the surface grant's: an agent without it lists nothing.
	plain := f.runCtx(t, "bob", "", tools.WorkspacePolicyValue{Read: true, Open: true})
	if res := f.surfaceCall(t, plain, `{"op":"designs"}`); refusalClass(res) != "not_granted" {
		t.Errorf("designs without the grant: %s", res.Text)
	}
}

// open with a design stores it at revision 1; a render without one keeps
// it; a render with one replaces it one revision up; the tree's and the
// data's revisions move only with their own writes.
func TestSurface_OpenAndRenderSetTheDesign(t *testing.T) {
	f := newFluidFixture(t)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	out := f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"data":{"a":1},"design":{"system":"paper","theme":"sepia"}}`)
	if out["design_rev"] != float64(1) || out["theme"] != "sepia" || out["rev"] != float64(1) || out["data_rev"] != float64(1) {
		t.Fatalf("open answered %v", out)
	}
	if d := f.storedDesign(t, ctx, "game"); d == nil || d.System != "paper" || d.Theme != "sepia" || d.Rev != 1 || d.SetBy != fluid.SetByAgent {
		t.Fatalf("stored design = %+v", d)
	}
	f.surfaceOK(t, ctx, `{"op":"render","workspace":"game","tree":`+statTree+`}`)
	if d := f.storedDesign(t, ctx, "game"); d == nil || d.Rev != 1 || d.Theme != "sepia" {
		t.Fatalf("a render without a design changed it: %+v", d)
	}
	out = f.surfaceOK(t, ctx, `{"op":"render","workspace":"game","tree":`+statTree+`,"design":{"system":"slate","overrides":{"density":"spacious"}}}`)
	if out["design_rev"] != float64(2) || out["theme"] != "auto" || out["rev"] != float64(3) {
		t.Fatalf("render with a design answered %v", out)
	}
	d := f.storedDesign(t, ctx, "game")
	if d == nil || d.System != "slate" || d.Resolved.Attrs["density"] != "spacious" {
		t.Fatalf("stored design = %+v", d)
	}
	if got := f.storedData(t, ctx, "game"); got.Rev != 1 {
		t.Errorf("design writes moved the data to rev %d", got.Rev)
	}
	// A design that cannot be drawn refuses the render before the tree is
	// written.
	res := f.surfaceCall(t, ctx, `{"op":"render","workspace":"game","tree":`+statTree+`,"design":{"system":"slate","overrides":{"themes":{"light":{"fg":"#eeeeee"}}}}}`)
	if refusalClass(res) != fluid.DesignCodeLowContrast {
		t.Fatalf("an unreadable design: %s", res.Text)
	}
	if tr, _ := f.storedTree(t, ctx, "game"); tr.Rev != 3 {
		t.Errorf("a render refused for its design moved the tree to rev %d", tr.Rev)
	}
}

// op=design replaces the design whole and op=theme switches only the
// theme, each one revision up, with base_design_rev honoured; neither moves
// the tree. A theme the design lacks, and a switch with no design, are
// refused by name.
func TestSurface_DesignAndThemeOpsChangeTheLookWithoutATree(t *testing.T) {
	f := newFluidFixture(t)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`}`)

	if res := f.surfaceCall(t, ctx, `{"op":"theme","workspace":"game","theme":"dark"}`); refusalClass(res) != "no_design" {
		t.Fatalf("a theme with no design: %s", res.Text)
	}
	out := f.surfaceOK(t, ctx, `{"op":"design","workspace":"game","design":{"system":"bloom"}}`)
	if out["design_rev"] != float64(1) || out["theme"] != "auto" {
		t.Fatalf("design answered %v", out)
	}
	out = f.surfaceOK(t, ctx, `{"op":"theme","workspace":"game","theme":"night","base_design_rev":1}`)
	if out["design_rev"] != float64(2) || out["theme"] != "night" || out["system"] != "bloom" {
		t.Fatalf("theme answered %v", out)
	}
	for input, class := range map[string]string{
		`{"op":"theme","workspace":"game","theme":"sepia"}`:                                  fluid.DesignCodeUnknownTheme,
		`{"op":"theme","workspace":"game","theme":"auto","base_design_rev":1}`:               fluid.DesignCodeStaleRev,
		`{"op":"design","workspace":"game","design":{"system":"neon"}}`:                      fluid.DesignCodeUnknownSystem,
		`{"op":"design","workspace":"game","design":{"system":"bloom","colour":"red"}}`:      fluid.DesignCodeInvalid,
		`{"op":"design","workspace":"game","design":{"system":"bloom"},"base_design_rev":0}`: fluid.DesignCodeStaleRev,
		`{"op":"design","workspace":"game"}`:                                                 "invalid_argument",
		`{"op":"theme","workspace":"game"}`:                                                  "invalid_argument",
		`{"op":"theme","workspace":"game","theme":"dark","tree":{}}`:                         "invalid_argument",
	} {
		if res := f.surfaceCall(t, ctx, input); refusalClass(res) != class {
			t.Errorf("%s: %s, want %s", input, res.Text, class)
		}
	}
	if d := f.storedDesign(t, ctx, "game"); d == nil || d.Rev != 2 || d.Theme != "night" {
		t.Errorf("refusals changed the design: %+v", d)
	}
	out = f.surfaceOK(t, ctx, `{"op":"design","workspace":"game","design":{"system":"clear","theme":"contrast-dark"},"base_design_rev":2}`)
	if out["design_rev"] != float64(3) || out["theme"] != "contrast-dark" {
		t.Fatalf("a second design answered %v", out)
	}
	if tr, _ := f.storedTree(t, ctx, "game"); tr.Rev != 1 {
		t.Errorf("design and theme moved the tree to rev %d", tr.Rev)
	}
}

// state reports the design: what is set, who set it, and the theme drawn
// for the person's colour scheme as the page last reported it.
func TestSurface_StateReportsTheDesignAndTheThemeDrawn(t *testing.T) {
	f := newFluidFixture(t)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`}`)
	if out := f.surfaceOK(t, ctx, `{"op":"state","workspace":"game"}`); out["design"] != nil {
		t.Fatalf("a surface with no design reports %v", out["design"])
	}
	f.surfaceOK(t, ctx, `{"op":"design","workspace":"game","design":{"system":"slate","blend_host":true}}`)
	design := func() map[string]any {
		out := f.surfaceOK(t, ctx, `{"op":"state","workspace":"game"}`)
		d, _ := out["design"].(map[string]any)
		return d
	}
	d := design()
	if d["system"] != "slate" || d["theme"] != "auto" || d["theme_resolved"] != "light" || d["scheme"] != "light" || d["set_by"] != "agent" || d["blend_host"] != true || d["rev"] != float64(1) {
		t.Fatalf("design before the page reported = %v", d)
	}
	row := f.row(t, ctx, "game")
	if a := f.link.PublishPerson(context.Background(), row, "state", []byte(`{"fluid":1,"rev":1,"local":{},"host":{"color_scheme":"dark"}}`), "alice"); a.Status != http.StatusAccepted {
		t.Fatalf("the page's state: %d %s", a.Status, a.Body)
	}
	if d := design(); d["theme_resolved"] != "dark" || d["scheme"] != "dark" {
		t.Fatalf("design for a dark client = %v", d)
	}
	f.surfaceOK(t, ctx, `{"op":"theme","workspace":"game","theme":"midnight"}`)
	if d := design(); d["theme"] != "midnight" || d["theme_resolved"] != "midnight" {
		t.Fatalf("design after a switch = %v", d)
	}
	themes, _ := design()["themes"].([]any)
	if b, _ := json.Marshal(themes); string(b) != `["light","dark","midnight"]` {
		t.Errorf("themes = %s", b)
	}
}

// Under auto the page says which theme it draws (it alone reads the
// browser's prefers-contrast), and under blend_host which of the client's
// pairs it would not draw: state reports both, and ignores a drawn theme
// the design has not got or that contradicts the theme set.
func TestSurface_StateTakesTheThemeThePageDraws(t *testing.T) {
	f := newFluidFixture(t)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"design":{"system":"clear","blend_host":true}}`)
	row := f.row(t, ctx, "game")
	page := func(host string) map[string]any {
		t.Helper()
		if a := f.link.PublishPerson(context.Background(), row, "state", []byte(`{"fluid":1,"rev":1,"local":{},"host":`+host+`}`), "alice"); a.Status != http.StatusAccepted {
			t.Fatalf("the page's state: %d %s", a.Status, a.Body)
		}
		out := f.surfaceOK(t, ctx, `{"op":"state","workspace":"game"}`)
		d, _ := out["design"].(map[string]any)
		return d
	}
	d := page(`{"color_scheme":"light","theme":"contrast-light","blend_rejected":["accent/bg"]}`)
	if d["theme_resolved"] != "contrast-light" || d["scheme"] != "light" {
		t.Errorf("auto drawn by the page = %v", d)
	}
	if b, _ := json.Marshal(d["host_blend_rejected"]); string(b) != `["accent/bg"]` {
		t.Errorf("host_blend_rejected = %s", b)
	}
	if d := page(`{"color_scheme":"dark","theme":"sepia"}`); d["theme_resolved"] != "dark" {
		t.Errorf("a theme the design lacks was taken: %v", d)
	}
	f.surfaceOK(t, ctx, `{"op":"theme","workspace":"game","theme":"light"}`)
	if d := page(`{"color_scheme":"dark","theme":"contrast-dark"}`); d["theme_resolved"] != "light" {
		t.Errorf("a drawn theme against the theme set was taken: %v", d)
	}
}

// switchTree draws the person's theme switch over paper's themes.
const switchTree = `{"id":"s","type":"screen","children":[{"id":"look","type":"theme_switch","label":"Theme","themes":["auto","light","sepia"]}]}`

// A theme switch is held to the design the page draws (RFC HM Amendment 4,
// §A4.5): refused with no design, refused naming a theme the design lacks,
// on open, render and patch alike; and a new design must keep the themes a
// switch on the page lists. Nothing is written by a refused call.
func TestSurface_ThemeSwitchIsHeldToTheDesign(t *testing.T) {
	f := newFluidFixture(t)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	if res := f.surfaceCall(t, ctx, `{"op":"open","workspace":"game","tree":`+switchTree+`}`); refusalClass(res) != fluid.DesignCodeNoDesign {
		t.Fatalf("a switch with no design: %s", res.Text)
	}
	if res := f.surfaceCall(t, ctx, `{"op":"open","workspace":"game","tree":`+switchTree+`,"design":{"system":"slate"}}`); refusalClass(res) != fluid.DesignCodeUnknownTheme {
		t.Fatalf("a switch naming a theme slate lacks: %s", res.Text)
	}
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":`+switchTree+`,"design":{"system":"paper"}}`)
	// op=design to a system without sepia is refused, and the design stays.
	if res := f.surfaceCall(t, ctx, `{"op":"design","workspace":"game","design":{"system":"bloom"}}`); refusalClass(res) != fluid.DesignCodeUnknownTheme {
		t.Errorf("a design that drops the switch's theme: %s", res.Text)
	}
	if d := f.storedDesign(t, ctx, "game"); d == nil || d.System != "paper" || d.Rev != 1 {
		t.Errorf("a refused design was written: %+v", d)
	}
	// A patch that adds a switch naming a theme paper lacks is refused, and
	// the tree stays at its revision.
	if res := f.surfaceCall(t, ctx, `{"op":"patch","workspace":"game","base_rev":1,"ops":[{"op":"insert","parent":"s","node":{"id":"l2","type":"theme_switch","themes":["light","midnight"]}}]}`); refusalClass(res) != fluid.DesignCodeUnknownTheme {
		t.Errorf("a patch adding a switch naming a missing theme: %s", res.Text)
	}
	if tr, _ := f.storedTree(t, ctx, "game"); tr.Rev != 1 {
		t.Errorf("a refused patch moved the tree to rev %d", tr.Rev)
	}
	// A render that sets a design keeping the themes passes.
	f.surfaceOK(t, ctx, `{"op":"render","workspace":"game","tree":`+switchTree+`,"design":{"system":"paper","theme":"dark"}}`)
}
