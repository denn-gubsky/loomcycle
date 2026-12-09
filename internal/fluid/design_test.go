package fluid

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// RFC HM Amendment 4: design systems and themes.

// The six built-in systems of D20, each with a light and a dark theme, all
// resolve and pass the contrast floor; clear's contrast- themes reach 7:1.
func TestBuiltinDesigns_AllResolveAndPassTheContrastFloor(t *testing.T) {
	want := []string{"bloom", "clear", "loom", "mono", "paper", "slate"}
	if got := strings.Join(BuiltinDesignNames(), ","); got != strings.Join(want, ",") {
		t.Fatalf("built-ins = %s, want %s", got, strings.Join(want, ","))
	}
	extra := map[string][]string{"paper": {"sepia"}, "slate": {"midnight"}, "bloom": {"sunny", "night"}, "mono": {"amber", "green"}, "clear": {"contrast-light", "contrast-dark"}}
	for _, name := range want {
		d, err := ResolveDesign(DesignSelection{System: name})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		themes := append([]string{"light", "dark"}, extra[name]...)
		if got := strings.Join(d.Resolved.ThemeOrder, ","); got != strings.Join(themes, ",") {
			t.Errorf("%s themes = %s, want %s", name, got, strings.Join(themes, ","))
		}
		if d.Theme != ThemeAuto || d.Rev != 1 || d.SetBy != SetByAgent {
			t.Errorf("%s: theme %q rev %d set_by %q", name, d.Theme, d.Rev, d.SetBy)
		}
		for th, rt := range d.Resolved.Themes {
			floor := textContrast
			if strings.HasPrefix(th, "contrast-") {
				floor = textContrastHigh
			}
			fg, _ := ParseColor(rt.Tokens["fg"])
			bg, _ := ParseColor(rt.Tokens["bg"])
			if r := Contrast(fg, bg); r < floor {
				t.Errorf("%s/%s: fg on bg %.2f", name, th, r)
			}
			if len(rt.Tokens) != len(themeColors)+seriesLen {
				t.Errorf("%s/%s: %d tokens", name, th, len(rt.Tokens))
			}
		}
	}
}

// loom is today's look: the shell's own colours, radius, gap and duration.
func TestBuiltinDesigns_LoomIsTodaysLook(t *testing.T) {
	d, err := ResolveDesign(DesignSelection{System: "loom"})
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"radius": "12px", "gap": "12px", "pad": "16px", "max-width": "880px", "duration": "320ms", "size-base": "16px"} {
		if got := d.Resolved.Tokens[k]; got != v {
			t.Errorf("loom %s = %q, want %q", k, got, v)
		}
	}
	for k, v := range map[string]string{"bg": "#ffffff", "fg": "#1d2330", "muted": "#5d6677", "surface": "#f5f6f9", "border": "#d9dde6", "accent": "#3a5bd9"} {
		if got := d.Resolved.Themes["light"].Tokens[k]; got != v {
			t.Errorf("loom light %s = %q, want %q", k, got, v)
		}
	}
	if d.Resolved.Themes["dark"].Tokens["bg"] != "#12151c" {
		t.Errorf("loom dark bg = %q", d.Resolved.Themes["dark"].Tokens["bg"])
	}
}

