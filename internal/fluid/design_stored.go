package fluid

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Stored designs (RFC HM Amendment 4 §A4.9, P4): a tenant's own design
// system, kept as a DesignSystemDef. Its body is a WHOLE design object, the
// shape of a built-in's file, and it passes the very checks a built-in with
// overrides does (resolve, so contrast included). A surface that names it
// resolves it as it resolves a built-in: overrides merge over it key by key.

// MaxStoredDesignBytes bounds a stored design's body. A whole built-in is
// about 2.5 KiB written out; the resolved form is held to
// MaxResolvedDesignBytes as well.
const MaxStoredDesignBytes = 32 << 10

// ValidateStoredDesignName refuses a name a stored design may not take: the
// shape of a theme name (a lower-case letter, then letters, digits and -, at
// most 32), and never a built-in's, so a system name always resolves the same
// way (§A4.9).
func ValidateStoredDesignName(name string) error {
	if !themeName.MatchString(name) || name == ThemeAuto {
		return designErrorf(DesignCodeInvalid, "design name %q: a lower-case letter, then letters, digits and -, at most 32 in all", name)
	}
	if _, ok := builtins().raw[name]; ok {
		return designErrorf(DesignCodeInvalid, "design name %q is a built-in design system's (%s): choose another name", name, strings.Join(BuiltinDesignNames(), ", "))
	}
	return nil
}

// IsBuiltinDesign reports whether name is a built-in design system.
func IsBuiltinDesign(name string) bool {
	_, ok := builtins().raw[name]
	return ok
}

// CheckStoredDesign checks body as the design named name would be stored:
// a whole design (every group, 1 to 8 themes) within MaxStoredDesignBytes,
// no key unknown or written twice, every token in range, every theme over
// the contrast floor. A "name" the body carries must be name. It returns the
// body compacted, which is what is stored and hashed: key order is kept,
// since a design's theme order is meaningful (auto picks the first theme of
// a scheme).
func CheckStoredDesign(name string, body json.RawMessage) (json.RawMessage, ResolvedDesign, error) {
	if len(body) > MaxStoredDesignBytes {
		return nil, ResolvedDesign{}, designErrorf(DesignCodeTooLarge, "the design is %d bytes, over %d", len(body), MaxStoredDesignBytes)
	}
	if err := strictKeys(body); err != nil {
		return nil, ResolvedDesign{}, designErrorf(DesignCodeInvalid, "design: %s", strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	}
	var d map[string]any
	if err := json.Unmarshal(body, &d); err != nil || d == nil {
		return nil, ResolvedDesign{}, designErrorf(DesignCodeInvalid, "a design is an object of type, space, shape, motion, density, components, themes and default_theme")
	}
	if n, ok := d["name"]; ok && n != name {
		return nil, ResolvedDesign{}, designErrorf(DesignCodeInvalid, "the design's name %v is not the definition's name %q: leave it out or write the same", n, name)
	}
	order, err := themeKeys(body)
	if err != nil {
		return nil, ResolvedDesign{}, designErrorf(DesignCodeInvalid, "themes must be an object of theme names")
	}
	r, err := resolve(d, order, nil)
	if err != nil {
		return nil, ResolvedDesign{}, err
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		return nil, ResolvedDesign{}, designErrorf(DesignCodeInvalid, "design: %v", err)
	}
	return compact.Bytes(), r, nil
}

// ResolveStoredDesign resolves sel over body, a stored design checked by
// CheckStoredDesign, exactly as ResolveDesign resolves sel over a built-in.
// sel.System is the stored design's name.
func ResolveStoredDesign(sel DesignSelection, body json.RawMessage) (DesignState, error) {
	return resolveOver(sel, body, nil)
}

// ResolveStoredDesignWithFonts is ResolveStoredDesign with each
// font:<name> resolved through fonts, as ResolveDesignWithFonts.
func ResolveStoredDesignWithFonts(sel DesignSelection, body json.RawMessage, fonts FontLookup) (DesignState, error) {
	return resolveOver(sel, body, fonts)
}

// SummarizeStoredDesign is the stored design name as op=designs lists it.
func SummarizeStoredDesign(name string, body json.RawMessage) (DesignSummary, error) {
	r, err := ResolveStoredDesign(DesignSelection{System: name}, body)
	if err != nil {
		return DesignSummary{}, err
	}
	s := DesignSummary{Name: name, Label: r.Resolved.Label, Description: r.Resolved.Description, DefaultTheme: r.Resolved.DefaultTheme}
	for _, t := range r.Resolved.ThemeOrder {
		th := r.Resolved.Themes[t]
		s.Themes = append(s.Themes, ThemeSummary{Name: t, Scheme: th.Scheme, Label: th.Label})
	}
	return s, nil
}
