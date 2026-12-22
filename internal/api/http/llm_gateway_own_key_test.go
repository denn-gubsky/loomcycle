package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// gatewayKeyServer is a server with an operator key for its one provider, which
// tenant own-a has a key of its own for. sentWith is the key of each request
// that reached the provider.
func gatewayKeyServer(t *testing.T, restriction bool) (srv *Server, st store.Store, sentWith *[]string) {
	t.Helper()
	sentWith = &[]string{}
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*sentWith = append(*sentWith, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"+
			"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(vendor.Close)
	prov, err := providers.NewDriver("openai", providers.DriverOptions{
		ID: "keyed", BaseURL: vendor.URL, APIKey: "sk-operator", KeyEnvName: "KEYED_API_KEY",
	})
	if err != nil {
		t.Fatal(err)
	}
	var has map[string]bool
	srv, st = operatorKeyTierServer(t, prov, restriction, func(_ context.Context, tenantID, _, _, name string) bool {
		return has[tenantID] && name == "KEYED_API_KEY"
	})
	has = setOwnKeys(srv, "own-a")
	return srv, st, sentWith
}

// gatewayCalls is every way to make a gateway call: both endpoints, streamed or
// not, by pin and by tier.
func gatewayCalls() map[string]func(*Server, *auth.Principal) *httptest.ResponseRecorder {
	calls := map[string]func(*Server, *auth.Principal) *httptest.ResponseRecorder{}
	for _, stream := range []bool{false, true} {
		for route, target := range map[string]string{"pin": `"%sprovider":"keyed","model":"km"`, "tier": `"%stier":"middle"`} {
			for path, prefix := range map[string]string{"/v1/_llm/chat": "", "/v1/chat/completions": "loomcycle_"} {
				body := fmt.Sprintf(`{`+target+`,"stream":%v,"messages":[{"role":"user","content":"hi"}]}`, prefix, stream)
				calls[fmt.Sprintf("%s %s stream=%v", path, route, stream)] = func(srv *Server, p *auth.Principal) *httptest.ResponseRecorder {
					req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
					if p != nil {
						req = req.WithContext(auth.WithPrincipal(authz.WithMode(req.Context(), authz.ModeCompat), *p))
					}
					rr := httptest.NewRecorder()
					if path == "/v1/_llm/chat" {
						srv.handleLLMChat(rr, req)
					} else {
						srv.handleOpenAICompatChat(rr, req)
					}
					return rr
				}
			}
		}
	}
	return calls
}

func restrictedOf(tenant string) *auth.Principal {
	return &auth.Principal{TenantID: tenant, Subject: "u", Scopes: []string{auth.ScopeRunsCreate}}
}

// A gateway call goes out on the caller's own key when it has one, restricted
// or not; without one, on the operator's when the caller may spend it, and
// otherwise it is refused before anything is sent or streamed.
func TestGateway_CallsOnTheCallersOwnKey(t *testing.T) {
	unrestricted := func(tenant string) *auth.Principal { p := keyOwnerPrincipal(tenant); return &p }
	for name, call := range gatewayCalls() {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				who      string
				p        *auth.Principal
				wantSent string // "" is a 403
			}{
				{"own key", unrestricted("own-a"), "sk-own"},
				{"own key, restricted", restrictedOf("own-a"), "sk-own"},
				{"no key", unrestricted("other"), "sk-operator"},
				{"no key, restricted", restrictedOf("other"), ""},
				{"no principal", nil, "sk-operator"},
			} {
				srv, _, sentWith := gatewayKeyServer(t, true)
				rr := call(srv, tc.p)
				if tc.wantSent == "" {
					if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "operator_key_restricted") || len(*sentWith) != 0 {
						t.Errorf("%s: status %d, %d provider calls, body %s; want 403 operator_key_restricted and none", tc.who, rr.Code, len(*sentWith), rr.Body.String())
					}
					continue
				}
				if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "hello") {
					t.Errorf("%s: status %d body %s", tc.who, rr.Code, rr.Body.String())
				}
				if len(*sentWith) != 1 || (*sentWith)[0] != tc.wantSent {
					t.Errorf("%s: sent with %v, want %s", tc.who, *sentWith, tc.wantSent)
				}
			}
		})
	}
}

