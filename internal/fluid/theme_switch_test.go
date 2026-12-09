package fluid

import (
	"testing"
)

// RFC HM Amendment 4 P3: the person's theme switch and the per-node design
// choices.

const switchTree = `{"id":"s","type":"screen","children":[
  {"id":"look","type":"theme_switch","label":"Theme","themes":["auto","light","dark","sepia"]}
]}`

// A theme switch lists 2 to 8 distinct themes (names or auto), takes no
// "on" (its event is the core's) and binds nothing.
func TestParseNode_ThemeSwitchTakesOnlyItsThemes(t *testing.T) {
	mustNode(t, `{"id":"l","type":"theme_switch","themes":["light","dark"]}`)
	mustNode(t, `{"id":"l","type":"theme_switch","label":"Look","themes":["auto","contrast-light","x-1"]}`)
	for raw, want := range map[string]string{
		`{"id":"l","type":"theme_switch"}`:                                                         "needs themes",
		`{"id":"l","type":"theme_switch","themes":["light"]}`:                                      "needs themes",
		`{"id":"l","type":"theme_switch","themes":["a","b","c","d","e","f","g","h","i"]}`:          "needs themes",
		`{"id":"l","type":"theme_switch","themes":"light"}`:                                        "needs themes",
		`{"id":"l","type":"theme_switch","themes":["light","light"]}`:                              "listed twice",
		`{"id":"l","type":"theme_switch","themes":["light","Dark"]}`:                               `theme "Dark"`,
		`{"id":"l","type":"theme_switch","themes":["light","url(x)"]}`:                             `theme "url(x)"`,
		`{"id":"l","type":"theme_switch","themes":["light","dark"],"label":7}`:                     "label must be a string",
		`{"id":"l","type":"theme_switch","themes":["light","dark"],"on":{"change":{"event":"x"}}}`: "has no gesture",
		`{"id":"l","type":"theme_switch","themes":["light","dark"],"bind":"look"}`:                 "cannot bind",
	} {
		_, err := ParseNode([]byte(raw))
		wantInvalid(t, err, want)
	}
}

