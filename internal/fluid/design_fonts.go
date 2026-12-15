package fluid

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// Tenant fonts in a design (RFC HM Amendment 5 §A5.2, P5). A design's type
// token (body, heading, numeric, mono) takes, beside a bundled font role,
// font:<name>: a FontDef of the surface's tenant. The core resolves it when
// the design is applied and pins the version it found in the resolved
// design, by its faces' hashes, so a later FontDef version changes surfaces
// opened after it, never one open now. The page then loads those faces from
// the surface's own path (./_fluid/fonts/t/<sha256>.woff2), and the core
// serves a face only to a surface whose pinned design names it.

// TenantFontPrefix marks a type token that names a tenant's FontDef.
const TenantFontPrefix = "font:"

// DesignCodeUnknownFont refuses a font:<name> the tenant has no active
// FontDef of (none stored, or retired).
const DesignCodeUnknownFont = "unknown_font"

// TenantFont is the active version of a tenant's FontDef, as the Surface
// tool reads it for a design: its name and version and its faces.
type TenantFont struct {
	Name    string
	Version int
	Faces   []TenantFontFace
}

// TenantFontFace is one face of a TenantFont: the descriptors the page's
// FontFace takes and the face file's SHA-256 (lower hex).
type TenantFontFace struct {
	Weight       int    `json:"weight"`
	Style        string `json:"style"`
	UnicodeRange string `json:"unicode_range,omitempty"`
	SHA256       string `json:"sha256"`
}

// ResolvedFontFace is one tenant face a resolved design draws: the family
// name the design's font stacks use for it, its descriptors, and its file by
// hash. Family is the core's own name (fl-t-<name>-v<version>), never the
// FontDef's display family, so nothing a person typed reaches a stylesheet.
type ResolvedFontFace struct {
	Family       string `json:"family"`
	Weight       int    `json:"weight"`
	Style        string `json:"style"`
	UnicodeRange string `json:"unicode_range,omitempty"`
	SHA256       string `json:"sha256"`
}

// FontLookup reads the surface tenant's active FontDef called name. found is
// false when the tenant has none (never stored, or retired); err is a store
// fault. The tenant is the lookup's own, fixed by its caller from the run's
// identity: the design never names one.
type FontLookup func(name string) (font TenantFont, found bool, err error)

// errFontLookup wraps a store fault of a FontLookup, so the Surface tool can
// tell it from a refused design.
var errFontLookup = errors.New("the tenant's fonts are unreadable")

// IsFontLookupFault reports whether err is a FontLookup's store fault rather
// than a refused design.
func IsFontLookupFault(err error) bool { return errors.Is(err, errFontLookup) }

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// IsFontSHA256 reports whether s is a face file's name as the store keys it:
// 64 lower-case hex digits.
func IsFontSHA256(s string) bool { return sha256Hex.MatchString(s) }

// tenantFontName is the FontDef name a type token names, and whether it
// names one at all.
func tenantFontName(v string) (string, bool) {
	return strings.CutPrefix(v, TenantFontPrefix)
}

// tenantFontFallback is the bundled role a type token falls back to under a
// tenant font: mono for the mono token, sans for the others. A glyph the
// tenant's faces lack (or every glyph, before they load or where they
// cannot, as in a custom component's frame) draws from it.
func tenantFontFallback(token string) string {
	if token == "mono" {
		return "mono"
	}
	return "sans"
}

// checkTenantFontToken checks the form of a font:<name> value: the name a
// FontDef could take.
func checkTenantFontToken(where, v string) error {
	name, _ := tenantFontName(v)
	if err := ValidateFontDefName(name); err != nil {
		return designErrorf(DesignCodeOutOfRange, "%s: %s names no font a tenant may store: %s", where, v, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	}
	return nil
}

// resolveTypeFonts sets the design's four font tokens from the checked type
// group, resolving each font:<name> through fonts. With fonts nil a tenant
// font is checked by its form only and drawn by its fallback with no face:
// how a stored design is checked and listed, before any surface applies it.
func resolveTypeFonts(r *ResolvedDesign, ty map[string]any, fonts FontLookup) error {
	pinned := map[string]string{} // FontDef name -> family, each loaded once
	for _, token := range []string{"body", "heading", "numeric", "mono"} {
		v := ty[token].(string)
		name, tenant := tenantFontName(v)
		if !tenant {
			r.Tokens["font-"+token] = fontStacks[v]
			continue
		}
		fallback := fontStacks[tenantFontFallback(token)]
		if fonts == nil {
			r.Tokens["font-"+token] = fallback
			continue
		}
		family, ok := pinned[name]
		if !ok {
			var err error
			if family, err = pinTenantFont(r, name, fonts); err != nil {
				return err
			}
			pinned[name] = family
		}
		r.Tokens["font-"+token] = `"` + family + `", ` + fallback
	}
	return nil
}

// pinTenantFont reads the tenant's active FontDef name and adds its faces to
// r, checked again as a FontDef's are: they reach the page's FontFace
// descriptors and the font route.
func pinTenantFont(r *ResolvedDesign, name string, fonts FontLookup) (string, error) {
	f, found, err := fonts(name)
	if err != nil {
		return "", errors.Join(errFontLookup, err)
	}
	if !found {
		return "", designErrorf(DesignCodeUnknownFont, "no font %q of this tenant: a tenant operator stores one with FontDef, and a retired one no longer resolves", name)
	}
	if len(f.Faces) == 0 || len(f.Faces) > MaxFontFaces || f.Version < 1 {
		return "", designErrorf(DesignCodeUnknownFont, "font %q's active version does not read as a font family", name)
	}
	family := "fl-t-" + name + "-v" + strconv.Itoa(f.Version)
	for _, fc := range f.Faces {
		if !IsFontSHA256(fc.SHA256) || CheckFontFace(fc.Weight, fc.Style, fc.UnicodeRange) != nil {
			return "", designErrorf(DesignCodeUnknownFont, "font %q's active version has a face that does not read", name)
		}
		r.Fonts = append(r.Fonts, ResolvedFontFace{Family: family, Weight: fc.Weight, Style: fc.Style, UnicodeRange: fc.UnicodeRange, SHA256: fc.SHA256})
	}
	return family, nil
}

// NamesFontFile reports whether the design pins the tenant face file sha256:
// the font route serves a face only then (§A5.2).
func (r ResolvedDesign) NamesFontFile(sha256 string) bool {
	for _, f := range r.Fonts {
		if f.SHA256 == sha256 {
			return true
		}
	}
	return false
}

// FontFiles is the distinct face files the design pins, in its order.
func (r ResolvedDesign) FontFiles() []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range r.Fonts {
		if !seen[f.SHA256] {
			seen[f.SHA256] = true
			out = append(out, f.SHA256)
		}
	}
	return out
}
