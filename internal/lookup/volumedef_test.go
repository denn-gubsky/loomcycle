package lookup_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// stubVolumeDefStore is keyed by "tenant\x00name" so the resolver's
// tenant→shared two-read precedence is exercised faithfully.
type stubVolumeDefStore struct {
	rows map[string]store.VolumeDefRow
}

func (s *stubVolumeDefStore) put(tenantID, name, path, mode string) {
	if s.rows == nil {
		s.rows = map[string]store.VolumeDefRow{}
	}
	s.rows[tenantID+"\x00"+name] = store.VolumeDefRow{
		TenantID:   tenantID,
		Name:       name,
		Definition: json.RawMessage(fmt.Sprintf(`{"path":%q,"mode":%q}`, path, mode)),
	}
}

func (s *stubVolumeDefStore) VolumeDefGetByName(_ context.Context, tenantID, name string) (store.VolumeDefRow, error) {
	if row, ok := s.rows[tenantID+"\x00"+name]; ok {
		return row, nil
	}
	return store.VolumeDefRow{}, &store.ErrNotFound{Kind: "volume_def", ID: name}
}

// Static cfg.Volumes is GROUND TRUTH FIRST: a dynamic VolumeDef of the same
// name cannot shadow an operator-declared static volume.
func TestVolumeDef_StaticBeatsDynamic(t *testing.T) {
	cfg := &config.Config{Volumes: map[string]config.Volume{
		"shared-ro": {Path: "/work/reference", Mode: "ro"},
	}}
	st := &stubVolumeDefStore{}
	st.put("acme", "shared-ro", "/pool/acme/shared-ro", "rw") // would-be shadow

	spec, ok, _ := lookup.VolumeDef(context.Background(), cfg, st, "acme", "shared-ro")
	if !ok {
		t.Fatal("expected static volume to resolve")
	}
	if spec.Source != "static" || spec.Path != "/work/reference" || spec.Mode != "ro" {
		t.Errorf("static did not win: %+v", spec)
	}
}

// A tenant-scoped dynamic VolumeDef resolves for that tenant.
func TestVolumeDef_TenantDynamicResolves(t *testing.T) {
	st := &stubVolumeDefStore{}
	st.put("acme", "repo-a", "/pool/acme/repo-a", "rw")

	spec, ok, _ := lookup.VolumeDef(context.Background(), &config.Config{}, st, "acme", "repo-a")
	if !ok {
		t.Fatal("expected tenant dynamic volume to resolve")
	}
	if spec.Source != "dynamic" || spec.Path != "/pool/acme/repo-a" || spec.Mode != "rw" {
		t.Errorf("tenant dynamic resolution = %+v", spec)
	}
}

// A shared dynamic VolumeDef (tenant_id="") resolves as the last tier, both
// for the shared tenant and as the fallback for a named tenant with no own
// row.
func TestVolumeDef_SharedDynamicResolves(t *testing.T) {
	st := &stubVolumeDefStore{}
	st.put("", "common", "/pool/_shared/common", "ro")

	// Shared tenant.
	spec, ok, _ := lookup.VolumeDef(context.Background(), &config.Config{}, st, "", "common")
	if !ok || spec.Source != "dynamic" || spec.Mode != "ro" {
		t.Errorf("shared tenant resolution = %+v ok=%v", spec, ok)
	}
	// Named tenant with no own row falls back to the shared row.
	spec, ok, _ = lookup.VolumeDef(context.Background(), &config.Config{}, st, "acme", "common")
	if !ok || spec.Path != "/pool/_shared/common" {
		t.Errorf("named-tenant shared fallback = %+v ok=%v", spec, ok)
	}
}

// A name present nowhere resolves to (zero, false).
func TestVolumeDef_MissNotFound(t *testing.T) {
	st := &stubVolumeDefStore{}
	if _, ok, err := lookup.VolumeDef(context.Background(), &config.Config{}, st, "acme", "ghost"); ok || err != nil {
		t.Errorf("a full miss = ok %v, err %v; want neither", ok, err)
	}
	// nil store + no static config also misses cleanly.
	if _, ok, err := lookup.VolumeDef(context.Background(), &config.Config{}, nil, "acme", "ghost"); ok || err != nil {
		t.Errorf("a miss with no store = ok %v, err %v; want neither", ok, err)
	}
}

// The tenant tier is preferred over the shared tier when both hold the name.
func TestVolumeDef_TenantShadowsShared(t *testing.T) {
	st := &stubVolumeDefStore{}
	st.put("", "work", "/pool/_shared/work", "ro")
	st.put("acme", "work", "/pool/acme/work", "rw")

	spec, ok, _ := lookup.VolumeDef(context.Background(), &config.Config{}, st, "acme", "work")
	if !ok || spec.Path != "/pool/acme/work" || spec.Mode != "rw" {
		t.Errorf("tenant tier should win over shared: %+v ok=%v", spec, ok)
	}
}

// faultVolumeDefStore fails the read of one tenant's row.
type faultVolumeDefStore struct {
	stubVolumeDefStore
	faultTenant string
}

func (s *faultVolumeDefStore) VolumeDefGetByName(ctx context.Context, tenantID, name string) (store.VolumeDefRow, error) {
	if tenantID == s.faultTenant {
		return store.VolumeDefRow{}, errors.New("connection reset")
	}
	return s.stubVolumeDefStore.VolumeDefGetByName(ctx, tenantID, name)
}

