package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// RFC HR §4: the page's stream carries the surface's data model beside its
// tree. A data change sends the whole model as "event: data" and no
// snapshot; a tree change sends a snapshot and no data; a connect sends
// both, the data right after the tree, so the page never draws a tree
// without its data.

// openSurfaceStream opens the page's stream as alice and returns its
// recorder; the stream ends with the test.
func openSurfaceStream(t *testing.T, f *exposureFixture) *syncRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	r := httptest.NewRequest(http.MethodGet, surfaceBase+fluidStreamPath, nil).WithContext(auth.WithPrincipal(ctx, *alice))
	r.Host = "board.example"
	r.Header.Set("Authorization", "Bearer lc_test")
	w := &syncRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() { defer close(done); f.mux.ServeHTTP(w, r) }()
	t.Cleanup(func() { cancel(); <-done })
	return w
}

func (s *syncRecorder) count(event string) int {
	return strings.Count(s.body(), "event: "+event+"\n")
}

func (f *exposureFixture) setData(t *testing.T, from, to *string) {
	t.Helper()
	if ok, err := f.st.WorkspaceExposureSetData(context.Background(), "acme", testExposureID, from, to); err != nil || !ok {
		t.Fatalf("set data: %v, %v", ok, err)
	}
}

func TestFluidSurface_AConnectSendsTheTreeThenItsData(t *testing.T) {
	f := surfaceExposure(t, true)
	stored := `{"rev":2,"values":{"weather":{"temp":21.5,"big":12345678901234567890}}}`
	f.setData(t, nil, &stored)

	w := openSurfaceStream(t, f)
	w.waitFor(t, "event: data\n")
	body := w.body()
	snap, data := strings.Index(body, "event: snapshot\n"), strings.Index(body, "event: data\n")
	if snap < 0 || data < snap {
		t.Fatalf("the snapshot does not come first:\n%s", body)
	}
	// The whole model, its numbers exact (a large integer is not rounded
	// through float64).
	if !strings.Contains(body, `data: {"rev":2,"values":{"weather":{"big":12345678901234567890,"temp":21.5}}}`) {
		t.Errorf("the data frame is not the stored model:\n%s", body)
	}
}

func TestFluidSurface_AConnectWithNoDataSendsTheEmptyModel(t *testing.T) {
	f := surfaceExposure(t, true)
	w := openSurfaceStream(t, f)
	w.waitFor(t, `data: {"rev":0,"values":{}}`)
	if strings.Index(w.body(), "event: data\n") < strings.Index(w.body(), "event: snapshot\n") {
		t.Errorf("the data came before the tree:\n%s", w.body())
	}
}

func TestFluidSurface_ADataChangeSendsDataAndNoSnapshot(t *testing.T) {
	f := surfaceExposure(t, true)
	w := openSurfaceStream(t, f)
	w.waitFor(t, "event: data\n")

	next := `{"rev":1,"values":{"score":{"home":2}}}`
	f.setData(t, nil, &next)
	w.waitFor(t, `data: {"rev":1,"values":{"score":{"home":2}}}`)
	if n := w.count("snapshot"); n != 1 {
		t.Errorf("a data change sent %d snapshots, want only the first", n)
	}
	if n := w.count("data"); n != 2 {
		t.Errorf("%d data frames, want the first and the change", n)
	}
}

func TestFluidSurface_ATreeChangeSendsASnapshotAndNoData(t *testing.T) {
	f := surfaceExposure(t, true)
	w := openSurfaceStream(t, f)
	w.waitFor(t, "event: data\n")

	from, to := intakeTree, strings.Replace(intakeTree, `"rev":3`, `"rev":4`, 1)
	if ok, err := f.st.WorkspaceExposureSetTree(context.Background(), "acme", testExposureID, &from, &to); err != nil || !ok {
		t.Fatalf("set tree: %v, %v", ok, err)
	}
	w.waitFor(t, `"rev":4`)
	if n := w.count("data"); n != 1 {
		t.Errorf("a tree change sent %d data frames, want only the first", n)
	}
	if n := w.count("snapshot"); n != 2 {
		t.Errorf("%d snapshots, want the first and the change", n)
	}
}

func TestFluidSurface_AnUnchangedModelSendsNothingMore(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f := surfaceExposure(t, true)
		stored := `{"rev":1,"values":{"a":1}}`
		f.setData(t, nil, &stored)
		w := openSurfaceStream(t, f)
		w.waitFor(t, "event: data\n")
		// Several polls (500 ms each) with nothing changed.
		time.Sleep(4 * fluidStreamPoll)
		if s, d := w.count("snapshot"), w.count("data"); s != 1 || d != 1 {
			t.Errorf("an unchanged surface sent %d snapshots and %d data frames, want 1 and 1", s, d)
		}
	})
}
