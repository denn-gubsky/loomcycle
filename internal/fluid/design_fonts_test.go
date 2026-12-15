package fluid

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// RFC HM Amendment 5 §A5.2: a design names a tenant font as font:<name>.

const (
	faceA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	faceB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// fontsOf is a FontLookup over a fixed set, counting its reads.
func fontsOf(set map[string]TenantFont, reads *int) FontLookup {
	return func(name string) (TenantFont, bool, error) {
		if reads != nil {
			*reads++
		}
		f, ok := set[name]
		return f, ok, nil
	}
}

var acmeFont = TenantFont{Name: "acme", Version: 3, Faces: []TenantFontFace{
	{Weight: 400, Style: "normal", SHA256: faceA},
	{Weight: 700, Style: "italic", UnicodeRange: "U+0000-00FF", SHA256: faceB},
}}

func TestDesignFonts_TenantFontIsPinnedFirstWithTheTokensFallback(t *testing.T) {
	reads := 0
	sel := DesignSelection{System: "paper", Overrides: json.RawMessage(`{"type":{"body":"font:acme","heading":"font:acme","mono":"font:acme"}}`)}
	d, err := ResolveDesignWithFonts(sel, fontsOf(map[string]TenantFont{"acme": acmeFont}, &reads))
	if err != nil {
		t.Fatal(err)
	}
	if reads != 1 {
		t.Errorf("the font was read %d times for three tokens, want once", reads)
	}
	if got, want := d.Resolved.Tokens["font-body"], `"fl-t-acme-v3", `+fontStacks["sans"]; got != want {
		t.Errorf("font-body %q, want %q", got, want)
	}
	if got, want := d.Resolved.Tokens["font-mono"], `"fl-t-acme-v3", `+fontStacks["mono"]; got != want {
		t.Errorf("font-mono %q, want %q", got, want)
	}
	// paper's numeric stays the bundled sans.
	if got := d.Resolved.Tokens["font-numeric"]; got != fontStacks["sans"] {
		t.Errorf("font-numeric %q", got)
	}
	if len(d.Resolved.Fonts) != 2 || d.Resolved.Fonts[0].Family != "fl-t-acme-v3" || d.Resolved.Fonts[1].UnicodeRange != "U+0000-00FF" {
		t.Errorf("pinned faces %+v", d.Resolved.Fonts)
	}
	if !d.Resolved.NamesFontFile(faceB) || d.Resolved.NamesFontFile(strings.Repeat("c", 64)) {
		t.Error("NamesFontFile does not answer by the pinned faces")
	}
	// The pin survives the store's round trip and a theme switch.
	b, _ := json.Marshal(d)
	back, err := ParseDesignState(b)
	if err != nil {
		t.Fatal(err)
	}
	sw, err := back.WithTheme("dark", SetByPerson)
	if err != nil || len(sw.Resolved.Fonts) != 2 {
		t.Errorf("after a theme switch: %+v %v", sw.Resolved.Fonts, err)
	}
}

func TestDesignFonts_UnknownOrRetiredFontIsRefusedUnknownFont(t *testing.T) {
	sel := DesignSelection{System: "loom", Overrides: json.RawMessage(`{"type":{"body":"font:gone"}}`)}
	_, err := ResolveDesignWithFonts(sel, fontsOf(nil, nil))
	if DesignErrorCode(err) != DesignCodeUnknownFont {
		t.Fatalf("err %v, want %s", err, DesignCodeUnknownFont)
	}
}

func TestDesignFonts_StoreFaultIsNotARefusedDesign(t *testing.T) {
	sel := DesignSelection{System: "loom", Overrides: json.RawMessage(`{"type":{"body":"font:acme"}}`)}
	_, err := ResolveDesignWithFonts(sel, func(string) (TenantFont, bool, error) { return TenantFont{}, false, errors.New("db down") })
	if !IsFontLookupFault(err) || DesignErrorCode(err) != "" {
		t.Fatalf("err %v, want a lookup fault", err)
	}
}

// A face whose descriptors or hash do not read never reaches the page or the
// font route: the core checks what it pins, whatever the store holds.
func TestDesignFonts_MalformedStoredFaceIsRefused(t *testing.T) {
	sel := DesignSelection{System: "loom", Overrides: json.RawMessage(`{"type":{"body":"font:acme"}}`)}
	for name, f := range map[string]TenantFont{
		"hash":       {Name: "acme", Version: 1, Faces: []TenantFontFace{{Weight: 400, Style: "normal", SHA256: "../x"}}},
		"range":      {Name: "acme", Version: 1, Faces: []TenantFontFace{{Weight: 400, Style: "normal", UnicodeRange: `U+0;}x{`, SHA256: faceA}}},
		"style":      {Name: "acme", Version: 1, Faces: []TenantFontFace{{Weight: 400, Style: `normal"`, SHA256: faceA}}},
		"no faces":   {Name: "acme", Version: 1},
		"no version": {Name: "acme", Faces: []TenantFontFace{{Weight: 400, Style: "normal", SHA256: faceA}}},
	} {
		_, err := ResolveDesignWithFonts(sel, fontsOf(map[string]TenantFont{"acme": f}, nil))
		if DesignErrorCode(err) != DesignCodeUnknownFont {
			t.Errorf("%s: err %v, want %s", name, err, DesignCodeUnknownFont)
		}
	}
}

// A font:<name> must name a FontDef a tenant could store: never CSS text,
// never a bundled role's name.
func TestDesignFonts_MalformedFontNameIsRefusedOutOfRange(t *testing.T) {
	for _, v := range []string{"font:", "font:Acme", `font:a"b`, "font:a;b", "font:inter", "font:sans", "font:" + strings.Repeat("a", 41)} {
		raw, _ := json.Marshal(map[string]any{"type": map[string]any{"body": v}})
		_, err := ResolveDesignWithFonts(DesignSelection{System: "loom", Overrides: raw}, fontsOf(map[string]TenantFont{"acme": acmeFont}, nil))
		if DesignErrorCode(err) != DesignCodeOutOfRange {
			t.Errorf("%q: err %v, want %s", v, err, DesignCodeOutOfRange)
		}
	}
}

// Without a lookup (a stored design's check and listing) a tenant font is
// taken by its form and drawn by its fallback, pinning nothing.
func TestDesignFonts_StoredDesignCheckTakesTheFormOnly(t *testing.T) {
	body := storedBody(t, "acme-paper", func(d map[string]any) {
		d["type"].(map[string]any)["heading"] = "font:acme"
	})
	_, r, err := CheckStoredDesign("acme-paper", body)
	if err != nil {
		t.Fatal(err)
	}
	if r.Tokens["font-heading"] != fontStacks["sans"] || len(r.Fonts) != 0 {
		t.Errorf("checked: heading %q, fonts %+v", r.Tokens["font-heading"], r.Fonts)
	}
	d, err := ResolveStoredDesignWithFonts(DesignSelection{System: "acme-paper"}, body, fontsOf(map[string]TenantFont{"acme": acmeFont}, nil))
	if err != nil || len(d.Resolved.Fonts) != 2 {
		t.Errorf("applied: %+v %v", d.Resolved.Fonts, err)
	}
	if _, err := ResolveStoredDesignWithFonts(DesignSelection{System: "acme-paper"}, body, fontsOf(nil, nil)); DesignErrorCode(err) != DesignCodeUnknownFont {
		t.Errorf("applied without the font: %v", err)
	}
}

// A design of bundled fonts only writes no fonts key, so a stored design
// from before reads and writes byte for byte as it did.
func TestDesignFonts_BundledOnlyDesignHasNoFontsKey(t *testing.T) {
	d, err := ResolveDesignWithFonts(DesignSelection{System: "paper"}, fontsOf(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(d)
	if strings.Contains(string(b), `"fonts"`) {
		t.Errorf("a bundled-only design writes fonts: %s", b)
	}
}