// A failed read refuses; only "no such row" moves on to the next tier. A
// fall-through would hand the run the shared tenant's directory under the name
// it asked its own tenant for.
func TestVolumeDef_TenantReadFaultDoesNotFallThrough(t *testing.T) {
	st := &faultVolumeDefStore{faultTenant: "acme"}
	st.put("", "work", "/pool/_shared/work", "rw")

	spec, ok, err := lookup.VolumeDef(context.Background(), &config.Config{}, st, "acme", "work")
	if ok || !errors.Is(err, store.ErrVolumeUnavailable) {
		t.Fatalf("got spec=%+v ok=%v err=%v, want ErrVolumeUnavailable and no volume", spec, ok, err)
	}
	if strings.Contains(err.Error(), "connection reset") {
		t.Errorf("the store's error reaches the caller: %v", err)
	}
}

// The same for the shared tier: a fault there is not "no such volume", which
// would start the run without the binding.
func TestVolumeDef_SharedReadFaultIsAnError(t *testing.T) {
	st := &faultVolumeDefStore{faultTenant: ""}

	_, ok, err := lookup.VolumeDef(context.Background(), &config.Config{}, st, "acme", "work")
	if ok || !errors.Is(err, store.ErrVolumeUnavailable) {
		t.Fatalf("got ok=%v err=%v, want ErrVolumeUnavailable", ok, err)
	}
}

// A tenant row that exists and cannot be decoded is still that name's volume:
// refused, and not as something worth a retry.
func TestVolumeDef_UndecodableTenantRowDoesNotFallThrough(t *testing.T) {
	st := &stubVolumeDefStore{}
	st.put("acme", "work", "", "rw")
	st.put("", "work", "/pool/_shared/work", "rw")

	spec, ok, err := lookup.VolumeDef(context.Background(), &config.Config{}, st, "acme", "work")
	if ok || err == nil || errors.Is(err, store.ErrVolumeUnavailable) {
		t.Fatalf("got spec=%+v ok=%v err=%v, want a permanent error and no volume", spec, ok, err)
	}
}

// errVolumeDefStore answers every read with err.
type errVolumeDefStore struct{ err error }

func (s errVolumeDefStore) VolumeDefGetByName(context.Context, string, string) (store.VolumeDefRow, error) {
	return store.VolumeDefRow{}, s.err
}

// A read the caller cancelled is a cancellation, not a fault of the volume:
// its reader records the run as cancelled. A driver may report the interrupt
// in its own words, so the ctx is what says so.
func TestVolumeDef_CancelledReadIsACancellation(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx context.Context
		err error
	}{
		"the store returns the ctx's error": {context.Background(), fmt.Errorf("read: %w", context.Canceled)},
		"the store returns its own error":   {cancelled, errors.New("interrupted (9)")},
	} {
		_, ok, err := lookup.VolumeDef(tc.ctx, &config.Config{}, errVolumeDefStore{tc.err}, "acme", "work")
		if ok || !errors.Is(err, context.Canceled) || errors.Is(err, store.ErrVolumeUnavailable) {
			t.Errorf("%s: ok=%v err=%v, want context.Canceled alone", name, ok, err)
		}
		if err != nil && strings.Contains(err.Error(), "interrupted") {
			t.Errorf("%s: the store's error reaches the caller: %v", name, err)
		}
	}
}

// A read that ran out of time is worth a retry. The deadline is not in the
// error's chain: a reader that takes a deadline for the run's own would record
// the run as cancelled.
func TestVolumeDef_DeadlineIsTransientAndItsCauseReachesTheLogOnly(t *testing.T) {
	_, ok, err := lookup.VolumeDef(context.Background(), &config.Config{}, errVolumeDefStore{fmt.Errorf("read db.internal: %w", context.DeadlineExceeded)}, "acme", "work")
	if ok || !errors.Is(err, store.ErrVolumeUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ok=%v err=%v, want ErrVolumeUnavailable alone", ok, err)
	}
	if strings.Contains(err.Error(), "db.internal") {
		t.Errorf("the store's error reaches the caller: %v", err)
	}
	var out bytes.Buffer
	slog.New(slog.NewTextHandler(&out, nil)).Warn("refused", "err", err)
	if !strings.Contains(out.String(), "db.internal") {
		t.Errorf("a log of the error does not say its cause: %s", out.String())
	}
}

// A row that is there and cannot be decoded names its own class, and the
// caller's text names the volume and not the tenant whose row it is.
func TestVolumeDef_UndecodableRowIsCorrupt(t *testing.T) {
	for name, definition := range map[string]string{"no path": `{}`, "not json": `{`} {
		st := &stubVolumeDefStore{rows: map[string]store.VolumeDefRow{
			"acme\x00work": {TenantID: "acme", Name: "work", Definition: json.RawMessage(definition)},
		}}
		_, ok, err := lookup.VolumeDef(context.Background(), &config.Config{}, st, "acme", "work")
		if ok || err == nil {
			t.Fatalf("%s: ok=%v err=%v, want an error", name, ok, err)
		}
		if msg := err.Error(); !strings.HasPrefix(msg, "volume_corrupt: ") || !strings.Contains(msg, `"work"`) || strings.Contains(msg, "acme") {
			t.Errorf("%s: %q, want volume_corrupt naming the volume and no tenant", name, msg)
		}
	}
}
