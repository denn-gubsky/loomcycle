package http

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
)

// RFC HM Amendment 4 (§A4.10): the page's stream carries the surface's
// design beside its tree and data. A connect sends it after the data when
// one is stored and nothing when none is; a design change sends it again
// and neither a snapshot nor data. The frame carries what the core
// resolved, never what the agent wrote.

func (f *exposureFixture) setDesign(t *testing.T, from *string, sel fluid.DesignSelection, rev int) *string {
	t.Helper()
	d, err := fluid.ResolveDesign(sel)
	if err != nil {
		t.Fatal(err)
	}
	d.Rev = rev
	b, _ := json.Marshal(d)
	to := string(b)
	if ok, err := f.st.WorkspaceExposureSetDesign(context.Background(), "acme", testExposureID, from, &to); err != nil || !ok {
		t.Fatalf("set design: %v, %v", ok, err)
	}
	return &to
}

func TestFluidSurface_AConnectSendsTheDesignAfterTheData(t *testing.T) {
	f := surfaceExposure(t, true)
	f.setDesign(t, nil, fluid.DesignSelection{System: "paper", Theme: "sepia", Overrides: json.RawMessage(`{"type":{"base_px":20}}`)}, 1)

	w := openSurfaceStream(t, f)
	w.waitFor(t, "event: design\n")
	body := w.body()
	data, design := strings.Index(body, "event: data\n"), strings.Index(body, "event: design\n")
	if data < 0 || design < data {
		t.Fatalf("the design does not come after the data:\n%s", body)
	}
	frame := body[design:]
	frame = frame[strings.Index(frame, "data: ")+len("data: "):]
	frame = frame[:strings.Index(frame, "\n")]
	var got struct {
		Rev       int                  `json:"rev"`
		Theme     string               `json:"theme"`
		SetBy     string               `json:"set_by"`
		BlendHost bool                 `json:"blend_host"`
		Resolved  fluid.ResolvedDesign `json:"resolved"`
		System    *string              `json:"system"`
		Overrides json.RawMessage      `json:"overrides"`
	}
	if err := json.Unmarshal([]byte(frame), &got); err != nil {
		t.Fatalf("the design frame %q: %v", frame, err)
	}
	if got.Rev != 1 || got.Theme != "sepia" || got.SetBy != fluid.SetByAgent || got.Resolved.Tokens["size-base"] != "20px" ||
		got.Resolved.Themes["sepia"].Tokens["bg"] != "#f4ecd8" || got.Resolved.Attrs["card-style"] != "outlined" {
		t.Errorf("the design frame = %+v", got)
	}
	if got.System != nil || got.Overrides != nil {
		t.Errorf("the frame carries what the agent wrote: system %v overrides %s", got.System, got.Overrides)
	}
}

func TestFluidSurface_AConnectWithNoDesignSendsNone(t *testing.T) {
	f := surfaceExposure(t, true)
	w := openSurfaceStream(t, f)
	w.waitFor(t, "event: data\n")
	if n := w.count("design"); n != 0 {
		t.Errorf("a surface with no design sent %d design frames", n)
	}
}

func TestFluidSurface_ADesignChangeSendsTheDesignAndNoSnapshotOrData(t *testing.T) {
	f := surfaceExposure(t, true)
	first := f.setDesign(t, nil, fluid.DesignSelection{System: "slate"}, 1)
	w := openSurfaceStream(t, f)
	w.waitFor(t, "event: design\n")

	f.setDesign(t, first, fluid.DesignSelection{System: "slate", Theme: "midnight"}, 2)
	w.waitFor(t, `"theme":"midnight"`)
	if n := w.count("design"); n != 2 {
		t.Errorf("%d design frames, want the first and the change", n)
	}
	if s, d := w.count("snapshot"), w.count("data"); s != 1 || d != 1 {
		t.Errorf("a design change sent %d snapshots and %d data frames, want only the first of each", s, d)
	}
}
