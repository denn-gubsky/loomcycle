package modelconfig

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

func base() *config.Config {
	return &config.Config{
		Defaults: config.Defaults{Provider: "anthropic", Model: "claude-base"},
		Providers: map[string]config.ProviderConfig{
			"anthropic": {Driver: "anthropic"}, "openai": {Driver: "openai"}, "deepseek": {Driver: "deepseek"},
			"code-js": {Driver: "code-js"}, "script": {Driver: "code-js"}, "mock": {Driver: "mock"},
		},
		Models: map[string]config.ModelRef{
			"sonnet": {Provider: "anthropic", Model: "claude-sonnet"},
			"cheap":  {Provider: "deepseek", Model: "deepseek-chat"},
			"newest": {Provider: "anthropic", ModelPattern: "claude-*"},
			"robot":  {Provider: "script", Model: "robot"},
			"judge":  {Provider: "openai", Model: "judge-1", Kind: "decision"},
		},
		ProviderPriority: []string{"deepseek", "anthropic"},
		Tiers: map[string][]config.TierCandidate{
			"low": {{Model: "cheap"}}, "middle": {{Model: "sonnet"}, {Model: "cheap"}},
		},
		UserTiers: map[string]config.UserTier{
			"default": {ProviderPriority: []string{"anthropic", "deepseek"}, RetryAttempts: 2},
			"free": {ProviderPriority: []string{"deepseek"}, Tiers: map[string][]config.TierCandidate{
				"middle": {{Model: "cheap"}}, "high": {{Model: "cheap"}}}},
		},
		Pricing: config.PricingConfig{Models: map[string]config.ModelPrice{"anthropic/claude-sonnet": {Input: 3, Output: 15}}},
	}
}

func layer(t *testing.T, doc string) *Layer {
	t.Helper()
	l, err := Decode([]byte(doc))
	if err != nil {
		t.Fatalf("decode %s: %v", doc, err)
	}
	return l
}

func problemText(e *Effective) string {
	var b strings.Builder
	for _, p := range e.Problems() {
		b.WriteString(p.Error() + "\n")
	}
	return b.String()
}

func TestBuild_NoLayersIsTheOperatorsConfig(t *testing.T) {
	c := base()
	for _, l := range []*Layer{nil, {}} {
		e := Build(c, l, l, DefaultPolicy())
		if e.Config != c || e.Layered() || len(e.Problems()) != 0 || e.ListOrder("middle") {
			t.Errorf("layer %v: config shared %v, layered %v, problems %v", l, e.Config == c, e.Layered(), e.Problems())
		}
	}
}

func TestBuild_MergesEachBlockByItsRule(t *testing.T) {
	c, before := base(), base()
	dep := layer(t, `{"models":{"fast":{"provider":"openai","model":"gpt-fast"}},"tiers":{"high":["fast"]},"pricing":{"models":{"openai/gpt-fast":{"input":1}}}}`)
	ten := layer(t, `{
	  "models":{"sonnet":{"provider":"openai","model":"gpt-big"}},
	  "tiers":{"middle":["fast",{"provider":"anthropic","model":"claude-x"}]},
	  "user_tiers":{"free":{"tiers":{"middle":["sonnet"]},"fallback_on_error":true},"trial":{"tiers":{"low":["cheap"]}}},
	  "defaults":{"model":"sonnet"},
	  "pricing":{"models":{"openai/gpt-big":{"input":2.4,"output":12}}}}`)
	e := Build(c, dep, ten, DefaultPolicy())
	if p := problemText(e); p != "" {
		t.Fatalf("problems:\n%s", p)
	}
	m := e.Config
	if m.Models["sonnet"].Model != "gpt-big" || m.Models["fast"].Model != "gpt-fast" || m.Models["cheap"].Model != "deepseek-chat" {
		t.Errorf("models = %v", m.Models)
	}
	if got := m.Tiers["middle"]; !reflect.DeepEqual(got, []config.TierCandidate{{Model: "fast"}, {Provider: "anthropic", Model: "claude-x"}}) {
		t.Errorf("tiers.middle = %v: a list is replaced whole", got)
	}
	free := m.UserTiers["free"]
	if !free.FallbackOnError || !reflect.DeepEqual(free.ProviderPriority, []string{"deepseek"}) ||
		free.Tiers["middle"][0].Model != "sonnet" || free.Tiers["high"][0].Model != "cheap" {
		t.Errorf("free = %+v: fields not named are inherited", free)
	}
	if m.Defaults != (config.Defaults{Provider: "openai", Model: "gpt-big"}) {
		t.Errorf("defaults = %v: an alias is expanded, since the default is read as a model's own name", m.Defaults)
	}
	if _, inOperators := m.Pricing.Models["openai/gpt-big"]; inOperators || e.TenantPricing.Models["openai/gpt-big"].Output != 12 {
		t.Error("a tenant's price must stay out of the operator's table")
	}
	for path, want := range map[string]string{"models.sonnet": SourceTenant, "models.fast": SourceDeployment, "models.cheap": SourceYAML,
		"tiers.high": SourceDeployment, "tiers.low": SourceYAML, "user_tiers.free.tiers.middle": SourceTenant, "user_tiers.free.tiers.high": SourceYAML} {
		if got := e.Source(path); got != want {
			t.Errorf("source of %s = %s, want %s", path, got, want)
		}
	}
	if !reflect.DeepEqual(c, before) {
		t.Error("the operator's config was modified")
	}
}

