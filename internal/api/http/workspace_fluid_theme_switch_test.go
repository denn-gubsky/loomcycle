package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC HM Amendment 4 (§A4.5, D19): the person's theme switch in the intake.
// A tap is checked against the switch and the stored design, the theme is
// stored by compare-and-set with set_by person after the link's gates, and
// the event is published on input as the person's, waking nothing.

const switchIntakeTree = `{"rev":2,"root":{"id":"s1","type":"screen","children":[
  {"id":"look","type":"theme_switch","label":"Theme","themes":["auto","light","dark","sepia"]}
]}}`

func (f *exposureFixture) storedDesign(t *testing.T) *fluid.DesignState {
	t.Helper()
	live, err := f.st.WorkspaceExposureListByWorkspace(context.Background(), "acme", "ws_1")
	if err != nil || len(live) != 1 {
		t.Fatalf("exposures: %+v, %v", live, err)
	}
	if live[0].FluidDesign == nil {
		return nil
	}
	d, err := fluid.ParseDesignState([]byte(*live[0].FluidDesign))
	if err != nil {
		t.Fatal(err)
	}
	return &d
}

func TestFluidSurface_AThemeSwitchTapStoresThePersonsThemeAndTellsTheAgent(t *testing.T) {
	f := surfaceExposureOf(t, true, switchIntakeTree, `{"from": "app", "wake": true}`)
	f.setDesign(t, nil, fluid.DesignSelection{System: "paper", Theme: "light"}, 1)

	w := f.postAs(alice, intakeEvent, "application/json", `{"node":"look","name":"theme","value":"sepia"}`)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"theme":"applied"`) {
		t.Fatalf("a tap: %d %s", w.Code, w.Body)
	}
	if d := f.storedDesign(t); d == nil || d.Theme != "sepia" || d.SetBy != fluid.SetByPerson || d.Rev != 2 || d.System != "paper" {
		t.Fatalf("stored design = %+v", d)
	}
	in := f.surfaceMessages(t, fluid.ChannelInput)
	if len(in) != 1 {
		t.Fatalf("input = %d messages, want the tap", len(in))
	}
	var m fluid.Message
	if err := json.Unmarshal(in[0].Payload, &m); err != nil || m.Kind != fluid.KindEvent || m.Node != "look" || m.Name != fluid.ThemeEvent ||
		string(m.Value) != `"sepia"` || m.Label != "Theme" {
		t.Errorf("the input message = %s (%v)", in[0].Payload, err)
	}
	if in[0].PublishedByUserID != wsspec.PersonPublisher(alice.Subject) {
		t.Errorf("published by %q, want the person", in[0].PublishedByUserID)
	}
	if ev := f.surfaceMessages(t, fluid.ChannelEvents); len(ev) != 0 {
		t.Errorf("a theme tap woke the agent: %d events", len(ev))
	}
}

// What no tap of the switch could send is refused before anything is
// written: a theme the switch does not list, one the design lacks, any
// theme while the surface has no design, and the event on another node.
func TestFluidSurface_AThemeSwitchRefusesWhatTheSwitchAndDesignDoNotHave(t *testing.T) {
	f := surfaceExposureOf(t, true, switchIntakeTree, `{"from": "app", "wake": true}`)
	// No design yet.
	if w := f.postAs(alice, intakeEvent, "application/json", `{"node":"look","name":"theme","value":"dark"}`); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "no design") {
		t.Errorf("a tap with no design: %d %s", w.Code, w.Body)
	}
	// slate has no sepia; midnight is not the switch's.
	f.setDesign(t, nil, fluid.DesignSelection{System: "slate", Theme: "light"}, 1)
	for _, body := range []string{
		`{"node":"look","name":"theme","value":"sepia"}`,
		`{"node":"look","name":"theme","value":"midnight"}`,
		`{"node":"look","name":"theme","value":7}`,
		`{"node":"look","name":"press"}`,
		`{"node":"s1","name":"theme","value":"dark"}`,
	} {
		if w := f.postAs(alice, intakeEvent, "application/json", body); w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s, want 422", body, w.Code, w.Body)
		}
	}
	if d := f.storedDesign(t); d == nil || d.Theme != "light" || d.Rev != 1 || d.SetBy != fluid.SetByAgent {
		t.Errorf("a refused tap wrote the design: %+v", d)
	}
	if in := f.surfaceMessages(t, fluid.ChannelInput); len(in) != 0 {
		t.Errorf("a refused tap was published: %d", len(in))
	}
}

// movingDesigns moves the stored design to the agent's own next revision
// before the person's compare-and-set, as an agent's op=theme landing in
// between would.
type movingDesigns struct {
	fluidTreeWriter
	st    fluidDesignWriter
	agent string
}

func (m *movingDesigns) WorkspaceExposureSetDesign(ctx context.Context, tenantID, id string, from, to *string) (bool, error) {
	if ok, err := m.st.WorkspaceExposureSetDesign(ctx, tenantID, id, from, &m.agent); err != nil || !ok {
		return ok, err
	}
	return m.st.WorkspaceExposureSetDesign(ctx, tenantID, id, from, to)
}

// A pick that loses the compare-and-set to the agent's own change is
// skipped: the agent's design stands, the event is still the person's, and
// the page is told so, to go back to the stored theme.
func TestFluidSurface_AThemePickLosesToTheAgentsChange(t *testing.T) {
	f := surfaceExposureOf(t, false, switchIntakeTree, `{"from": "app", "wake": true}`)
	f.setDesign(t, nil, fluid.DesignSelection{System: "paper", Theme: "light"}, 1)
	agent, _ := fluid.ResolveDesign(fluid.DesignSelection{System: "paper", Theme: "dark"})
	agent.Rev = 2
	b, _ := json.Marshal(agent)
	bus := channels.NewBus()
	srv := &Server{}
	srv.SetFluidIntake(workspacelink.NewHandler(f.st, &channels.StorePublisher{Store: f.st, Bus: bus}, bus, 60),
		&movingDesigns{fluidTreeWriter: f.st, st: f.st, agent: string(b)}, fluid.Limits{})
	f.fluid = srv.fluidSurface
	f.rebuild()

	w := f.postAs(alice, intakeEvent, "application/json", `{"node":"look","name":"theme","value":"sepia"}`)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"theme":"skipped"`) {
		t.Fatalf("a tap: %d %s", w.Code, w.Body)
	}
	if d := f.storedDesign(t); d == nil || d.Theme != "dark" || d.SetBy != fluid.SetByAgent || d.Rev != 2 {
		t.Errorf("stored design = %+v, want the agent's", d)
	}
	if in := f.surfaceMessages(t, fluid.ChannelInput); len(in) != 1 {
		t.Errorf("input = %d, want the tap", len(in))
	}
}