// The usage row says whose key paid.
func TestGateway_UsageRowNamesTheOwnKey(t *testing.T) {
	srv, st, _ := gatewayKeyServer(t, false)
	call := gatewayCalls()["/v1/_llm/chat pin stream=false"]
	own, other := keyOwnerPrincipal("own-a"), keyOwnerPrincipal("other")
	call(srv, &own)
	call(srv, &other)
	for tenant, want := range map[string]string{"own-a": "tenant", "other": "operator"} {
		rows, err := st.UsageReport(context.Background(), store.UsageQuery{TenantID: tenant, GroupBy: []store.UsageDimension{store.UsageBySource}})
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(rows); len(rows) != 1 || !strings.Contains(string(got), `"`+want+`"`) {
			t.Errorf("%s: usage rows %s, want one paid by %q", tenant, got, want)
		}
	}
}

// The user field of a request names no credential: only the authenticated
// caller's own key is used.
func TestGateway_WireUserCannotPickAKey(t *testing.T) {
	srv, _, sentWith := gatewayKeyServer(t, false)
	srv.SetCredentialResolver(func(ctx context.Context, _ string) (providers.CredentialResolution, bool, error) {
		if tools.RunIdentity(ctx).UserID == "victim" {
			return providers.CredentialResolution{Value: "sk-victim", Scope: "user", ScopeID: "victim"}, true, nil
		}
		return providers.CredentialResolution{}, false, nil
	})
	for _, p := range []*auth.Principal{nil, restrictedOf("other")} {
		req := httptest.NewRequest(http.MethodPost, "/v1/_llm/chat", strings.NewReader(
			`{"provider":"keyed","model":"km","user_id":"victim","messages":[{"role":"user","content":"hi"}]}`))
		if p != nil {
			req = req.WithContext(auth.WithPrincipal(req.Context(), *p))
		}
		srv.handleLLMChat(httptest.NewRecorder(), req)
	}
	if got := fmt.Sprint(*sentWith); got != "[sk-operator sk-operator]" {
		t.Errorf("sent with %s, want the operator's key twice", got)
	}
}

// A caller whose own key cannot be used is told so, and is never moved to the
// operator's.
func TestGateway_UnusableOwnKeyIsRefusedNotReplaced(t *testing.T) {
	srv, _, sentWith := gatewayKeyServer(t, false)
	srv.SetCredentialResolver(func(context.Context, string) (providers.CredentialResolution, bool, error) {
		return providers.CredentialResolution{}, false, fmt.Errorf("%w: expired", providers.ErrCredentialUnusable)
	})
	p := keyOwnerPrincipal("own-a")
	for name, call := range gatewayCalls() {
		rr := call(srv, &p)
		if strings.HasSuffix(name, "stream=false") && (rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "credential_unusable")) {
			t.Errorf("%s: status %d body %s, want 400 credential_unusable", name, rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "expired") {
			t.Errorf("%s: body %s does not say why", name, rr.Body.String())
		}
	}
	if len(*sentWith) != 0 {
		t.Errorf("the provider was called with %v", *sentWith)
	}
}

// A tier is resolved by the state of the key the call will use: the operator's
// cooling key does not hold back a caller with its own.
func TestGateway_TierIsJudgedByTheCallersKey(t *testing.T) {
	srv, _, _ := gatewayKeyServer(t, false)
	srv.resolver.MarkRateLimited("keyed", "km", time.Minute)
	call := gatewayCalls()["/v1/_llm/chat tier stream=false"]
	own, other := keyOwnerPrincipal("own-a"), keyOwnerPrincipal("other")
	if rr := call(srv, &own); rr.Code != http.StatusOK {
		t.Errorf("own key: status %d body %s, want 200", rr.Code, rr.Body.String())
	}
	if rr := call(srv, &other); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("operator's key: status %d, want 503 while it cools", rr.Code)
	}
}

// The gateway reaches a provider only the caller has a key for.
func TestGateway_OwnKeyServesAProviderTheOperatorHasNoKeyFor(t *testing.T) {
	srv, _, calls := ownKeyServer(t, completes)
	p := keyOwnerPrincipal("own-a")
	for name, call := range gatewayCalls() {
		if rr := call(srv, &p); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "hello") {
			t.Errorf("%s: status %d body %s", name, rr.Code, rr.Body.String())
		}
	}
	if got := int(calls.Load()); got != len(gatewayCalls()) {
		t.Errorf("%d provider calls, want %d", got, len(gatewayCalls()))
	}
}