func TestBuild_ListOrderUnlessAPriorityIsSet(t *testing.T) {
	const list = `"tiers":{"middle":["cheap"]}`
	for name, tc := range map[string]struct {
		dep, ten string
		want     bool
	}{
		"a store list":                       {`{}`, `{` + list + `}`, true},
		"the same layer sets the priority":   {`{}`, `{` + list + `,"provider_priority":["deepseek"]}`, false},
		"a later layer sets the priority":    {`{` + list + `}`, `{"provider_priority":["deepseek"]}`, false},
		"an earlier layer sets the priority": {`{"provider_priority":["deepseek"]}`, `{` + list + `}`, true},
		"a YAML list":                        {`{}`, `{"tiers":{"low":["cheap"]}}`, false},
	} {
		if got := Build(base(), layer(t, tc.dep), layer(t, tc.ten), DefaultPolicy()).ListOrder("middle"); got != tc.want {
			t.Errorf("%s: list order = %v, want %v", name, got, tc.want)
		}
	}
	e := Build(base(), nil, layer(t, `{"user_tiers":{"free":{"tiers":{"middle":["cheap"]}}}}`), DefaultPolicy())
	if !e.UserTierListOrder("free", "middle") || e.UserTierListOrder("free", "high") {
		t.Error("only the user tier's list that the layer set runs in list order")
	}
}

func TestBuild_HideTakesAnInheritedEntryAway(t *testing.T) {
	e := Build(base(), nil, layer(t, `{"hide":{"user_tiers":["free"],"models":["newest"],"tiers":["low"]}}`), DefaultPolicy())
	if _, ok := e.Config.UserTiers["free"]; ok {
		t.Error("the free user tier is still there")
	}
	if len(e.Config.Tiers["low"]) != 0 {
		t.Error("the low tier is still there")
	}
	// An agent that names the hidden alias must fail, not send "newest" to the
	// default provider as a model's own name.
	if err := e.ModelProblem("newest"); err == nil || !strings.Contains(err.Error(), "hides") {
		t.Errorf("ModelProblem(newest) = %v", err)
	}
	if err := e.ModelProblem("sonnet"); err != nil {
		t.Errorf("ModelProblem(sonnet) = %v", err)
	}
}

