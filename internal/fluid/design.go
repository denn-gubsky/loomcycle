package fluid

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// Design systems and themes (RFC HM Amendment 4). A design is one JSON
// object of typed tokens: type, space, shape, motion, density, per-component
// choices and named colour themes. The agent picks a built-in system and
// overrides what it likes; the core checks the result against the fixed
// schema below and resolves it into the strings the page sets as CSS custom
// properties (tokens) and data attributes (attrs). Every value is a number
// in a range, an item of a list, a font role or a parsed colour, so no text
// of the agent's reaches a stylesheet (§A4.7).

// Bounds of a design (§A4.3, §A4.10).
const (
	MaxDesignOverrideBytes = 16 << 10
	MaxResolvedDesignBytes = 32 << 10
	MaxThemes              = 8
	maxThemeLabel          = 40
	maxDesignText          = 200
)

// ThemeAuto is the theme that follows the client's colour scheme (§A4.5).
const ThemeAuto = "auto"

// Who set the design's theme.
const (
	SetByAgent  = "agent"
	SetByPerson = "person"
)

// Codes a DesignError carries; the Surface tool reports them as they are.
const (
	DesignCodeUnknownSystem = "unknown_system"
	DesignCodeUnknownTheme  = "unknown_theme"
	DesignCodeUnknownToken  = "unknown_token"
	DesignCodeOutOfRange    = "out_of_range"
	DesignCodeInvalidColor  = "invalid_color"
	DesignCodeTooLarge      = "too_large"
	DesignCodeStaleRev      = "stale_design_rev"
	DesignCodeLowContrast   = "low_contrast"
	DesignCodeInvalid       = "invalid_design"
	// DesignCodeNoDesign is a theme change, or a theme switch, on a surface
	// that has no design to switch.
	DesignCodeNoDesign = "no_design"
)

// DesignError is a refused design, with the code that names why. It wraps
// ErrInvalid, as every refusal of the package does.
type DesignError struct {
	Code string
	Msg  string
}

func (e *DesignError) Error() string { return ErrInvalid.Error() + ": " + e.Msg }
func (e *DesignError) Unwrap() error { return ErrInvalid }

