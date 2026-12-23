package modelconfig

import (
	"encoding/json"
	"fmt"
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
	// Hiding an alias that no tier uses breaks nothing, so it can be saved.
	if p := problemText(e); p != "" {
		t.Errorf("problems: %s", p)
	}
	if err := e.ModelProblem("", "newest"); err == nil || !strings.Contains(err.Error(), "hides") {
		t.Errorf("ModelProblem(newest) = %v", err)
	}
	if err := e.ModelProblem("", "sonnet"); err != nil {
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
		{"alias", config.ModelRef{}, Alias{}, map[string]bool{"License": true, "Stored": true, "Was": true}}, // License is informational; the others are set by the merge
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

// Whether an agent is code is the operator's decision, so a tenant may not
// touch an entry that makes it so. Each case names the reason, so it cannot
// pass because of some other problem.
func TestBuild_ATenantCannotChangeWhatRunsAsCode(t *testing.T) {
	c := base()
	c.Tiers["low"] = []config.TierCandidate{{Model: "cheap"}, {Model: "robot"}}
	c.Defaults = config.Defaults{Provider: "script", Model: "robot-1"}
	c.UserTiers["free"].Tiers["high"][0] = config.TierCandidate{Model: "robot"}
	for doc, path := range map[string]string{
		`{"models":{"robot":{"provider":"openai","model":"m"}}}`:      "models.robot",
		`{"hide":{"models":["robot"]}}`:                               "models.robot",
		`{"tiers":{"low":["cheap"]}}`:                                 "tiers.low",
		`{"hide":{"tiers":["low"]}}`:                                  "tiers.low",
		`{"user_tiers":{"free":{"tiers":{"high":["cheap"]}}}}`:        "user_tiers.free.tiers.high",
		`{"user_tiers":{"default":{"tiers":{"low":["cheap"]}}}}`:      "user_tiers.default.tiers.low",
		`{"hide":{"user_tiers":["free"]}}`:                            "user_tiers.free",
		`{"defaults":{"model":"cheap"}}`:                              "defaults",
		`{"provider_priority":["script"]}`:                            "provider_priority",
		`{"user_tiers":{"default":{"provider_priority":["script"]}}}`: "user_tiers.default.provider_priority",
	} {
		says := "runs agents as code"
		if strings.HasSuffix(path, "priority") {
			says = "cannot be used in a tenant"
		}
		var got string
		for _, p := range Build(c, nil, layer(t, doc), DefaultPolicy()).Problems() {
			if p.Path == path {
				got = p.Message
			}
		}
		if !strings.Contains(got, says) {
			t.Errorf("%s: %q at %s, want %q", doc, got, path, says)
		}
		if p := problemText(Build(c, layer(t, strings.Replace(doc, `"hide":{"models":["robot"]}`, `"defaults":{"model":"cheap"}`, 1)), nil, DefaultPolicy())); p != "" {
			t.Errorf("%s: the operator's own layer was refused: %s", doc, p)
		}
	}
	// The id alone makes an agent code, whatever driver the config gives it.
	c.Providers["code-js"] = config.ProviderConfig{Driver: "openai"}
	if p := problemText(Build(c, nil, layer(t, `{"tiers":{"middle":[{"provider":"code-js","model":"m"}]}}`), DefaultPolicy())); p == "" {
		t.Error("a tenant list may name the provider id code-js")
	}
}

// On a list that holds both, the order decides whether the agent is code.
func TestBuild_ATenantCannotReorderAListThatMayRunAsCode(t *testing.T) {
	mixed := []config.TierCandidate{{Model: "robot"}, {Model: "cheap"}}
	library, own := base(), base()
	library.Tiers["low"] = mixed
	own.UserTiers["free"].Tiers["high"] = mixed
	bare := base()
	bare.UserTiers["free"] = config.UserTier{Tiers: map[string][]config.TierCandidate{"high": mixed}}
	for _, tc := range []struct {
		name    string
		c       *config.Config
		doc     string
		refused bool
	}{
		{"the library's order", library, `{"provider_priority":["deepseek"]}`, true},
		{"a user tier on the library's list", library, `{"user_tiers":{"free":{"provider_priority":["deepseek"]}}}`, true},
		{"a new user tier", library, `{"user_tiers":{"trial":{"provider_priority":["deepseek"]}}}`, true},
		{"a user tier's own list", own, `{"user_tiers":{"free":{"provider_priority":["deepseek"]}}}`, true},
		{"its own list in the library's order", bare, `{"provider_priority":["deepseek"]}`, true},
		{"its own list in its own order", own, `{"provider_priority":["deepseek"]}`, false},
		{"another user tier", own, `{"user_tiers":{"default":{"provider_priority":["deepseek"]}}}`, false},
	} {
		p := problemText(Build(tc.c, nil, layer(t, tc.doc), DefaultPolicy()))
		if refused := strings.Contains(p, "provider_priority: the operator's configuration here runs agents as code"); refused != tc.refused {
			t.Errorf("%s: refused %v, want %v (%s)", tc.name, refused, tc.refused, p)
		}
		if p := problemText(Build(tc.c, layer(t, tc.doc), nil, DefaultPolicy())); p != "" {
			t.Errorf("%s: the operator's own layer was refused: %s", tc.name, p)
		}
	}
}

func TestBuild_AStoredAliasDoesNotChangeAPairWithItsOwnProvider(t *testing.T) {
	c := base()
	c.Tiers["low"] = []config.TierCandidate{{Provider: "anthropic", Model: "claude-haiku"}, {Provider: "anthropic", Model: "sonnet"}}
	pol := DefaultPolicy()
	pol.Models = []string{"claude-haiku", "claude-sonnet", "openai/*"}
	e := Build(c, layer(t, `{"models":{"sonnet":{"provider":"openai","model":"gpt-dep"}}}`),
		layer(t, `{"models":{"claude-haiku":{"provider":"openai","model":"claude-opus"},"sonnet":{"provider":"openai","model":"gpt-ten"}}}`), pol)
	if p := problemText(e); p != "" {
		t.Fatal(p)
	}
	for _, tc := range []struct{ p, m, wantP, wantM string }{
		{"anthropic", "claude-haiku", "anthropic", "claude-haiku"}, // a model's own name
		{"anthropic", "sonnet", "anthropic", "claude-sonnet"},      // the operator's alias
		{"", "claude-haiku", "openai", "claude-opus"},
		{"", "sonnet", "openai", "gpt-ten"},
	} {
		if p, m, _ := config.ExpandModelAlias(e.Config.Models, tc.p, tc.m); p != tc.wantP || m != tc.wantM {
			t.Errorf("%s/%s runs as %s/%s, want %s/%s", tc.p, tc.m, p, m, tc.wantP, tc.wantM)
		}
		// An agent's pin goes the same way.
		if p, m, _, err := e.Config.ResolveAgentDefModel("ag", config.AgentDef{Provider: tc.p, Model: tc.m}); err != nil || p != tc.wantP || m != tc.wantM {
			t.Errorf("a pin of %s/%s runs as %s/%s (%v)", tc.p, tc.m, p, m, err)
		}
	}
}

func TestBuild_AProviderPriorityIsHeldToThePolicy(t *testing.T) {
	pol := DefaultPolicy()
	pol.Providers = []string{"deepseek"}
	for doc, path := range map[string]string{
		`{"provider_priority":["deepseek","anthropic"]}`:              `provider_priority: entry 2`,
		`{"user_tiers":{"free":{"provider_priority":["anthropic"]}}}`: `user_tiers.free.provider_priority: entry 1`,
	} {
		if p := problemText(Build(base(), nil, layer(t, doc), pol)); !strings.HasPrefix(p, path) {
			t.Errorf("%s: %q, want %q", doc, p, path)
		}
	}
	if p := problemText(Build(base(), nil, layer(t, `{"provider_priority":["deepseek"]}`), pol)); p != "" {
		t.Errorf("an allowed order was refused: %s", p)
	}
}

// The operator removed a provider that its own stored layer still names.
func TestBuild_ALaterLayerRepairsOrAnswersForItsOwnEntry(t *testing.T) {
	dep := layer(t, `{"models":{"w":{"provider":"gone","model":"m"}},"tiers":{"low":[{"provider":"gone","model":"m"}]},
	  "user_tiers":{"free":{"provider_priority":["gone"],"tiers":{"middle":[{"provider":"gone","model":"m"}]}}},
	  "provider_priority":["gone"],"defaults":{"provider":"gone","model":"m"}}`)
	without := Build(base(), dep, nil, DefaultPolicy())
	if n := len(without.Problems()); n != 6 {
		t.Fatalf("setup: %d problems\n%s", n, problemText(without))
	}
	repair := layer(t, `{"models":{"w":{"provider":"openai","model":"m"}},"tiers":{"low":["w"]},
	  "user_tiers":{"free":{"provider_priority":["openai"],"tiers":{"middle":["w"]}}},
	  "provider_priority":["openai"],"defaults":{"model":"w"}}`)
	if p := problemText(Build(base(), dep, repair, DefaultPolicy())); p != "" {
		t.Errorf("replaced entries are still broken:\n%s", p)
	}
	if e := Build(base(), dep, layer(t, `{"hide":{"tiers":["low"],"user_tiers":["free"],"models":["w"]}}`), DefaultPolicy()); len(e.Problems()) != 2 {
		t.Errorf("hidden entries are still broken:\n%s", problemText(e))
	}
	e := Build(base(), dep, layer(t, `{"tiers":{"low":[{"provider":"script","model":"m"}]}}`), DefaultPolicy())
	if got := Caused(e, without); len(got) != 1 || got[0].Path != "tiers.low" {
		t.Errorf("caused = %v: the operator's broken tier hides the tenant's own mistake", got)
	}
}

func TestTierProblem_AsksOnlyAboutTheOrderThatIsUsed(t *testing.T) {
	dep := layer(t, `{"provider_priority":["gone"],"user_tiers":{"free":{"provider_priority":["gone"]}}}`)
	e := Build(base(), dep, layer(t, `{"tiers":{"low":["cheap"]},"user_tiers":{"free":{"tiers":{"middle":["cheap"]}},"trial":{"fallback_on_error":true}}}`), DefaultPolicy())
	for _, tc := range []struct {
		userTier, tier string
		broken         bool
	}{
		{"trial", "low", false},      // the list decides
		{"trial", "middle", true},    // the library's order
		{"default", "middle", false}, // its own order
		{"", "middle", false},
		{"free", "middle", false}, // its own list decides
		{"free", "low", true},     // its order limits the library's list
	} {
		if err := e.TierProblem(tc.userTier, tc.tier); (err != nil) != tc.broken {
			t.Errorf("%q %s: %v, want broken %v", tc.userTier, tc.tier, err, tc.broken)
		}
	}
	if !e.UserTierAnyProvider("trial") || e.UserTierAnyProvider("free") {
		t.Error("only a user tier a stored layer made limits no provider by naming none")
	}
}

func TestBuild_AnAliasWithNoProviderCannotRunAlone(t *testing.T) {
	c := base()
	c.Models["bare"] = config.ModelRef{Model: "m"}
	if p := problemText(Build(c, nil, layer(t, `{"tiers":{"low":["bare"]}}`), DefaultPolicy())); !strings.Contains(p, "names no provider") {
		t.Errorf("problems = %q", p)
	}
	if p := problemText(Build(c, nil, layer(t, `{"tiers":{"low":[{"provider":"openai","model":"bare"}]}}`), DefaultPolicy())); p != "" {
		t.Errorf("beside a provider: %s", p)
	}
}

func TestPricing_CurrencyRules(t *testing.T) {
	c := base()
	c.Pricing.Currency = "EUR"
	e := Build(c, nil, layer(t, `{"pricing":{"models":{"openai/m":{"input":1}}}}`), DefaultPolicy())
	if _, cur, ok := e.TenantPricing.Cost("openai", "m", config.TokenCounts{Input: 1}); !ok || cur != "EUR" {
		t.Errorf("a tenant price with no currency is in %q, want the operator's EUR", cur)
	}
	// Money limits on media are amounts in the operator's default currency.
	c.Media = &config.MediaConfig{Profiles: map[string]config.MediaProfile{"p": {}}}
	c.Models["draw"] = config.ModelRef{Provider: "openai", Model: "img", Kind: config.ModelKindImageGenerator}
	for doc, ok := range map[string]bool{
		`{"pricing":{"currency":"USD"}}`:                                   false,
		`{"pricing":{"currency":"EUR"}}`:                                   true,
		`{"pricing":{"models":{"openai/img":{"currency":"USD"}}}}`:         false,
		`{"pricing":{"models":{"openai/m":{"input":1,"currency":"USD"}}}}`: true,
	} {
		if p := problemText(Build(c, layer(t, doc), nil, DefaultPolicy())); (p == "") != ok {
			t.Errorf("%s: %q, want allowed %v", doc, p, ok)
		}
	}
}

func TestPatch_RefusesWhatWouldBeLostWithoutAWord(t *testing.T) {
	cur := []byte(`{"models":{"a":{"provider":"openai","model":"m"}},"tiers":{"low":["a"]},"hide":{"models":["x"]}}`)
	for _, p := range []string{
		`{"Tiers":{"low":["b"]}}`, `{"Models":{"a":null}}`, `{"Tiers":null}`, `{"models":{"a":{"Model":"n"}}}`,
		`{"tiers":{"low":[{"provider":"openai","Model":"n"}]}}`, `{"user_tiers":{"free":{"Tiers":{}}}}`,
		`{"provider_priority":[]}`, `{"user_tiers":{"free":{"provider_priority":[]}}}`,
	} {
		if _, body, err := Patch(cur, []byte(p)); err == nil {
			t.Errorf("%s was accepted as %s", p, body)
		}
	}
	// A name the author chose is not a field, whatever its case.
	if l, _, err := Patch(cur, []byte(`{"models":{"Model":{"provider":"openai","model":"n"}}}`)); err != nil || l.Models["Model"].Model != "n" {
		t.Errorf("an alias named Model: %v", err)
	}
	if l, body, err := Patch([]byte(`{"hide":{"models":["x"]}}`), []byte(`{"hide":{"models":null}}`)); err != nil || !l.Empty() || string(body) != "{}" {
		t.Errorf("an emptied block stays as %s, %v", body, err)
	}
	// Written out in full, these numbers take three times the room.
	var b strings.Builder
	b.WriteString(`{"pricing":{"models":{`)
	for i := range 900 {
		fmt.Fprintf(&b, `"openai/%s%d":{"input":1e20,"output":1e20,"cache_read":1e20,"cache_write":1e20},`, strings.Repeat("m", 180), i)
	}
	b.WriteString(`"openai/z":{}}}}`)
	if _, body, err := Patch(nil, []byte(b.String())); err == nil {
		t.Errorf("a %d byte patch was stored as %d bytes, over what Decode reads", b.Len(), len(body))
	}
}

// A layer that also retargets or hides the alias of a code provider does not
// make the lists that name it look like lists of models.
func TestBuild_ATenantCannotTakeACodeListByMovingItsAliasToo(t *testing.T) {
	c := base()
	c.Tiers["low"] = []config.TierCandidate{{Model: "robot"}}
	c.UserTiers["free"].Tiers["high"] = []config.TierCandidate{{Model: "robot"}}
	c.Tiers["high"] = []config.TierCandidate{{Model: "robot"}}
	for _, alias := range []string{`"models":{"robot":{"provider":"openai","model":"m"}}`, `"hide":{"models":["robot"]}`} {
		e := Build(c, nil, layer(t, `{`+alias+`,"tiers":{"low":["cheap"]},"user_tiers":{"free":{"tiers":{"high":["cheap"]}}}}`), DefaultPolicy())
		if err := e.TierProblem("", "low"); err == nil {
			t.Errorf("%s: the library's code tier was taken: %v", alias, e.Config.Tiers["low"])
		}
		if err := e.TierProblem("free", "high"); err == nil {
			t.Errorf("%s: a user tier's code list was taken", alias)
		}
	}
	// Nor by replacing the library's list and the user tier's in one layer.
	e := Build(c, nil, layer(t, `{"tiers":{"low":["cheap"]},"user_tiers":{"default":{"tiers":{"low":["cheap"]}}}}`), DefaultPolicy())
	if err := e.TierProblem("", "low"); err == nil {
		t.Error("the default user tier left the library's code list")
	}
}

// What the operator hid was code too: an agent that names it stays stopped.
func TestBuild_ATenantCannotBringAHiddenCodeNameBackAsAModel(t *testing.T) {
	c := base()
	c.Tiers["low"] = []config.TierCandidate{{Model: "robot"}}
	c.UserTiers["ops"] = config.UserTier{Tiers: map[string][]config.TierCandidate{"high": {{Model: "robot"}}}}
	dep := layer(t, `{"hide":{"models":["robot"],"tiers":["low"],"user_tiers":["ops"]}}`)
	e := Build(c, dep, layer(t, `{"models":{"robot":{"provider":"openai","model":"m"}},"tiers":{"low":["cheap"]},
		"user_tiers":{"ops":{"tiers":{"high":["cheap"],"low":["cheap"]}}}}`), DefaultPolicy())
	for what, err := range map[string]error{
		"the alias": e.ModelProblem("", "robot"), "the tier": e.TierProblem("", "low"),
		"the user tier": e.TierProblem("ops", "high"), "the tier, in a user tier": e.TierProblem("ops", "low"),
	} {
		if err == nil || !strings.Contains(err.Error(), "runs agents as code") {
			t.Errorf("%s came back as a model: %v", what, err)
		}
	}
	// Bringing the user tier back without its code list is no way round it: the
	// tier would then run the library's.
	e = Build(c, dep, layer(t, `{"user_tiers":{"ops":{"tiers":{"middle":["cheap"]}}},"tiers":{"high":["cheap"]}}`), DefaultPolicy())
	if err := e.TierProblem("ops", "high"); err == nil || !strings.Contains(err.Error(), "runs agents as code") {
		t.Errorf("a code list left out of the user tier brought back: %v", err)
	}
	if err := e.TierProblem("ops", "middle"); err != nil {
		t.Errorf("a tier that never ran code: %v", err)
	}
}

func TestBuild_AnAliasBroughtBackKeepsItsMeaningBesideAProvider(t *testing.T) {
	e := Build(base(), layer(t, `{"hide":{"models":["sonnet"]},"tiers":{"middle":["cheap"]}}`),
		layer(t, `{"models":{"sonnet":{"provider":"openai","model":"gpt"}}}`), DefaultPolicy())
	if p, m, _ := config.ExpandModelAlias(e.Config.Models, "anthropic", "sonnet"); p != "anthropic" || m != "claude-sonnet" {
		t.Errorf("anthropic/sonnet runs as %s/%s, want the operator's meaning", p, m)
	}
}

// A stored alias means nothing beside a provider, so hiding it does not either.
func TestBuild_HidingAStoredAliasLeavesPairsThatNeverUsedIt(t *testing.T) {
	c := base()
	c.Tiers["low"] = []config.TierCandidate{{Provider: "anthropic", Model: "claude-x"}, {Provider: "anthropic", Model: "sonnet"}}
	dep := layer(t, `{"models":{"claude-x":{"provider":"openai","model":"gpt"}}}`)
	e := Build(c, dep, layer(t, `{"hide":{"models":["claude-x"]}}`), DefaultPolicy())
	if err := e.TierProblem("", "low"); err != nil {
		t.Errorf("a list naming the model claude-x: %v", err)
	}
	if err := e.ModelProblem("anthropic", "claude-x"); err != nil {
		t.Errorf("a pin of the model claude-x: %v", err)
	}
	if err := e.ModelProblem("", "claude-x"); err == nil {
		t.Error("the hidden alias still resolves on its own")
	}
	// The YAML's alias has its meaning beside a provider too.
	e = Build(c, nil, layer(t, `{"hide":{"models":["sonnet"]}}`), DefaultPolicy())
	if e.ModelProblem("anthropic", "sonnet") == nil || e.TierProblem("", "low") == nil {
		t.Error("a pair that used the hidden alias runs on")
	}
}

// Fallback moves a run down its list after an error, so turning it on over a
// list that also names code can hand a prompt to it.
func TestBuild_ATenantCannotTurnFallbackOnOverCode(t *testing.T) {
	mixed := []config.TierCandidate{{Model: "cheap"}, {Model: "robot"}}
	doc := `{"user_tiers":{"free":{"fallback_on_error":true}}}`
	library, own := base(), base()
	library.Tiers["low"] = mixed
	own.UserTiers["free"].Tiers["high"] = mixed
	for name, c := range map[string]*config.Config{"the library's list": library, "its own list": own} {
		e := Build(c, nil, layer(t, doc), DefaultPolicy())
		if p := problemText(e); e.Config.UserTiers["free"].FallbackOnError || !strings.Contains(p, "fallback_on_error: the operator's configuration here runs agents as code") {
			t.Errorf("%s: fallback %v, problems %q", name, e.Config.UserTiers["free"].FallbackOnError, p)
		}
		if e := Build(c, layer(t, doc), nil, DefaultPolicy()); !e.Config.UserTiers["free"].FallbackOnError {
			t.Errorf("%s: the operator's own layer was refused", name)
		}
	}
	if e := Build(base(), nil, layer(t, doc), DefaultPolicy()); !e.Config.UserTiers["free"].FallbackOnError || len(e.Problems()) > 0 {
		t.Errorf("a list of models: %s", problemText(e))
	}
}

func audioBase() *config.Config {
	c := base()
	c.Models["voice"] = config.ModelRef{Provider: "openai", Model: "tts-1", Kind: config.ModelKindSynthesizer}
	c.Models["ears"] = config.ModelRef{Provider: "openai", Model: "whisper-1", Kind: config.ModelKindTranscriber}
	return c
}

func TestBuild_ASpeechAliasMayPointAtAnotherModelOfItsKind(t *testing.T) {
	doc := layer(t, `{"providers":{"gw":{"driver":"openai","base_url":"https://llm.acme.example/v1"}},
	  "models":{"voice":{"provider":"openai","model":"tts-1-hd","kind":"synthesizer"},"ears":{"provider":"gw","model":"whisper-xl","kind":"transcriber"}}}`)
	policy := DefaultPolicy()
	policy.OwnProviders = true
	e := Build(audioBase(), nil, doc, policy)
	if p := problemText(e); p != "" {
		t.Fatal(p)
	}
	if v, s := e.Config.Models["voice"], e.Config.Models["ears"]; v.Model != "tts-1-hd" || v.Kind != "synthesizer" || s.Provider != "gw" || s.Kind != "transcriber" {
		t.Errorf("voice %+v, ears %+v", v, s)
	}
	for name, tc := range map[string]struct{ doc, says string }{
		"no kind":           {`{"models":{"voice":{"provider":"openai","model":"tts-1-hd"}}}`, "give the new one that kind"},
		"another kind":      {`{"models":{"voice":{"provider":"openai","model":"w","kind":"transcriber"}}}`, "kind: synthesizer"},
		"a chat alias":      {`{"models":{"sonnet":{"provider":"openai","model":"tts-1","kind":"synthesizer"}}}`, "nothing would use it"},
		"a new alias":       {`{"models":{"voice2":{"provider":"openai","model":"tts-1","kind":"synthesizer"}}}`, "nothing would use it"},
		"another driver":    {`{"models":{"voice":{"provider":"anthropic","model":"m","kind":"synthesizer"}}}`, "openai driver"},
		"a pattern":         {`{"models":{"voice":{"provider":"openai","model_pattern":"tts*","kind":"synthesizer"}}}`, "must name its model"},
		"hidden":            {`{"hide":{"models":["voice"]}}`, "cannot be hidden"},
		"no model for chat": {`{"tiers":{"low":["voice"]}}`, "kind: synthesizer"},
	} {
		if p := problemText(Build(audioBase(), nil, layer(t, tc.doc), DefaultPolicy())); !strings.Contains(p, tc.says) {
			t.Errorf("%s: want %q, got %q", name, tc.says, p)
		}
	}
	narrow := DefaultPolicy()
	narrow.Models = []string{"gpt-*"}
	if p := problemText(Build(audioBase(), nil, layer(t, `{"models":{"voice":{"provider":"openai","model":"tts-1-hd","kind":"synthesizer"}}}`), narrow)); p == "" {
		t.Error("the policy's models do not limit a speech alias")
	}
	// The operator took the alias away: the entry says so and breaks no other.
	if err := Build(base(), nil, doc, policy).ModelProblem("", "ears"); err == nil {
		t.Error("an alias the operator no longer has is still usable")
	}
}
