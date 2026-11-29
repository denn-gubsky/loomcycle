package search

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// TestDefaults_CallWinsPerFieldAndWindowIsOneField: a default fills only what
// the call left unset, and a call's published bound replaces a default
// freshness whole rather than clashing with it.
func TestDefaults_CallWinsPerFieldAndWindowIsOneField(t *testing.T) {
	d := &Defaults{Country: "ALL", Language: "uk", Freshness: "day", SafeSearch: "off", IncludeDomains: []string{"a.ua"}}
	got := d.Under(CommonOptions{Language: "ru", PublishedAfter: "2026-11-01", IncludeDomains: []string{}})
	want := CommonOptions{Country: "ALL", Language: "ru", PublishedAfter: "2026-11-01", SafeSearch: "off", IncludeDomains: []string{}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Under = %+v, want %+v", got, want)
	}
	if _, err := got.Query("x", 5); err != nil {
		t.Errorf("merged options do not validate: %v", err)
	}
	if got := (*Defaults)(nil).Under(CommonOptions{Language: "ru"}); got.Language != "ru" {
		t.Errorf("nil defaults changed the call: %+v", got)
	}
}

// TestDefaults_ProviderOptionsUnderCallKeysWin: the call's provider_options
// keys replace the default's, the default's other keys are kept.
func TestDefaults_ProviderOptionsUnderCallKeysWin(t *testing.T) {
	d := &Defaults{ProviderOptions: map[string]any{"engines": []any{"google news"}, "categories": []any{"news"}}}
	raw, err := d.ProviderOptionsUnder(json.RawMessage(`{"engines":["bing news"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	want := map[string]any{"engines": []any{"bing news"}, "categories": []any{"news"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merged = %v, want %v", got, want)
	}
	if raw, _ := (*Defaults)(nil).ProviderOptionsUnder(json.RawMessage(`{"a":1}`)); string(raw) != `{"a":1}` {
		t.Errorf("nil defaults changed the call's options: %s", raw)
	}
}

// TestBuildRegistry_RefusesDefaultsTheProviderCannotApply: the defaults
// check runs where the registry is built, naming the provider's block.
func TestBuildRegistry_RefusesDefaultsTheProviderCannotApply(t *testing.T) {
	_, err := BuildRegistry([]ProviderSpec{{ID: "tavily", Defaults: &Defaults{Vertical: "news", Country: "UA"}}})
	if err == nil || !strings.Contains(err.Error(), "search_providers.tavily.defaults: tavily cannot apply country") {
		t.Errorf("err = %v", err)
	}
	reg, err := BuildRegistry([]ProviderSpec{{ID: "tavily", Defaults: &Defaults{Country: "UA", ProviderOptions: map[string]any{"search_depth": "basic"}}}})
	if err != nil {
		t.Fatalf("valid defaults refused: %v", err)
	}
	if d := reg.Defaults("tavily"); d == nil || d.Country != "UA" {
		t.Errorf("Defaults(tavily) = %+v", d)
	}
	if reg.Defaults("brave") != nil {
		t.Error("a provider with no defaults has some")
	}
}
