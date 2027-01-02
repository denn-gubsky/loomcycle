package grpc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// RFC HU P6 — the gRPC twin of POST /v1/_ontology/lenses/refit.

// The RPC hands the tenant and the lens to the connector and renders every field of
// the answer; a refusal carries HTTP's code as its ErrorInfo reason under the gRPC
// code matching HTTP's status, and an internal failure hides its text.
func TestRefitLensMapRPC_DelegatesToTheConnector(t *testing.T) {
	want := connector.RefitLensMapResult{Tenant: "acme", Lens: "shape", Status: "fitted", Note: "n", Model: "fake/m1",
		Version: 3, LensVersion: 2, Documents: 40, Placed: 38, Removed: 1, More: true}
	mc := &mockConnector{lensRefitRes: want}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	got, err := client.RefitLensMap(context.Background(), &loomcyclepb.RefitLensMapRequest{Tenant: "globex", Lens: "shape"})
	if err != nil {
		t.Fatalf("RefitLensMap: %v", err)
	}
	back := connector.RefitLensMapResult{Tenant: got.GetTenant(), Lens: got.GetLens(), Status: got.GetStatus(), Note: got.GetNote(),
		Model: got.GetModel(), Version: int(got.GetVersion()), LensVersion: int(got.GetLensVersion()), Documents: int(got.GetDocuments()),
		Placed: int(got.GetPlaced()), Removed: int(got.GetRemoved()), More: got.GetMore()}
	if mc.lensRefitReq != (connector.RefitLensMapRequest{Tenant: "globex", Lens: "shape"}) || back != want {
		t.Errorf("RefitLensMap = %+v, connector asked %+v; want every field of %+v", back, mc.lensRefitReq, want)
	}

	for _, tc := range []struct {
		err    error
		code   codes.Code
		reason string
	}{
		{connector.WithMessage(connector.ErrLensMapForbidden, "for an operator"), codes.PermissionDenied, "forbidden"},
		{connector.WithMessage(connector.ErrLensUnavailable, "no basis yet"), codes.FailedPrecondition, "lens_unavailable"},
		{connector.WithMessage(connector.ErrLensMapLensRequired, "no lens"), codes.InvalidArgument, "invalid_request"},
		{connector.WithMessage(connector.ErrLensMapUnavailable, "no SQL Memory"), codes.Unavailable, "unavailable"},
		{errors.New("open /var/lib/secret.db: denied"), codes.Internal, "refit_failed"},
	} {
		mc.lensRefitErr = tc.err
		_, err := client.RefitLensMap(context.Background(), &loomcyclepb.RefitLensMapRequest{Lens: "shape"})
		code, reason, msg := reasonOf(err)
		if code != tc.code || reason != tc.reason {
			t.Errorf("%v: %s %q, want %s %q", tc.err, code, reason, tc.code, tc.reason)
		}
		if strings.Contains(msg, "/var/lib") {
			t.Errorf("an internal failure's text reached the caller: %s", msg)
		}
	}
}