func TestBuild_ReportsEveryBrokenEntryAtItsPath(t *testing.T) {
	for name, tc := range map[string]struct{ doc, path, says string }{
		"unknown alias":            {`{"tiers":{"middle":["writer"]}}`, "tiers.middle", "not a model alias"},
		"unknown provider":         {`{"models":{"w":{"provider":"nobody","model":"m"}}}`, "models.w", `unknown provider "nobody"`},
		"tier through a bad alias": {`{"models":{"w":{"provider":"nobody","model":"m"}},"tiers":{"low":["w"]}}`, "tiers.low", `unknown provider "nobody"`},
		"no provider":              {`{"models":{"w":{"provider":"","model":"m"}}}`, "models.w", "provider is required"},
		"model and pattern":        {`{"models":{"w":{"provider":"openai","model":"m","model_pattern":"m*"}}}`, "models.w", "exactly one"},
		"bad pattern":              {`{"models":{"w":{"provider":"openai","model_pattern":"m["}}}`, "models.w", "invalid model_pattern"},
		"another kind":             {`{"models":{"w":{"provider":"openai","model":"m","kind":"embedder"}}}`, "models.w", "only chat"},
		"decision model in a tier": {`{"tiers":{"low":["judge"]}}`, "tiers.low", "kind: decision"},
		"replacing a decision":     {`{"models":{"judge":{"provider":"openai","model":"m"}}}`, "models.judge", "kind: decision"},
		"unknown tier":             {`{"tiers":{"huge":["cheap"]}}`, "tiers.huge", "low, middle, high"},
		"empty list":               {`{"tiers":{"low":[]}}`, "tiers.low", "empty"},
		"hiding default":           {`{"hide":{"user_tiers":["default"]}}`, "user_tiers.default", "cannot be hidden"},
		"hiding a used alias":      {`{"hide":{"models":["sonnet"]}}`, "tiers.middle", `alias "sonnet"`},
		"set and hidden":           {`{"tiers":{"low":["cheap"]},"hide":{"tiers":["low"]}}`, "tiers.low", "both"},
		"pattern as default":       {`{"defaults":{"model":"newest"}}`, "defaults", "pattern"},
		"default with no provider": {`{"defaults":{"model":"some-model"}}`, "defaults", "name its provider"},
		"provider only":            {`{"defaults":{"provider":"openai"}}`, "defaults", "needs a model"},
		"negative price":           {`{"pricing":{"models":{"openai/m":{"input":-1}}}}`, "pricing.openai/m", "negative"},
		"price of an alias":        {`{"pricing":{"models":{"sonnet":{"input":1}}}}`, "pricing.sonnet", "provider/model"},
		"price currency":           {`{"pricing":{"models":{"openai/m":{"currency":"dollars"}}}}`, "pricing.openai/m", "currency"},
		"retry bound":              {`{"user_tiers":{"free":{"retry_attempts":9}}}`, "user_tiers.free.retry_attempts", "between"},
		"priority":                 {`{"provider_priority":["nobody"]}`, "provider_priority", "unknown provider"},
	} {
		e := Build(base(), nil, layer(t, tc.doc), DefaultPolicy())
		found := false
		for _, p := range Caused(e, Build(base(), nil, nil, DefaultPolicy())) {
			found = found || p.Path == tc.path && strings.Contains(p.Message, tc.says)
		}
		if !found {
			t.Errorf("%s: no problem at %s saying %q; got:\n%s", name, tc.path, tc.says, problemText(e))
		}
	}
}

// RFC IU §6.3: whether an agent runs as code is decided by the provider it
// resolves to, so no tenant layer may reach a code provider, by any route.
func TestBuild_ATenantCannotReachCode(t *testing.T) {
	for name, doc := range map[string]string{
		"an alias onto code-js":            `{"models":{"w":{"provider":"code-js","model":"m"}}}`,
		"an alias onto a declared one":     `{"models":{"w":{"provider":"script","model":"m"}}}`,
		"a pattern onto it":                `{"models":{"w":{"provider":"script","model_pattern":"*"}}}`,
		"a tier entry":                     `{"tiers":{"low":[{"provider":"script","model":"m"}]}}`,
		"a tier entry by the operator's":   `{"tiers":{"low":["robot"]}}`,
		"a user tier entry":                `{"user_tiers":{"free":{"tiers":{"low":["robot"]}}}}`,
		"the default":                      `{"defaults":{"provider":"script","model":"m"}}`,
		"the default by alias":             `{"defaults":{"model":"robot"}}`,
		"replacing the operator's alias":   `{"models":{"robot":{"provider":"openai","model":"m"}}}`,
		"hiding it":                        `{"hide":{"models":["robot"]}}`,
		"the mock provider":                `{"tiers":{"low":[{"provider":"mock","model":"m"}]}}`,
		"the operator's dev OAuth session": `{"tiers":{"low":[{"provider":"anthropic-oauth-dev","model":"m"}]}}`,
	} {
		l := layer(t, doc)
		if e := Build(base(), nil, l, DefaultPolicy()); len(e.Problems()) == 0 {
			t.Errorf("%s: a tenant layer was accepted", name)
		}
	}
	if p := problemText(Build(base(), layer(t, `{"models":{"w":{"provider":"script","model":"m"}}}`), nil, DefaultPolicy())); p != "" {
		t.Errorf("the operator's own layer may name it; got %s", p)
	}
}