func designErrorf(code, format string, a ...any) error {
	return &DesignError{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// DesignErrorCode is err's code, "" when err is no DesignError.
func DesignErrorCode(err error) string {
	var de *DesignError
	if errors.As(err, &de) {
		return de.Code
	}
	return ""
}

// The token schema (§A4.1).

type tokenKind int

const (
	tokNumber tokenKind = iota
	tokInt
	tokEnum
	tokBool
	tokFont
)

type tokenSpec struct {
	kind     tokenKind
	min, max float64
	// also is one more value allowed outside min..max (999, a pill radius).
	also float64
	enum []string
}

func tokNum(min, max float64) tokenSpec      { return tokenSpec{kind: tokNumber, min: min, max: max} }
func tokIntRange(min, max float64) tokenSpec { return tokenSpec{kind: tokInt, min: min, max: max} }
func tokEnumOf(v ...string) tokenSpec        { return tokenSpec{kind: tokEnum, enum: v} }

var fontSpec = tokenSpec{kind: tokFont}

// fontStacks are the font roles a design names and the stacks the page draws
// them with. The first family of each named role is bundled in the binary
// and declared by the shell's stylesheet (§A4.4, D21; shell/fonts); the rest
// of the stack draws what that family lacks (Cyrillic, for Fraunces and
// Atkinson Hyperlegible Next) and, in a custom component's frame, which
// loads no font, everything.
var fontStacks = map[string]string{
	"sans":         `Inter, system-ui, -apple-system, "Segoe UI", Roboto, sans-serif`,
	"serif":        `"Source Serif 4", Georgia, "Times New Roman", serif`,
	"mono":         `"JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Consolas, monospace`,
	"rounded":      `Nunito, ui-rounded, "SF Pro Rounded", system-ui, sans-serif`,
	"display":      `Fraunces, Georgia, "Times New Roman", serif`,
	"readable":     `"Atkinson Hyperlegible Next", "Atkinson Hyperlegible", Verdana, system-ui, sans-serif`,
	"system-sans":  `system-ui, -apple-system, "Segoe UI", Roboto, sans-serif`,
	"system-serif": `Georgia, "Times New Roman", serif`,
	"system-mono":  `ui-monospace, SFMono-Regular, Menlo, Consolas, monospace`,
}

// designGroups are the token groups and their tokens.
var designGroups = map[string]map[string]tokenSpec{
	"type": {
		"body": fontSpec, "heading": fontSpec, "numeric": fontSpec, "mono": fontSpec,
		"base_px": tokIntRange(12, 24), "scale": tokNum(1.1, 1.5), "line_height": tokNum(1.1, 2.0),
		"weight_body": tokIntRange(300, 800), "weight_heading": tokIntRange(300, 800),
		"heading_tracking": tokNum(-0.05, 0.1),
	},
	"space": {
		"unit_px": tokIntRange(2, 8), "gap": tokIntRange(0, 12), "pad": tokIntRange(0, 12),
		"page_pad": tokIntRange(0, 12), "max_width_px": tokIntRange(480, 1600),
	},
	"shape": {
		"radius_px":         {kind: tokNumber, min: 0, max: 32, also: 999},
		"control_radius_px": {kind: tokNumber, min: 0, max: 32, also: 999},
		"border_px":         tokNum(0, 3),
		"elevation":         tokEnumOf("none", "soft", "raised"),
	},
	"motion": {
		"duration_ms": tokIntRange(0, 800),
		"easing":      tokEnumOf("standard", "emphasized", "linear"),
	},
}

// componentSpecs are each catalog component's choices (§A4.1). The list
// grows with the catalog.
var componentSpecs = map[string]map[string]tokenSpec{
	"button":  {"variant": tokEnumOf("solid", "outline", "soft", "ghost"), "shape": tokEnumOf("rounded", "pill", "square"), "case": tokEnumOf("none", "upper")},
	"card":    {"style": tokEnumOf("flat", "outlined", "raised", "filled")},
	"input":   {"style": tokEnumOf("outlined", "filled", "underline")},
	"badge":   {"style": tokEnumOf("soft", "outline", "solid")},
	"heading": {"rule": {kind: tokBool}},
	"table":   {"style": tokEnumOf("lines", "zebra", "plain")},
	"chart":   {"line_px": tokNum(0.5, 4), "grid": tokEnumOf("none", "light", "full"), "curve": tokEnumOf("linear", "smooth")},
	"stat":    {"align": tokEnumOf("start", "center", "end")},
	"gauge":   {"track": tokEnumOf("thin", "regular", "thick")},
}

var densitySpec = tokEnumOf("compact", "comfortable", "spacious")

// themeColors are a theme's colour roles, and seriesLen its chart colours.
var themeColors = []string{"bg", "surface", "fg", "muted", "border", "accent", "accent_fg", "focus", "good", "warn", "bad", "info"}

const seriesLen = 8

var themeName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// easings are the curves motion.easing names.
var easings = map[string]string{
	"standard":   "cubic-bezier(0.2, 0, 0, 1)",
	"emphasized": "cubic-bezier(0.05, 0.7, 0.1, 1)",
	"linear":     "linear",
}

// The built-in design systems (§A4.2, D20), one JSON file each.

//go:embed designs/*.json
var designFiles embed.FS

// DesignSummary is one design system as op=designs lists it.
type DesignSummary struct {
	Name         string         `json:"name"`
	Label        string         `json:"label"`
	Description  string         `json:"description"`
	Themes       []ThemeSummary `json:"themes"`
	DefaultTheme string         `json:"default_theme"`
}

// ThemeSummary is one of a design's themes as op=designs lists it.
type ThemeSummary struct {
	Name   string `json:"name"`
	Scheme string `json:"scheme"`
	Label  string `json:"label,omitempty"`
}

type builtinSet struct {
	raw   map[string]json.RawMessage
	names []string
	err   error
}

var builtins = sync.OnceValue(func() builtinSet {
	set := builtinSet{raw: map[string]json.RawMessage{}}
	entries, err := designFiles.ReadDir("designs")
	if err != nil {
		set.err = err
		return set
	}
	for _, e := range entries {
		b, err := designFiles.ReadFile(path.Join("designs", e.Name()))
		if err != nil {
			set.err = err
			return set
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		set.raw[name] = b
		set.names = append(set.names, name)
	}
	sort.Strings(set.names)
	return set
})

// BuiltinDesignNames are the built-in systems, in name order.
func BuiltinDesignNames() []string { return append([]string(nil), builtins().names...) }

// BuiltinDesign is the built-in system name as written, for op=designs to
// return whole.
func BuiltinDesign(name string) (json.RawMessage, bool) {
	b, ok := builtins().raw[name]
	return b, ok
}

// DesignSummaries lists the built-in systems with their themes.
func DesignSummaries() ([]DesignSummary, error) {
	set := builtins()
	if set.err != nil {
		return nil, set.err
	}
	out := make([]DesignSummary, 0, len(set.names))
	for _, name := range set.names {
		r, err := ResolveDesign(DesignSelection{System: name})
		if err != nil {
			return nil, fmt.Errorf("built-in design %q: %w", name, err)
		}
		s := DesignSummary{Name: name, Label: r.Resolved.Label, Description: r.Resolved.Description, DefaultTheme: r.Resolved.DefaultTheme}
		for _, t := range r.Resolved.ThemeOrder {
			th := r.Resolved.Themes[t]
			s.Themes = append(s.Themes, ThemeSummary{Name: t, Scheme: th.Scheme, Label: th.Label})
		}
		out = append(out, s)
	}
	return out, nil
}

// DesignSelection is what the agent asks for (§A4.3).
type DesignSelection struct {
	System    string          `json:"system"`
	Overrides json.RawMessage `json:"overrides,omitempty"`
	Theme     string          `json:"theme,omitempty"`
	BlendHost bool            `json:"blend_host,omitempty"`
}

// ParseDesignSelection reads a design argument strictly: no unknown key and
// no key written twice.
func ParseDesignSelection(raw []byte) (DesignSelection, error) {
	if err := strictKeys(raw); err != nil {
		return DesignSelection{}, designErrorf(DesignCodeInvalid, "design: %s", strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var sel DesignSelection
	if err := dec.Decode(&sel); err != nil {
		return DesignSelection{}, designErrorf(DesignCodeInvalid, "design is {system, overrides?, theme?, blend_host?}: %v", err)
	}
	if sel.System == "" {
		return DesignSelection{}, designErrorf(DesignCodeUnknownSystem, "design needs a system: one of %s", strings.Join(BuiltinDesignNames(), ", "))
	}
	return sel, nil
}

// ResolvedTheme is one theme as the page draws it: its scheme, its label,
// and its colour tokens.
type ResolvedTheme struct {
	Scheme string            `json:"scheme"`
	Label  string            `json:"label,omitempty"`
	Tokens map[string]string `json:"tokens"`
}

// ResolvedDesign is a checked design as the page draws it. Tokens are set as
// --fl-<name> and Attrs as data-fl-<name> on the page's root; a theme's
// tokens are set over the design's when that theme is drawn.
type ResolvedDesign struct {
	Label        string                   `json:"label,omitempty"`
	Description  string                   `json:"description,omitempty"`
	Tokens       map[string]string        `json:"tokens"`
	Attrs        map[string]string        `json:"attrs"`
	Themes       map[string]ResolvedTheme `json:"themes"`
	ThemeOrder   []string                 `json:"theme_order"`
	DefaultTheme string                   `json:"default_theme"`
	// Fonts are the tenant faces the design's font:<name> tokens pinned
	// when it was applied (RFC HM Amendment 5 §A5.2); none for a design of
	// bundled fonts only, which then reads and writes as it did before.
	Fonts []ResolvedFontFace `json:"fonts,omitempty"`
}

// DesignState is a surface's design as stored on its exposure (§A4.10): what
// the agent asked for, the theme and who set it, and the resolved design.
type DesignState struct {
	Rev       int             `json:"rev"`
	System    string          `json:"system"`
	Overrides json.RawMessage `json:"overrides,omitempty"`
	Theme     string          `json:"theme"`
	SetBy     string          `json:"set_by"`
	BlendHost bool            `json:"blend_host,omitempty"`
	Resolved  ResolvedDesign  `json:"resolved"`
}

// DesignFrame is the design as the page draws it (RFC HM Amendment 4,
// §A4.10): the resolved tokens, the theme and who set it, and blend_host.
// What the agent wrote (its system name and overrides) stays in the store;
// the page needs only what the core resolved. The stream and a snapshot's
// bundle (RFC IE §4.2) both send it.
func DesignFrame(d DesignState) ([]byte, error) {
	return json.Marshal(struct {
		Rev       int            `json:"rev"`
		Theme     string         `json:"theme"`
		SetBy     string         `json:"set_by"`
		BlendHost bool           `json:"blend_host"`
		Resolved  ResolvedDesign `json:"resolved"`
	}{d.Rev, d.Theme, d.SetBy, d.BlendHost, d.Resolved})
}

// ParseDesignState reads a stored design.
func ParseDesignState(raw []byte) (DesignState, error) {
	var d DesignState
	if err := json.Unmarshal(raw, &d); err != nil {
		return DesignState{}, fmt.Errorf("design state: %w", err)
	}
	return d, nil
}

// ResolveDesign checks sel and resolves it at revision 1, set by the agent.
// The caller sets Rev and SetBy for a write that replaces another. A
// font:<name> in its overrides is checked by form only and drawn by its
// fallback; a surface resolves it with ResolveDesignWithFonts.
func ResolveDesign(sel DesignSelection) (DesignState, error) {
	return ResolveDesignWithFonts(sel, nil)
}

// ResolveDesignWithFonts is ResolveDesign with each font:<name> resolved
// through fonts, the surface tenant's FontDefs, and its faces pinned in the
// result (RFC HM Amendment 5 §A5.2).
func ResolveDesignWithFonts(sel DesignSelection, fonts FontLookup) (DesignState, error) {
	set := builtins()
	if set.err != nil {
		return DesignState{}, fmt.Errorf("built-in designs: %w", set.err)
	}
	base, ok := set.raw[sel.System]
	if !ok {
		return DesignState{}, designErrorf(DesignCodeUnknownSystem, "no design system %q: one of %s", sel.System, strings.Join(set.names, ", "))
	}
	return resolveOver(sel, base, fonts)
}

// resolveOver resolves sel with base as its system: a built-in, or a
// tenant's stored design (ResolveStoredDesign).
func resolveOver(sel DesignSelection, base json.RawMessage, fonts FontLookup) (DesignState, error) {
	merged, order, err := mergeDesign(base, sel.Overrides)
	if err != nil {
		return DesignState{}, err
	}
	r, err := resolve(merged, order, fonts)
	if err != nil {
		return DesignState{}, err
	}
	theme := sel.Theme
	if theme == "" {
		theme = r.DefaultTheme
	}
	if err := r.checkTheme(theme); err != nil {
		return DesignState{}, err
	}
	st := DesignState{Rev: 1, System: sel.System, Overrides: sel.Overrides, Theme: theme, SetBy: SetByAgent, BlendHost: sel.BlendHost, Resolved: r}
	if b, _ := json.Marshal(st); len(b) > MaxResolvedDesignBytes {
		return DesignState{}, designErrorf(DesignCodeTooLarge, "the resolved design is %d bytes, over %d", len(b), MaxResolvedDesignBytes)
	}
	return st, nil
}

// WithTheme is d with its theme switched to theme, one revision up.
func (d DesignState) WithTheme(theme, setBy string) (DesignState, error) {
	if err := d.Resolved.checkTheme(theme); err != nil {
		return DesignState{}, err
	}
	d.Theme, d.SetBy, d.Rev = theme, setBy, d.Rev+1
	return d, nil
}

// ThemeFor is the theme a design draws for a client whose colour scheme is
// scheme ("" unknown): the set theme, or for auto the first theme of that
// scheme, else the first theme. The page also honours prefers-contrast,
// which only it knows (§A4.5).
func (d DesignState) ThemeFor(scheme string) string {
	if d.Theme != ThemeAuto {
		return d.Theme
	}
	if scheme == "" {
		scheme = "light"
	}
	for _, t := range d.Resolved.ThemeOrder {
		if d.Resolved.Themes[t].Scheme == scheme {
			return t
		}
	}
	if len(d.Resolved.ThemeOrder) > 0 {
		return d.Resolved.ThemeOrder[0]
	}
	return ""
}

func (r ResolvedDesign) checkTheme(theme string) error {
	if theme == ThemeAuto {
		return nil
	}
	if _, ok := r.Themes[theme]; !ok {
		return designErrorf(DesignCodeUnknownTheme, "no theme %q: one of auto, %s", theme, strings.Join(r.ThemeOrder, ", "))
	}
	return nil
}

// mergeDesign lays overrides over a built-in, key by key: an object merges,
// anything else replaces (§A4.3). It returns the merged design and the
// order of its themes: the built-in's, then the ones overrides add.
func mergeDesign(base, overrides json.RawMessage) (map[string]any, []string, error) {
	var merged map[string]any
	if err := json.Unmarshal(base, &merged); err != nil {
		return nil, nil, fmt.Errorf("built-in design: %w", err)
	}
	order, err := themeKeys(base)
	if err != nil {
		return nil, nil, fmt.Errorf("built-in design: %w", err)
	}
	if len(overrides) == 0 || string(overrides) == "null" {
		return merged, order, nil
	}
	if len(overrides) > MaxDesignOverrideBytes {
		return nil, nil, designErrorf(DesignCodeTooLarge, "overrides are %d bytes, over %d", len(overrides), MaxDesignOverrideBytes)
	}
	if err := strictKeys(overrides); err != nil {
		return nil, nil, designErrorf(DesignCodeInvalid, "overrides: %s", strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	}
	var over map[string]any
	if err := json.Unmarshal(overrides, &over); err != nil || over == nil {
		return nil, nil, designErrorf(DesignCodeInvalid, "overrides must be an object of the design's groups")
	}
	for _, k := range []string{"name", "label", "description"} {
		if _, ok := over[k]; ok {
			return nil, nil, designErrorf(DesignCodeUnknownToken, "overrides change a design's tokens, not its %s", k)
		}
	}
	added, err := themeKeys(overrides)
	if err != nil {
		return nil, nil, designErrorf(DesignCodeInvalid, "overrides.themes must be an object of theme names")
	}
	baseThemes, _ := merged["themes"].(map[string]any)
	known := map[string]bool{}
	for _, t := range order {
		known[t] = true
	}
	var newThemes []string
	for _, t := range added {
		if !known[t] {
			newThemes = append(newThemes, t)
		}
	}
	// A new theme takes the roles it leaves out from the design's first
	// theme of its scheme, so an override need not restate a whole palette.
	if ot, ok := over["themes"].(map[string]any); ok {
		for _, t := range newThemes {
			nt, ok := ot[t].(map[string]any)
			if !ok {
				return nil, nil, designErrorf(DesignCodeInvalid, "theme %q must be an object", t)
			}
			scheme, _ := nt["scheme"].(string)
			if scheme != "light" && scheme != "dark" {
				return nil, nil, designErrorf(DesignCodeInvalid, "new theme %q needs a scheme, light or dark", t)
			}
			for _, bt := range order {
				src, _ := baseThemes[bt].(map[string]any)
				if src["scheme"] != scheme {
					continue
				}
				full := cloneMap(src)
				delete(full, "label")
				for k, v := range nt {
					full[k] = v
				}
				ot[t] = full
				break
			}
		}
	}
	mergeInto(merged, over)
	return merged, append(order, newThemes...), nil
}

func mergeInto(dst, src map[string]any) {
	for k, v := range src {
		sm, sok := v.(map[string]any)
		dm, dok := dst[k].(map[string]any)
		if sok && dok {
			mergeInto(dm, sm)
			continue
		}
		dst[k] = v
	}
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// themeKeys is the order of a design's theme names as written.
func themeKeys(raw json.RawMessage) ([]string, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	themes, ok := top["themes"]
	if !ok {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(themes))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("themes must be an object")
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := tok.(string)
		keys = append(keys, k)
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// resolve checks a merged design and turns it into the page's tokens, each
// font:<name> through fonts (nil: by form only, see resolveTypeFonts).
func resolve(d map[string]any, order []string, fonts FontLookup) (ResolvedDesign, error) {
	allowed := []string{"name", "label", "description", "type", "space", "shape", "motion", "density", "components", "themes", "default_theme"}
	for k := range d {
		if !contains(allowed, k) {
			return ResolvedDesign{}, designErrorf(DesignCodeUnknownToken, "a design has no %q: it has %s", k, strings.Join(allowed[1:], ", "))
		}
	}
	r := ResolvedDesign{Tokens: map[string]string{}, Attrs: map[string]string{}, Themes: map[string]ResolvedTheme{}}
	var err error
	if r.Label, err = designText(d, "label"); err != nil {
		return r, err
	}
	if r.Description, err = designText(d, "description"); err != nil {
		return r, err
	}
	vals := map[string]map[string]any{}
	for _, g := range sortedKeys(designGroups) {
		grp, ok := d[g].(map[string]any)
		if !ok {
			return r, designErrorf(DesignCodeInvalid, "%s must be an object", g)
		}
		if vals[g], err = checkGroup(g, grp, designGroups[g]); err != nil {
			return r, err
		}
	}
	dens, ok := d["density"].(string)
	if !ok || !contains(densitySpec.enum, dens) {
		return r, designErrorf(DesignCodeOutOfRange, "density must be one of %s", strings.Join(densitySpec.enum, ", "))
	}
	comps, ok := d["components"].(map[string]any)
	if !ok {
		return r, designErrorf(DesignCodeInvalid, "components must be an object")
	}
	for name, v := range comps {
		spec, ok := componentSpecs[name]
		if !ok {
			return r, designErrorf(DesignCodeUnknownToken, "no component %q: one of %s", name, strings.Join(sortedKeys(componentSpecs), ", "))
		}
		obj, ok := v.(map[string]any)
		if !ok {
			return r, designErrorf(DesignCodeInvalid, "components.%s must be an object", name)
		}
		got, err := checkGroup("components."+name, obj, spec)
		if err != nil {
			return r, err
		}
		for k, v := range got {
			attr := name + "-" + strings.ReplaceAll(k, "_", "-")
			switch x := v.(type) {
			case bool:
				r.Attrs[attr] = map[bool]string{true: "on", false: "off"}[x]
			case string:
				r.Attrs[attr] = x
			case float64:
				r.Tokens[attr] = px(x)
			}
		}
	}

	ty, sp, sh, mo := vals["type"], vals["space"], vals["shape"], vals["motion"]
	if err := resolveTypeFonts(&r, ty, fonts); err != nil {
		return r, err
	}
	base, scale := ty["base_px"].(float64), ty["scale"].(float64)
	r.Tokens["size-base"] = px(base)
	r.Tokens["size-sm"] = px(math.Max(12, base/scale))
	r.Tokens["size-h3"] = px(base * scale)
	r.Tokens["size-h2"] = px(base * scale * scale)
	r.Tokens["size-h1"] = px(base * scale * scale * scale)
	r.Tokens["line-height"] = fmtNum(ty["line_height"].(float64))
	r.Tokens["weight-body"] = fmtNum(ty["weight_body"].(float64))
	r.Tokens["weight-heading"] = fmtNum(ty["weight_heading"].(float64))
	r.Tokens["heading-tracking"] = fmtNum(ty["heading_tracking"].(float64)) + "em"
	unit := sp["unit_px"].(float64)
	r.Tokens["space-unit"] = px(unit)
	r.Tokens["gap"] = px(unit * sp["gap"].(float64))
	r.Tokens["pad"] = px(unit * sp["pad"].(float64))
	r.Tokens["page-pad"] = px(unit * sp["page_pad"].(float64))
	r.Tokens["max-width"] = px(sp["max_width_px"].(float64))
	r.Tokens["radius"] = px(sh["radius_px"].(float64))
	r.Tokens["radius-control"] = px(sh["control_radius_px"].(float64))
	r.Tokens["border-width"] = px(sh["border_px"].(float64))
	r.Attrs["elevation"] = sh["elevation"].(string)
	r.Tokens["duration"] = fmtNum(mo["duration_ms"].(float64)) + "ms"
	r.Tokens["easing"] = easings[mo["easing"].(string)]
	r.Attrs["density"] = dens

	themes, ok := d["themes"].(map[string]any)
	if !ok || len(themes) == 0 {
		return r, designErrorf(DesignCodeInvalid, "a design needs 1 to %d themes", MaxThemes)
	}
	if len(themes) > MaxThemes {
		return r, designErrorf(DesignCodeOutOfRange, "a design has %d themes, over %d", len(themes), MaxThemes)
	}
	for _, name := range order {
		if !themeName.MatchString(name) || name == ThemeAuto {
			return r, designErrorf(DesignCodeInvalid, "theme name %q: a lower-case letter, then letters, digits and -, at most 32, and not auto", name)
		}
		raw, ok := themes[name].(map[string]any)
		if !ok {
			return r, designErrorf(DesignCodeInvalid, "theme %q must be an object", name)
		}
		t, err := resolveTheme(name, raw)
		if err != nil {
			return r, err
		}
		r.Themes[name] = t
		r.ThemeOrder = append(r.ThemeOrder, name)
	}
	def, _ := d["default_theme"].(string)
	if def == "" {
		def = ThemeAuto
	}
	if err := r.checkTheme(def); err != nil {
		return r, designErrorf(DesignCodeUnknownTheme, "default_theme: %s", err.(*DesignError).Msg)
	}
	r.DefaultTheme = def
	return r, nil
}

func checkGroup(group string, got map[string]any, spec map[string]tokenSpec) (map[string]any, error) {
	for k := range got {
		if _, ok := spec[k]; !ok {
			return nil, designErrorf(DesignCodeUnknownToken, "%s has no %q: it has %s", group, k, strings.Join(sortedKeys(spec), ", "))
		}
	}
	out := map[string]any{}
	for _, k := range sortedKeys(spec) {
		v, ok := got[k]
		if !ok {
			// Only a component's choices may be left out: the shell draws
			// its own default for them. Every other group is whole once a
			// built-in is under it.
			if strings.HasPrefix(group, "components.") {
				continue
			}
			return nil, designErrorf(DesignCodeInvalid, "%s.%s is missing", group, k)
		}
		s := spec[k]
		where := group + "." + k
		switch s.kind {
		case tokNumber, tokInt:
			f, ok := v.(float64)
			if !ok || math.IsNaN(f) {
				return nil, designErrorf(DesignCodeOutOfRange, "%s must be a number from %s to %s", where, fmtNum(s.min), fmtNum(s.max))
			}
			if s.kind == tokInt && f != math.Trunc(f) {
				return nil, designErrorf(DesignCodeOutOfRange, "%s must be a whole number from %s to %s", where, fmtNum(s.min), fmtNum(s.max))
			}
			if (f < s.min || f > s.max) && !(s.also != 0 && f == s.also) {
				also := ""
				if s.also != 0 {
					also = " (or " + fmtNum(s.also) + ")"
				}
				return nil, designErrorf(DesignCodeOutOfRange, "%s is %s, outside %s to %s%s", where, fmtNum(f), fmtNum(s.min), fmtNum(s.max), also)
			}
			out[k] = f
		case tokEnum:
			str, ok := v.(string)
			if !ok || !contains(s.enum, str) {
				return nil, designErrorf(DesignCodeOutOfRange, "%s must be one of %s", where, strings.Join(s.enum, ", "))
			}
			out[k] = str
		case tokBool:
			b, ok := v.(bool)
			if !ok {
				return nil, designErrorf(DesignCodeOutOfRange, "%s must be true or false", where)
			}
			out[k] = b
		case tokFont:
			str, ok := v.(string)
			if _, tenant := tenantFontName(str); ok && tenant {
				if err := checkTenantFontToken(where, str); err != nil {
					return nil, err
				}
				out[k] = str
				continue
			}
			if _, known := fontStacks[str]; !ok || !known {
				return nil, designErrorf(DesignCodeOutOfRange, "%s must be a font role: one of %s, or font:<name> for a font of the tenant's", where, strings.Join(sortedKeys(fontStacks), ", "))
			}
			out[k] = str
		}
	}
	return out, nil
}

// Contrast floors (§A4.7, D22): text pairs and the pairs of what marks a
// control or a state, per theme. A contrast- theme holds text to 7:1.
const (
	textContrast     = 4.5
	textContrastHigh = 7.0
	uiContrast       = 3.0
)

func resolveTheme(name string, raw map[string]any) (ResolvedTheme, error) {
	allowed := append([]string{"scheme", "label", "series"}, themeColors...)
	for k := range raw {
		if !contains(allowed, k) {
			return ResolvedTheme{}, designErrorf(DesignCodeUnknownToken, "theme %q has no %q: it has %s", name, k, strings.Join(allowed, ", "))
		}
	}
	t := ResolvedTheme{Tokens: map[string]string{}}
	scheme, _ := raw["scheme"].(string)
	if scheme != "light" && scheme != "dark" {
		return t, designErrorf(DesignCodeOutOfRange, "theme %q: scheme must be light or dark", name)
	}
	t.Scheme = scheme
	if l, ok := raw["label"]; ok {
		s, ok := l.(string)
		if !ok || s == "" || utf8.RuneCountInString(s) > maxThemeLabel || hasControl(s) {
			return t, designErrorf(DesignCodeInvalid, "theme %q: label must be text of at most %d characters", name, maxThemeLabel)
		}
		t.Label = s
	}
	colors := map[string]Color{}
	for _, role := range themeColors {
		s, ok := raw[role].(string)
		if !ok {
			return t, designErrorf(DesignCodeInvalidColor, "theme %q: %s is missing or not a colour", name, role)
		}
		c, err := ParseColor(s)
		if err != nil {
			return t, designErrorf(DesignCodeInvalidColor, "theme %q: %s: %v", name, role, err)
		}
		colors[role] = c
		t.Tokens[strings.ReplaceAll(role, "_", "-")] = c.Hex()
	}
	series, ok := raw["series"].([]any)
	if !ok || len(series) != seriesLen {
		return t, designErrorf(DesignCodeInvalidColor, "theme %q: series must be %d colours", name, seriesLen)
	}
	for i, v := range series {
		s, _ := v.(string)
		c, err := ParseColor(s)
		if err != nil {
			return t, designErrorf(DesignCodeInvalidColor, "theme %q: series %d: %v", name, i+1, err)
		}
		t.Tokens["series-"+strconv.Itoa(i+1)] = c.Hex()
	}
	if err := checkContrast(name, colors); err != nil {
		return t, err
	}
	return t, nil
}

// checkContrast holds a theme to the floor of §A4.7. A colour that is not
// opaque is read as drawn: over the surface it sits on.
func checkContrast(name string, c map[string]Color) error {
	bg := c["bg"]
	if bg.A < 1 {
		return designErrorf(DesignCodeInvalidColor, "theme %q: bg must be opaque", name)
	}
	surface := c["surface"].Over(bg)
	accent := c["accent"].Over(bg)
	text := textContrast
	if strings.HasPrefix(name, "contrast-") {
		text = textContrastHigh
	}
	pairs := []struct {
		fg, on string
		a, b   Color
		floor  float64
	}{
		{"fg", "bg", c["fg"].Over(bg), bg, text},
		{"fg", "surface", c["fg"].Over(surface), surface, text},
		{"muted", "bg", c["muted"].Over(bg), bg, text},
		{"accent", "bg", accent, bg, text},
		{"accent_fg", "accent", c["accent_fg"].Over(accent), accent, text},
		{"focus", "bg", c["focus"].Over(bg), bg, uiContrast},
		{"good", "bg", c["good"].Over(bg), bg, uiContrast},
		{"warn", "bg", c["warn"].Over(bg), bg, uiContrast},
		{"bad", "bg", c["bad"].Over(bg), bg, uiContrast},
		{"info", "bg", c["info"].Over(bg), bg, uiContrast},
	}
	for _, p := range pairs {
		if ratio := Contrast(p.a, p.b); ratio < p.floor {
			return designErrorf(DesignCodeLowContrast, "theme %q: %s on %s is %.2f:1, under the floor of %s:1", name, p.fg, p.on, math.Floor(ratio*100)/100, fmtNum(p.floor))
		}
	}
	return nil
}

func designText(d map[string]any, key string) (string, error) {
	v, ok := d[key]
	if !ok {
		return "", nil
	}
	s, ok := v.(string)
	if !ok || utf8.RuneCountInString(s) > maxDesignText || hasControl(s) {
		return "", designErrorf(DesignCodeInvalid, "%s must be text of at most %d characters", key, maxDesignText)
	}
	return s, nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// px writes a length in pixels, to a hundredth.
func px(v float64) string { return fmtNum(v) + "px" }

// fmtNum writes a number to a hundredth at most, with no exponent.
func fmtNum(v float64) string {
	return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
}