// The switch's one event is theme, on input (no wake), its value one of the
// switch's own themes; it goes nowhere else.
func TestCheckMessage_ThemeSwitchSendsItsThemeOnInputOnly(t *testing.T) {
	tr := rendered(t, switchTree)
	if ch, err := EventChannel(tr, "look", ThemeEvent); err != nil || ch != ChannelInput {
		t.Fatalf("EventChannel = %q, %v; want input", ch, err)
	}
	if err := CheckMessage(tr, ChannelInput, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"look","name":"theme","value":"sepia"}`)); err != nil {
		t.Errorf("a pick of a listed theme: %v", err)
	}
	if err := CheckMessage(tr, ChannelInput, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"look","name":"theme","value":"auto"}`)); err != nil {
		t.Errorf("a pick of auto: %v", err)
	}
	for raw, want := range map[string]string{
		`{"fluid":1,"kind":"event","rev":1,"node":"look","name":"theme","value":"night"}`: "not one of its themes",
		`{"fluid":1,"kind":"event","rev":1,"node":"look","name":"theme","value":3}`:       "sends a theme name",
		`{"fluid":1,"kind":"event","rev":1,"node":"look","name":"pick","value":"dark"}`:   "declares no event",
	} {
		wantInvalid(t, CheckMessage(tr, ChannelInput, []byte(raw)), want)
	}
	wantInvalid(t, CheckMessage(tr, ChannelEvents, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"look","name":"theme","value":"dark"}`)), "other channel")
	if HasReaction(tr, "look", ThemeEvent) {
		t.Error("a theme switch carries a prepared reaction")
	}
}

// The switch is held to the design: every theme it lists the design has (or
// auto), and with no design it is refused no_design.
func TestCheckThemeSwitches_HoldsTheTreeToTheDesign(t *testing.T) {
	tr := rendered(t, switchTree)
	paper, err := ResolveDesign(DesignSelection{System: "paper"})
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckThemeSwitches(tr, &paper); err != nil {
		t.Errorf("paper has sepia: %v", err)
	}
	slate, _ := ResolveDesign(DesignSelection{System: "slate"})
	if err := CheckThemeSwitches(tr, &slate); DesignErrorCode(err) != DesignCodeUnknownTheme {
		t.Errorf("slate has no sepia: %v", err)
	}
	if err := CheckThemeSwitches(tr, nil); DesignErrorCode(err) != DesignCodeNoDesign {
		t.Errorf("no design: %v", err)
	}
	if err := CheckThemeSwitches(rendered(t, `{"id":"s","type":"screen"}`), nil); err != nil {
		t.Errorf("a tree with no switch needs no design: %v", err)
	}
}

// The person's pick moves the design one revision up, set by the person;
// a theme the switch or the design lacks is refused, and a node that is no
// switch is refused.
func TestPersonTheme_SetsThePersonsPickOnly(t *testing.T) {
	tr := rendered(t, switchTree)
	d, _ := ResolveDesign(DesignSelection{System: "paper", Theme: "light"})
	next, err := PersonTheme(tr, "look", d, "sepia")
	if err != nil || next.Theme != "sepia" || next.SetBy != SetByPerson || next.Rev != d.Rev+1 {
		t.Fatalf("PersonTheme = %+v, %v", next, err)
	}
	if _, err := PersonTheme(tr, "look", d, "midnight"); DesignErrorCode(err) != DesignCodeUnknownTheme {
		t.Errorf("a theme the switch does not list: %v", err)
	}
	slate, _ := ResolveDesign(DesignSelection{System: "slate"})
	if _, err := PersonTheme(tr, "look", slate, "sepia"); DesignErrorCode(err) != DesignCodeUnknownTheme {
		t.Errorf("a theme the design lacks: %v", err)
	}
	if _, err := PersonTheme(tr, "s", d, "dark"); err == nil {
		t.Error("a node that is no theme switch set the theme")
	}
}

// The per-node choices of §A4.8 take only their lists, on the types they
// apply to; on other types they stay free props, as before.
func TestParseNode_DesignPropsTakeOnlyTheirLists(t *testing.T) {
	for _, raw := range []string{
		`{"id":"b","type":"button","label":"Go","variant":"danger","size":"lg"}`,
		`{"id":"c","type":"choice","value":1,"variant":"ghost","size":"sm"}`,
		`{"id":"h","type":"heading","text":"T","size":"lg"}`,
		`{"id":"x","type":"text","text":"T","size":"md"}`,
		`{"id":"st","type":"stack","gap":0,"pad":12}`,
		`{"id":"cd","type":"card","style":"raised","gap":2,"pad":3}`,
		`{"id":"l","type":"theme_switch","themes":["light","dark"],"size":"sm"}`,
		// Not a type the prop applies to: free, as it always was.
		`{"id":"im","type":"image","emoji":"x","size":"huge","style":"whatever"}`,
		`{"id":"x2","type":"x-dial","variant":"anything","gap":99}`,
	} {
		mustNode(t, raw)
	}
	for raw, want := range map[string]string{
		`{"id":"b","type":"button","label":"Go","variant":"loud"}`: "variant must be one of primary, secondary, ghost, danger",
		`{"id":"b","type":"button","label":"Go","size":"xl"}`:      "size must be one of sm, md, lg",
		`{"id":"h","type":"heading","text":"T","size":20}`:         "size must be one of",
		`{"id":"st","type":"stack","gap":13}`:                      "gap must be a whole number of steps, 0 to 12",
		`{"id":"st","type":"row","pad":-1}`:                        "pad must be",
		`{"id":"st","type":"grid","gap":1.5}`:                      "gap must be",
		`{"id":"st","type":"stack","gap":"8px"}`:                   "gap must be",
		`{"id":"cd","type":"card","style":"glass"}`:                "style must be one of flat, outlined, raised, filled",
	} {
		_, err := ParseNode([]byte(raw))
		wantInvalid(t, err, want)
	}
}