func TestBuild_PolicyHoldsTheTenantLayerOnly(t *testing.T) {
	pol := DefaultPolicy()
	pol.Providers, pol.Models = []string{"anthropic", "deepseek"}, []string{"claude-*", "deepseek/*"}
	for doc, ok := range map[string]bool{
		`{"tiers":{"low":["sonnet"]}}`:                                                  true,
		`{"tiers":{"low":[{"provider":"deepseek","model":"anything/x"}]}}`:              true,
		`{"tiers":{"low":[{"provider":"openai","model":"claude-x"}]}}`:                  false,
		`{"tiers":{"low":[{"provider":"anthropic","model":"other"}]}}`:                  false,
		`{"models":{"w":{"provider":"anthropic","model_pattern":"claude-*"}}}`:          true,
		`{"models":{"w":{"provider":"anthropic","model_pattern":"claude-big-*"}}}`:      false,
		`{"tiers":{"low":["newest"]}}`:                                                  true,
		`{"tiers":{"low":[{"provider":"openai","model":"sonnet"}]}}`:                    false,
		`{"user_tiers":{"free":{"tiers":{"low":[{"provider":"openai","model":"m"}]}}}}`: false,
		`{"defaults":{"provider":"openai","model":"m"}}`:                                false,
	} {
		if got := problemText(Build(base(), nil, layer(t, doc), pol)); (got == "") != ok {
			t.Errorf("tenant %s: allowed %v, want %v (%s)", doc, got == "", ok, got)
		}
		if got := problemText(Build(base(), layer(t, doc), nil, pol)); got != "" {
			t.Errorf("deployment %s: the tenant policy was applied: %s", doc, got)
		}
	}
}

// RFC IU Q6: an entry the operator breaks later fails the runs that need it,
// with the reason, and no others.
func TestBuild_ALaterYAMLChangeBreaksOnlyWhatUsesIt(t *testing.T) {
	c := base()
	l := layer(t, `{"tiers":{"middle":["cheap"]},"user_tiers":{"free":{"tiers":{"low":["sonnet"]}}}}`)
	delete(c.Models, "cheap")
	c.Tiers["low"] = []config.TierCandidate{{Model: "sonnet"}}
	c.UserTiers["free"].Tiers["middle"][0] = config.TierCandidate{Model: "sonnet"}
	c.UserTiers["free"].Tiers["high"][0] = config.TierCandidate{Model: "sonnet"}
	e := Build(c, nil, l, DefaultPolicy())
	if err := e.TierProblem("default", "middle"); err == nil || !strings.Contains(err.Error(), `"cheap"`) {
		t.Errorf("middle: %v; want the missing alias named", err)
	}
	for _, q := range [][2]string{{"default", "low"}, {"free", "low"}, {"free", "middle"}, {"", "low"}} {
		if err := e.TierProblem(q[0], q[1]); err != nil {
			t.Errorf("%v: %v; it does not use the alias", q, err)
		}
	}
}

func TestCaused_LeavesOutWhatTheLayerDidNotBreak(t *testing.T) {
	dep := layer(t, `{"tiers":{"high":["gone"]}}`)
	without := Build(base(), dep, nil, DefaultPolicy())
	if len(without.Problems()) != 1 {
		t.Fatalf("setup: %s", problemText(without))
	}
	if got := Caused(Build(base(), dep, layer(t, `{"tiers":{"low":["cheap"]}}`), DefaultPolicy()), without); len(got) != 0 {
		t.Errorf("a tenant answers for the operator's broken tier: %v", got)
	}
	if got := Caused(Build(base(), dep, layer(t, `{"tiers":{"low":["gone"]}}`), DefaultPolicy()), without); len(got) != 1 || got[0].Path != "tiers.low" {
		t.Errorf("caused = %v, want tiers.low", got)
	}
}

