package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// Every field reaches the connector, and its whole answer comes back.
func TestModelConfig_DelegatesToTheConnector(t *testing.T) {
	mc := &mockConnector{modelConfigRes: connector.ModelConfigResult{Scope: "tenant", Tenant: "acme", Revision: 4, Changed: true}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()
	resp, err := client.ModelConfig(context.Background(), &loomcyclepb.ModelConfigRequest{
		Op: "update", Scope: "tenant", Tenant: "acme", BaseRevision: proto.Int64(0), PatchJson: []byte(`{"tiers":null}`), DryRun: true,
		Revision: 2, Provider: "primary", Model: "model-a", PolicyJson: []byte(`{"self_service":false}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := mc.modelConfigReq
	if got.Op != "update" || got.Scope != "tenant" || got.Tenant != "acme" || got.BaseRevision == nil || *got.BaseRevision != 0 ||
		string(got.Patch) != `{"tiers":null}` || !got.DryRun || got.Revision != 2 || got.Provider != "primary" || got.Model != "model-a" ||
		string(got.Policy) != `{"self_service":false}` {
		t.Errorf("connector got %+v", got)
	}
	var res connector.ModelConfigResult
	if err := json.Unmarshal(resp.GetResultJson(), &res); err != nil || res.Revision != 4 || !res.Changed || resp.GetRevision() != 4 || resp.GetTenant() != "acme" {
		t.Errorf("answer %+v, %v", resp, err)
	}
	// An unset revision stays unset: 0 is a layer never set.
	if _, err := client.ModelConfig(context.Background(), &loomcyclepb.ModelConfigRequest{Op: "delete"}); err != nil || mc.modelConfigReq.BaseRevision != nil {
		t.Errorf("an unset base_revision reached the connector as %v, %v", mc.modelConfigReq.BaseRevision, err)
	}
}

func TestModelConfig_ARefusalKeepsItsReason(t *testing.T) {
	mc := &mockConnector{}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()
	for _, tc := range []struct {
		err    error
		code   codes.Code
		reason string
	}{
		{connector.WithMessage(connector.ErrModelConfigInvalid, "why"), codes.InvalidArgument, "bad_request"},
		{connector.WithMessage(connector.ErrModelConfigForbidden, "why"), codes.PermissionDenied, "forbidden"},
		{connector.WithMessage(connector.ErrModelConfigNotFound, "why"), codes.NotFound, "not_found"},
		{connector.WithMessage(connector.ErrModelConfigConflict, "why"), codes.Aborted, "revision_conflict"},
		{connector.WithMessage(connector.ErrModelConfigRateLimited, "why"), codes.ResourceExhausted, "rate_limited"},
		{connector.WithMessage(connector.ErrModelConfigProvider, "why"), codes.Unavailable, "provider_unavailable"},
		{connector.WithMessage(connector.ErrModelConfigNoStore, "why"), codes.FailedPrecondition, "no_store"},
		{connector.WithMessage(connector.ErrModelConfigAuditUnavailable, "why"), codes.Unavailable, "audit_unavailable"},
		{fmt.Errorf("%w: store down", modelconfig.ErrUnavailable), codes.Unavailable, "model_config_unavailable"},
		{&connector.TokenLimitError{Info: providers.LimitInfo{}}, codes.ResourceExhausted, "token_limit_exceeded"},
		{connector.WithMessage(connector.ErrModelConfigFailed, "why"), codes.Internal, "internal"},
	} {
		mc.modelConfigErr = tc.err
		_, err := client.ModelConfig(context.Background(), &loomcyclepb.ModelConfigRequest{Op: "get"})
		if v := viewOf(t, err); status.Code(err) != tc.code || v.reason != tc.reason {
			t.Errorf("%v: %v reason %q, want %v %q", tc.err, status.Code(err), v.reason, tc.code, tc.reason)
		}
	}
	mc.modelConfigErr = &connector.ModelConfigInvalidError{Message: "refused", Problems: []connector.ModelConfigIssue{
		{Path: "tiers.middle", Message: "one"}, {Path: "models.x", Message: "two"}}}
	_, err := client.ModelConfig(context.Background(), &loomcyclepb.ModelConfigRequest{Op: "update"})
	fields := map[string]string{}
	for _, d := range status.Convert(err).Details() {
		if bad, ok := d.(*errdetails.BadRequest); ok {
			for _, v := range bad.GetFieldViolations() {
				fields[v.GetField()] = v.GetDescription()
			}
		}
	}
	if v := viewOf(t, err); v.reason != "invalid_model_config" || len(fields) != 2 || fields["tiers.middle"] != "one" || fields["models.x"] != "two" {
		t.Errorf("reason %q, fields %v", v.reason, fields)
	}
}

// A trailer over 8 KiB can reach the caller as ResourceExhausted.
func TestModelConfig_ManyProblemsStillFitTheTrailer(t *testing.T) {
	mc := &mockConnector{}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()
	bad := &connector.ModelConfigInvalidError{Message: "refused"}
	for i := range 500 {
		bad.Problems = append(bad.Problems, connector.ModelConfigIssue{Path: fmt.Sprintf("models.m%d", i), Message: "unknown provider \"nope\""})
	}
	mc.modelConfigErr = bad
	_, err := client.ModelConfig(context.Background(), &loomcyclepb.ModelConfigRequest{Op: "update"})
	st := status.Convert(err)
	if size := proto.Size(st.Proto()); st.Code() != codes.InvalidArgument || size > 6000 {
		t.Errorf("%v in %d bytes", st.Code(), size)
	}
	for _, d := range st.Details() {
		if b, ok := d.(*errdetails.BadRequest); ok {
			v := b.GetFieldViolations()
			if last := v[len(v)-1]; len(v) < 20 || last.GetField() != "" || last.GetDescription() != fmt.Sprintf("and %d more", 500-len(v)+1) {
				t.Errorf("%d entries, the last %v", len(v), last)
			}
			return
		}
	}
	t.Error("no entries")
}

func TestModelConfig_IsOperatorOnlyOnEveryOp(t *testing.T) {
	for what, tc := range map[string]struct {
		p    auth.Principal
		want bool
	}{
		"an admin":           {auth.Principal{TenantID: "acme", Subject: "s", Scopes: []string{auth.ScopeAdmin}}, true},
		"a tenant operator":  {auth.Principal{TenantID: "acme", Subject: "s", Scopes: []string{auth.ScopeTenant}}, true},
		"a member":           {auth.Principal{TenantID: "acme", Subject: "s", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}, false},
		"an isolated user":   {auth.Principal{TenantID: "acme", Subject: "s", Scopes: []string{auth.ScopeUser}}, false},
		"a restricted token": {auth.Principal{TenantID: "acme", Subject: "s", Scopes: []string{auth.ScopeTenant}, Restrictions: auth.Restrictions{Agents: []string{"judge"}}}, false},
	} {
		for _, op := range []string{"get", "update", "delete", "revisions", "restore", "test", "provider_models", "set_policy", ""} {
			// What a tenant may change is an admin's to say, as on the HTTP route.
			want := tc.want && (op != "set_policy" || what == "an admin")
			if got := RPCAdmits(tc.p, "ModelConfig", op); got != want {
				t.Errorf("%s, op %q: admitted=%v, want %v", what, op, got, want)
			}
		}
	}
}
