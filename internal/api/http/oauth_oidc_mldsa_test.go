package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC JD §5.5: an ML-DSA-65 client has an issuer and a key set of its own.

const mldsaIssuer = rpIssuer + "/v1/_oauth/ml-dsa-65"

func (f *appFixture) withMLDSA(t *testing.T) {
	t.Helper()
	f.withOIDC(t, func(cc *config.AuthClientConfig) { cc.OIDCIDTokenAlg = "ML-DSA-65" })
}

// idTokenOK checks tok as a relying party of iss does, with another library,
// the key set and the algorithm that issuer publishes.
func (f *appFixture) idTokenOK(t *testing.T, alg oidcSigner, iss, tok string) (map[string]any, error) {
	t.Helper()
	rec, _ := f.get(t, f.s.handleOIDCJWKS(alg), "/", "")
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(rec.Body.Bytes(), &set); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("jwks = %d %s %v", rec.Code, rec.Body.String(), err)
	}
	jws, err := jose.ParseSignedCompact(tok, []jose.SignatureAlgorithm{jose.SignatureAlgorithm(alg.alg)})
	if err != nil {
		return nil, err
	}
	keys := set.Key(jws.Signatures[0].Header.KeyID)
	if len(keys) != 1 {
		return nil, fmt.Errorf("%d keys for the token's kid", len(keys))
	}
	payload, err := jws.Verify(keys[0])
	if err != nil {
		return nil, err
	}
	var c map[string]any
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, err
	}
	if c["iss"] != iss || c["aud"] != "rp" {
		return nil, fmt.Errorf("iss %v, aud %v", c["iss"], c["aud"])
	}
	return c, nil
}

func TestOIDC_AnMLDSAClientGetsAnIDTokenOfItsOwnIssuer(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withMLDSA(t)
	// Authorize names the client's issuer too (RFC 9207), refusals included.
	for _, scope := range []string{"openid", "email"} {
		loc, _ := url.Parse(f.rpAuthorize(t, scope).Header().Get("Location"))
		if got := loc.Query().Get("iss"); got != mldsaIssuer {
			t.Errorf("authorize with scope %s: iss = %q", scope, got)
		}
	}
	body := f.rpSignIn(t, "openid offline_access")
	tok, _ := body["id_token"].(string)
	claims, err := f.idTokenOK(t, oidcMLDSA65(), mldsaIssuer, tok)
	if err != nil || claims["nonce"] != rpNonce {
		t.Fatalf("id_token = %v %v", claims, err)
	}
	if _, err := f.idTokenOK(t, oidcES256(), rpIssuer, tok); err == nil {
		t.Error("an ML-DSA id_token passed as the ES256 issuer's")
	}
	// The access token is read by this server alone and stays ES256.
	access, _ := body["access_token"].(string)
	if rec, info := f.get(t, f.s.handleOIDCUserinfo, oidcUserinfoPath, access); rec.Code != http.StatusOK || info["sub"] != claims["sub"] {
		t.Errorf("userinfo = %d %v", rec.Code, info)
	}
	if rec, _ := f.get(t, f.s.handleOIDCUserinfo, oidcUserinfoPath, tok); rec.Code != http.StatusUnauthorized {
		t.Errorf("userinfo took an ML-DSA id_token: %d", rec.Code)
	}
	refresh, _ := body["refresh_token"].(string)
	rec, next := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {"rp"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh = %d %v", rec.Code, next)
	}
	if _, err := f.idTokenOK(t, oidcMLDSA65(), mldsaIssuer, next["id_token"].(string)); err != nil {
		t.Errorf("the refreshed id_token: %v", err)
	}
}

// Many clients refuse a key set whole for one key of a type they do not know,
// so an ML-DSA client must change nothing that the others read.
func TestOIDC_AnMLDSAClientLeavesTheES256IssuerAlone(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withMLDSA(t)
	f.rpSignIn(t, "openid")
	mux := http.NewServeMux()
	f.s.oidcPublicRoutes(mux)
	read := func(path string) map[string]any {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
		return m
	}
	for iss, want := range map[string]struct{ jwks, alg, kty string }{
		"":                     {"/v1/_oauth/jwks", "ES256", "EC"},
		"/v1/_oauth/ml-dsa-65": {"/v1/_oauth/ml-dsa-65/jwks", "ML-DSA-65", "AKP"},
	} {
		d := read(iss + "/.well-known/openid-configuration")
		algs, _ := d["id_token_signing_alg_values_supported"].([]any)
		if d["issuer"] != rpIssuer+iss || d["jwks_uri"] != rpIssuer+want.jwks || !slices.Equal(algs, []any{want.alg}) ||
			d["token_endpoint"] != rpIssuer+"/v1/_oauth/token" {
			t.Errorf("discovery of %q = %v", iss, d)
		}
		keys, _ := read(want.jwks)["keys"].([]any)
		if len(keys) == 0 {
			t.Errorf("%s is empty", want.jwks)
		}
		for _, k := range keys {
			if m := k.(map[string]any); m["kty"] != want.kty || m["alg"] != want.alg || m["use"] != "sig" || m["priv"] != nil || m["d"] != nil {
				t.Errorf("%s holds %v", want.jwks, m)
			}
		}
	}
	// An older server signs with the newest row of the first key table.
	keys, err := f.st.OIDCSigningKeyList(context.Background(), store.OIDCAlgES256)
	if err != nil || len(keys) != 1 {
		t.Errorf("ES256 keys = %+v %v", keys, err)
	}
}

// Another algorithm is another issuer, and a refreshed id_token must keep the
// issuer of its sign-in, so the change ends a runtime client's sign-ins. Any
// other change leaves them.
func TestClientDef_ChangingTheIDTokenAlgorithmEndsItsSignIns(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	f.s.cfg().ResolvedAuth.Clients = slices.DeleteFunc(f.s.cfg().ResolvedAuth.Clients, func(c config.AppClient) bool { return c.ID == "rp" })
	ctx := clientOperatorCtx("acme", "op-a")
	def := func(op, alg, label string) {
		t.Helper()
		client := map[string]any{"kind": "public", "oidc": true, "label": label, "redirect_uris": []string{rpRedirect}}
		if alg != "" {
			client["oidc_id_token_alg"] = alg
		}
		mustClientDef(t, f.s, ctx, map[string]any{"op": op, "name": "rp", "client": client})
	}
	refresh := func(body map[string]any) (int, map[string]any) {
		rec, next := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {body["refresh_token"].(string)}, "client_id": {"rp"}})
		return rec.Code, next
	}
	def("create", "", "One")
	signIn := f.rpSignIn(t, "openid offline_access")
	def("update", "ES256", "Two") // the default, spelled out
	code, signIn := refresh(signIn)
	if code != http.StatusOK {
		t.Fatalf("refresh after an unrelated change = %d %v", code, signIn)
	}
	def("update", "ML-DSA-65", "Two")
	if code, body := refresh(signIn); code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("refresh after the algorithm changed = %d %v, want invalid_grant", code, body)
	}
	if _, err := f.idTokenOK(t, oidcMLDSA65(), mldsaIssuer, f.rpSignIn(t, "openid")["id_token"].(string)); err != nil {
		t.Errorf("a new sign-in: %v", err)
	}
}