func TestPricing_ANewDefaultCurrencyDoesNotRereadOldPrices(t *testing.T) {
	e := Build(base(), layer(t, `{"pricing":{"currency":"EUR","models":{"openai/m":{"input":1}}}}`), nil, DefaultPolicy())
	for _, tc := range []struct{ p, m, want string }{{"anthropic", "claude-sonnet", "USD"}, {"openai", "m", "EUR"}} {
		if _, cur, ok := e.Config.Pricing.Cost(tc.p, tc.m, config.TokenCounts{Input: 1}); !ok || cur != tc.want {
			t.Errorf("%s/%s is priced in %s, want %s", tc.p, tc.m, cur, tc.want)
		}
	}
}

func TestPatch_NullTakesAnEntryOutOfTheLayer(t *testing.T) {
	cur := []byte(`{"models":{"a":{"provider":"openai","model":"m"},"b":{"provider":"openai","model":"n"}},"pricing":{"models":{"openai/m":{"input":0.1234567890123}}}}`)
	l, body, err := Patch(cur, []byte(`{"models":{"a":null,"c":{"provider":"openai","model":"o"}},"tiers":{"low":["c"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := l.Models["a"]; ok || len(l.Models) != 2 || l.Tiers["low"][0].Model != "c" {
		t.Errorf("layer = %+v", l)
	}
	if !strings.Contains(string(body), "0.1234567890123") {
		t.Errorf("a price the patch does not name was rounded: %s", body)
	}
	again, body2, err := Patch(body, []byte(`{}`))
	if err != nil || string(body2) != string(body) || !reflect.DeepEqual(again, l) {
		t.Errorf("an empty patch changed the document: %v\n%s\n%s", err, body, body2)
	}
	if l, body, err = Patch(body, []byte(`{"models":null,"pricing":null,"tiers":null}`)); err != nil || !l.Empty() || string(body) != "{}" {
		t.Errorf("everything taken out = %s, %v", body, err)
	}
}

func TestDecode_RefusesWhatIsNotALayer(t *testing.T) {
	for _, doc := range []string{``, `[]`, `{"tier":{}}`, `{"tiers":{"low":[{"provider":"a","modle":"b"}]}}`, `{} {}`, `{"tiers":{"low":[3]}}`,
		`{"models":{"a":"` + strings.Repeat("x", MaxLayerBytes) + `"}}`} {
		if _, err := Decode([]byte(doc)); err == nil {
			t.Errorf("accepted %.60s", doc)
		}
	}
	for _, p := range []string{`null`, `[]`, `{"tiers":3}`, `{} {}`} {
		if _, _, err := Patch(nil, []byte(p)); err == nil {
			t.Errorf("patch %s was accepted", p)
		}
	}
}

func TestCandidate_KeepsTheFormItWasWrittenIn(t *testing.T) {
	const doc = `["writer",{"provider":"openai","model":"m"}]`
	var list []Candidate
	if err := json.Unmarshal([]byte(doc), &list); err != nil {
		t.Fatal(err)
	}
	if out, _ := json.Marshal(list); string(out) != doc {
		t.Errorf("round trip = %s", out)
	}
}

// A field added to the operator's price or tier must be added to the layer
// too, or a tenant silently cannot set it.
func TestLayer_CoversEveryFieldOfTheConfigItMirrors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		theirs, ours any
		except       map[string]bool
	}{
		{"price", config.ModelPrice{}, Price{}, nil},
		{"user tier", config.UserTier{}, UserTier{}, nil},
		{"alias", config.ModelRef{}, Alias{}, map[string]bool{"License": true}}, // informational, for speech voices
		{"defaults", config.Defaults{}, Defaults{}, nil},
	} {
		theirs, ours := reflect.TypeOf(tc.theirs), reflect.TypeOf(tc.ours)
		for i := range theirs.NumField() {
			f := theirs.Field(i)
			if _, ok := ours.FieldByName(f.Name); !ok && !tc.except[f.Name] {
				t.Errorf("%s: config has %s and the layer does not", tc.name, f.Name)
			}
		}
	}
}
