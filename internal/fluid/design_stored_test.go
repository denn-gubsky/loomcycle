package fluid

import (
	"encoding/json"
	"strings"
	"testing"
)

// RFC HM Amendment 4 §A4.9: a tenant's stored design.

// storedBody is the paper built-in rewritten as a tenant's own design: a
// whole design object, the shape a DesignSystemDef stores.
func storedBody(t *testing.T, name string, edit func(map[string]any)) json.RawMessage {
	t.Helper()
	raw, ok := BuiltinDesign("paper")
	if !ok {
		t.Fatal("paper is not a built-in")
	}
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	d["name"] = name
	d["label"] = "Acme"
	if edit != nil {
		edit(d)
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCheckStoredDesign_AcceptsAWholeDesignAndCompactsIt(t *testing.T) {
	body := storedBody(t, "acme", nil)
	indented, _ := json.MarshalIndent(json.RawMessage(body), "", "  ")
	got, r, err := CheckStoredDesign("acme", indented)
	if err != nil {
		t.Fatalf("CheckStoredDesign: %v", err)
	}
	if string(got) != string(body) {
		t.Errorf("the stored form is not the compacted body:\n%s\nwant\n%s", got, body)
	}
	if r.Label != "Acme" || len(r.ThemeOrder) == 0 {
		t.Errorf("resolved label %q themes %v", r.Label, r.ThemeOrder)
	}
}

func TestCheckStoredDesign_RefusesWhatABuiltinWouldBeRefused(t *testing.T) {
	cases := []struct {
		name string
		edit func(map[string]any)
		code string
	}{
		{"a missing group", func(d map[string]any) { delete(d, "space") }, DesignCodeInvalid},
		{"an unknown group", func(d map[string]any) { d["css"] = "body{}" }, DesignCodeUnknownToken},
		{"a token out of range", func(d map[string]any) { d["type"].(map[string]any)["base_px"] = 40 }, DesignCodeOutOfRange},
		{"a colour that is not one", func(d map[string]any) {
			d["themes"].(map[string]any)["light"].(map[string]any)["accent"] = "url(x)"
		}, DesignCodeInvalidColor},
		{"grey on white", func(d map[string]any) {
			d["themes"].(map[string]any)["light"].(map[string]any)["fg"] = "#dddddd"
		}, DesignCodeLowContrast},
		{"another name", func(d map[string]any) { d["name"] = "other" }, DesignCodeInvalid},
		{"no theme", func(d map[string]any) { d["themes"] = map[string]any{} }, DesignCodeInvalid},
	}
	for _, c := range cases {
		_, _, err := CheckStoredDesign("acme", storedBody(t, "acme", c.edit))
		if got := DesignErrorCode(err); got != c.code {
			t.Errorf("%s: code %q (%v), want %q", c.name, got, err, c.code)
		}
	}
	big := `{"label":"` + strings.Repeat("x", MaxStoredDesignBytes) + `"}`
	if _, _, err := CheckStoredDesign("acme", json.RawMessage(big)); DesignErrorCode(err) != DesignCodeTooLarge {
		t.Errorf("an oversized body: %v, want too_large", err)
	}
	if _, _, err := CheckStoredDesign("acme", json.RawMessage(`{"label":"a","label":"b"}`)); DesignErrorCode(err) != DesignCodeInvalid {
		t.Errorf("a key written twice: %v, want invalid_design", err)
	}
}

func TestValidateStoredDesignName_RefusesBuiltinsAndBadShapes(t *testing.T) {
	for _, name := range BuiltinDesignNames() {
		if err := ValidateStoredDesignName(name); err == nil {
			t.Errorf("built-in name %q was accepted", name)
		}
	}
	for _, name := range []string{"", "Acme", "1acme", "acme_brand", "auto", strings.Repeat("a", 33), "a/b"} {
		if err := ValidateStoredDesignName(name); err == nil {
			t.Errorf("name %q was accepted", name)
		}
	}
	for _, name := range []string{"acme", "acme-brand-2", strings.Repeat("a", 32)} {
		if err := ValidateStoredDesignName(name); err != nil {
			t.Errorf("name %q: %v", name, err)
		}
	}
}

// A surface that names a stored design resolves it as a built-in: the
// overrides merge over it, and its themes and default are the body's.
func TestResolveStoredDesign_MergesOverridesOverTheStoredBody(t *testing.T) {
	body := storedBody(t, "acme", nil)
	d, err := ResolveStoredDesign(DesignSelection{
		System:    "acme",
		Overrides: json.RawMessage(`{"type":{"base_px":20}}`),
		Theme:     "sepia",
	}, body)
	if err != nil {
		t.Fatalf("ResolveStoredDesign: %v", err)
	}
	if d.System != "acme" || d.Theme != "sepia" || d.Resolved.Tokens["size-base"] != "20px" {
		t.Errorf("system %q theme %q size-base %q", d.System, d.Theme, d.Resolved.Tokens["size-base"])
	}
	if _, err := ResolveStoredDesign(DesignSelection{System: "acme", Theme: "nope"}, body); DesignErrorCode(err) != DesignCodeUnknownTheme {
		t.Errorf("an unknown theme: %v", err)
	}
	if _, err := ResolveStoredDesign(DesignSelection{System: "acme", Overrides: json.RawMessage(`{"themes":{"light":{"fg":"#eeeeee"}}}`)}, body); DesignErrorCode(err) != DesignCodeLowContrast {
		t.Errorf("an override under the floor: %v", err)
	}
	s, err := SummarizeStoredDesign("acme", body)
	if err != nil || s.Name != "acme" || s.Label != "Acme" || len(s.Themes) != 3 {
		t.Errorf("summary %+v, %v", s, err)
	}
}
