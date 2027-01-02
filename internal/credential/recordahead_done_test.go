package credential

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/credential/oauthtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// A caller that goes away while the authorization server is asked to revoke
// does not make a disconnect that was done answer as one that failed.
func TestOAuthDisconnect_IsDoneForACallerThatLeft(t *testing.T) {
	h := newOAuthHarness(t)
	id := Identity{TenantID: "t", Scope: "tenant", Name: "docs"}
	h.connect(t, id)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, err := h.m.Disconnect(WithRecordAhead(ctx, func(Meta) error { cancel(); return nil }), id)
	if err != nil || m.OAuth == nil || m.OAuth.Status.State != OAuthRevoked {
		t.Errorf("Disconnect = %+v (%v), want it revoked", m.OAuth, err)
	}
	h.f.Set(func(f *oauthtest.Server) {
		if len(f.Revoked) != 1 {
			t.Errorf("revoked %d tokens, want 1", len(f.Revoked))
		}
	})
}

// brittleStore fails what a test asks it to: the read that follows a write
// that landed, and a write.
type brittleStore struct {
	Store
	failReadAfterWrite, failWrite atomic.Bool
	failRead                      atomic.Bool
}

var errBrittle = errors.New("store down")

func (s *brittleStore) CredentialDefPutIf(ctx context.Context, row credentialdef.Row, prev json.RawMessage) (credentialdef.Row, bool, error) {
	if s.failWrite.Load() {
		return credentialdef.Row{}, false, errBrittle
	}
	wrote, ok, err := s.Store.CredentialDefPutIf(ctx, row, prev)
	if err == nil && ok && s.failReadAfterWrite.Load() {
		s.failRead.Store(true)
	}
	return wrote, ok, err
}

func (s *brittleStore) CredentialDefGet(ctx context.Context, tenantID, scope, scopeID, name string) (credentialdef.Row, error) {
	if s.failRead.Swap(false) {
		return credentialdef.Row{}, errBrittle
	}
	return s.Store.CredentialDefGet(ctx, tenantID, scope, scopeID, name)
}

func brittleOAuth(t *testing.T) (*oauthHarness, *brittleStore) {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	b := &brittleStore{Store: st}
	return newOAuthHarnessOn(t, b, oauthtest.New(t), "replica-a"), b
}

// A write that landed is done, whether or not the row can be read after it.
func TestOAuth_AWriteThatLandedNeedsNoReadBack(t *testing.T) {
	h, b := brittleOAuth(t)
	id := Identity{TenantID: "t", Scope: "tenant", Name: "docs"}
	h.connect(t, id)
	b.failReadAfterWrite.Store(true)
	if m, err := h.m.Disconnect(context.Background(), id); err != nil || m.OAuth.Status.State != OAuthRevoked {
		t.Errorf("Disconnect = %+v (%v), want it revoked", m.OAuth, err)
	}
	b.failRead.Store(false)
	if _, err := h.m.ConnectStart(context.Background(), id, OAuthConnectRequest{}); err != nil {
		t.Errorf("ConnectStart = %v, want it started", err)
	}
}

// A disconnect whose grant the server revoked, and whose write here then fails,
// says that half of it was done; one that revoked nothing does not.
func TestOAuthDisconnect_AFailedWriteAfterARevocationSaysSo(t *testing.T) {
	for _, serverDown := range []bool{false, true} {
		h, b := brittleOAuth(t)
		id := Identity{TenantID: "t", Scope: "tenant", Name: "docs"}
		h.connect(t, id)
		h.f.Set(func(f *oauthtest.Server) { f.Revoke500 = serverDown })
		b.failWrite.Store(true)
		_, err := h.m.Disconnect(context.Background(), id)
		if !errors.Is(err, errBrittle) || errors.Is(err, ErrGrantRevoked) == serverDown {
			t.Errorf("server down %v: Disconnect = %v, want the store's fault, and ErrGrantRevoked only after a revocation", serverDown, err)
		}
	}
}