// Overrides merge over the system key by key, an array replaces, and a new
// theme takes the roles it leaves out from the system's first theme of its
// scheme, after the system's own themes.
func TestResolveDesign_MergesOverridesAndAddsAThemeFromItsScheme(t *testing.T) {
	d, err := ResolveDesign(DesignSelection{System: "paper", Theme: "ocean", Overrides: json.RawMessage(`{
		"type": {"base_px": 20},
		"components": {"button": {"variant": "solid"}},
		"themes": {"light": {"accent": "rgb(11 110 79)", "series": ["#000","#111","#222","#333","#444","#555","#666","#777"]},
		           "ocean": {"scheme": "dark", "label": "Ocean", "bg": "hsl(210 60% 10%)", "accent": "oklch(0.8 0.1 200)"}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	r := d.Resolved
	if r.Tokens["size-base"] != "20px" || r.Tokens["line-height"] != "1.6" {
		t.Errorf("type tokens = base %s line-height %s", r.Tokens["size-base"], r.Tokens["line-height"])
	}
	if r.Attrs["button-variant"] != "solid" || r.Attrs["button-shape"] != "rounded" {
		t.Errorf("button attrs = %s %s", r.Attrs["button-variant"], r.Attrs["button-shape"])
	}
	if r.Themes["light"].Tokens["accent"] != "#0b6e4f" || r.Themes["light"].Tokens["series-2"] != "#111111" || r.Themes["light"].Tokens["fg"] != "#22201c" {
		t.Errorf("light = %v", r.Themes["light"].Tokens)
	}
	if got := strings.Join(r.ThemeOrder, ","); got != "light,dark,sepia,ocean" {
		t.Errorf("theme order = %s", got)
	}
	ocean := r.Themes["ocean"]
	if ocean.Scheme != "dark" || ocean.Label != "Ocean" || ocean.Tokens["fg"] != r.Themes["dark"].Tokens["fg"] || ocean.Tokens["bg"] != "#0a1a29" {
		t.Errorf("ocean = %+v", ocean)
	}
	if d.Theme != "ocean" {
		t.Errorf("theme = %q", d.Theme)
	}
}

// What a design may not be, under the code that names why.
func TestResolveDesign_RefusesWhatThePageCannotDrawSafely(t *testing.T) {
	cases := []struct{ name, system, theme, overrides, code, msg string }{
		{"unknown system", "neon", "", ``, DesignCodeUnknownSystem, "one of bloom, clear, loom, mono, paper, slate"},
		{"unknown theme", "paper", "midnight", ``, DesignCodeUnknownTheme, "one of auto, light, dark, sepia"},
		{"unknown group", "paper", "", `{"colors": {}}`, DesignCodeUnknownToken, `no "colors"`},
		{"unknown token", "paper", "", `{"type": {"font": "serif"}}`, DesignCodeUnknownToken, `type has no "font"`},
		{"rename", "paper", "", `{"name": "mine"}`, DesignCodeUnknownToken, "not its name"},
		{"unknown component", "paper", "", `{"components": {"slider": {"style": "x"}}}`, DesignCodeUnknownToken, `no component "slider"`},
		{"unknown choice", "paper", "", `{"components": {"button": {"variant": "neon"}}}`, DesignCodeOutOfRange, "solid, outline, soft, ghost"},
		{"text too small", "paper", "", `{"type": {"base_px": 10}}`, DesignCodeOutOfRange, "type.base_px is 10, outside 12 to 24"},
		{"not whole", "paper", "", `{"space": {"gap": 2.5}}`, DesignCodeOutOfRange, "whole number"},
		{"radius", "paper", "", `{"shape": {"radius_px": 40}}`, DesignCodeOutOfRange, "(or 999)"},
		{"unknown font", "paper", "", `{"type": {"body": "Comic Sans"}}`, DesignCodeOutOfRange, "font role"},
		{"css in a colour", "paper", "", `{"themes": {"light": {"accent": "red; background: url(x)"}}}`, DesignCodeInvalidColor, "accent"},
		{"named colour", "paper", "", `{"themes": {"light": {"accent": "red"}}}`, DesignCodeInvalidColor, "no colour"},
		{"url colour", "paper", "", `{"themes": {"light": {"bg": "url(https://x/y.png)"}}}`, DesignCodeInvalidColor, "bg"},
		{"grey on white", "paper", "", `{"themes": {"light": {"muted": "#aaaaaa"}}}`, DesignCodeLowContrast, `theme "light": muted on bg is 2.19:1, under the floor of 4.5:1`},
		{"invisible text", "paper", "", `{"themes": {"light": {"fg": "#22201c00"}}}`, DesignCodeLowContrast, "fg on bg"},
		{"see-through bg", "paper", "", `{"themes": {"light": {"bg": "#ffffff80"}}}`, DesignCodeInvalidColor, "bg must be opaque"},
		{"contrast theme at AA", "clear", "", `{"themes": {"contrast-light": {"muted": "#6b6b6b"}}}`, DesignCodeLowContrast, "under the floor of 7:1"},
		{"short series", "paper", "", `{"themes": {"light": {"series": ["#000"]}}}`, DesignCodeInvalidColor, "series must be 8 colours"},
		{"new theme without scheme", "paper", "", `{"themes": {"ocean": {"bg": "#000"}}}`, DesignCodeInvalid, "needs a scheme"},
		{"theme named auto", "paper", "", `{"themes": {"auto": {"scheme": "light"}}}`, DesignCodeInvalid, "not auto"},
		{"theme label markup", "paper", "", `{"themes": {"light": {"label": "` + strings.Repeat("x", 41) + `"}}}`, DesignCodeInvalid, "label must be text"},
		{"too many themes", "paper", "", `{"themes": {"a1": {"scheme":"light"},"a2": {"scheme":"light"},"a3": {"scheme":"light"},"a4": {"scheme":"light"},"a5": {"scheme":"light"},"a6": {"scheme":"light"}}}`, DesignCodeOutOfRange, "9 themes, over 8"},
		{"key twice", "paper", "", `{"type": {"base_px": 20, "base_px": 13}}`, DesignCodeInvalid, "overrides"},
		{"not an object", "paper", "", `[1]`, DesignCodeInvalid, "must be an object"},
		{"too large", "paper", "", `{"type": {"base_px": 20}, "x": "` + strings.Repeat("x", MaxDesignOverrideBytes) + `"}`, DesignCodeTooLarge, "over 16384"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ResolveDesign(DesignSelection{System: c.system, Theme: c.theme, Overrides: json.RawMessage(c.overrides)})
			wantInvalid(t, err, c.msg)
			if code := DesignErrorCode(err); code != c.code {
				t.Errorf("code = %q, want %q (%v)", code, c.code, err)
			}
		})
	}
}

// A design argument is read strictly: an unknown key, a key twice or no
// system is refused.
func TestParseDesignSelection_IsStrict(t *testing.T) {
	if sel, err := ParseDesignSelection([]byte(`{"system":"slate","theme":"dark","blend_host":true}`)); err != nil || sel.System != "slate" || sel.Theme != "dark" || !sel.BlendHost {
		t.Fatalf("got %+v, %v", sel, err)
	}
	for raw, msg := range map[string]string{
		`{"system":"slate","colour":"red"}`:            "unknown field",
		`{"system":"slate","system":"paper"}`:          "design",
		`{"theme":"dark"}`:                             "needs a system",
		`{"system":"slate","overrides":{"a":1,"a":2}}`: "design",
	} {
		_, err := ParseDesignSelection([]byte(raw))
		wantInvalid(t, err, msg)
	}
}

// A theme switch is one revision up and must name a theme of the design;
// auto picks the first theme of the client's scheme.
func TestDesignState_SwitchesThemeAndResolvesAuto(t *testing.T) {
	d, err := ResolveDesign(DesignSelection{System: "slate"})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.ThemeFor("dark"); got != "dark" {
		t.Errorf("auto for dark = %q", got)
	}
	if got := d.ThemeFor(""); got != "light" {
		t.Errorf("auto for unknown = %q", got)
	}
	n, err := d.WithTheme("midnight", SetByPerson)
	if err != nil || n.Rev != 2 || n.Theme != "midnight" || n.SetBy != SetByPerson || n.ThemeFor("light") != "midnight" {
		t.Fatalf("switch = %+v, %v", n, err)
	}
	_, err = d.WithTheme("sepia", SetByAgent)
	wantInvalid(t, err, "no theme \"sepia\"")
}

// Every built-in is listed with its themes and their schemes.
func TestDesignSummaries_ListEveryBuiltinWithItsThemes(t *testing.T) {
	s, err := DesignSummaries()
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 6 || s[1].Name != "clear" || s[1].Label != "Clear" || s[1].Description == "" {
		t.Fatalf("summaries = %+v", s)
	}
	var schemes []string
	for _, th := range s[1].Themes {
		schemes = append(schemes, th.Name+":"+th.Scheme)
	}
	if got := strings.Join(schemes, ","); got != "light:light,dark:dark,contrast-light:light,contrast-dark:dark" {
		t.Errorf("clear themes = %s", got)
	}
}

// The colour notations a design takes, each read to the sRGB value it names.
func TestParseColor_ReadsEachNotationToItsSRGBValue(t *testing.T) {
	for in, want := range map[string]string{
		"#abc": "#aabbcc", "#AABBCC": "#aabbcc", "#11223380": "#11223380", "#1238": "#11223388",
		"rgb(255 0 0)": "#ff0000", "rgb(255, 128, 0)": "#ff8000", "rgba(0, 0, 0, 0.5)": "#00000080",
		"rgb(100% 0% 0% / 50%)": "#ff000080", "hsl(120 100% 25%)": "#008000", "hsl(0deg, 0%, 100%)": "#ffffff",
		"oklch(1 0 0)": "#ffffff", "oklch(0 0 0)": "#000000", "oklch(62.8% 0.2577 29.23)": "#ff0000",
	} {
		c, err := ParseColor(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if c.Hex() != want {
			t.Errorf("%s = %s, want %s", in, c.Hex(), want)
		}
	}
	for _, bad := range []string{"", "red", "#ggg", "#12345", "rgb(1 2)", "rgb(300 0 0)", "hsl(0 50 50)", "oklch(1 2 3)", "rgb(1 2 3) x", "expression(alert(1))", "url(x)", "#fff;", "rgb(1 2 3 / )"} {
		if _, err := ParseColor(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	white, _ := ParseColor("#fff")
	black, _ := ParseColor("#000")
	if r := Contrast(white, black); math.Abs(r-21) > 1e-9 {
		t.Errorf("white on black = %v", r)
	}
}
