package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox/inboxtest"
)

// drawing is an operator's provider and its engine: it notes the models asked for.
type drawing struct {
	providers.Provider
	mu     sync.Mutex
	models []string
}

func (d *drawing) GenerateImage(ctx context.Context, r providers.ImageRequest) (providers.ImageResponse, error) {
	d.mu.Lock()
	d.models = append(d.models, r.Model)
	d.mu.Unlock()
	return onePixel{}.GenerateImage(ctx, r)
}

// tenantMediaServer is ownProviderServer with a photo profile on primary/op-img,
// at 0.04 a picture under the default money limits.
func tenantMediaServer(t *testing.T, keys map[string]string) (*Server, *builtin.Media, *drawing) {
	t.Helper()
	srv, _, prov := ownProviderServer(t, keys)
	op := &drawing{Provider: prov}
	srv.providers = operatorsRegistry{op}
	cfg := srv.cfg()
	cfg.Models["img"] = config.ModelRef{Provider: "primary", Model: "op-img", Kind: config.ModelKindImageGenerator, License: "commercial"}
	cfg.Pricing.Models["primary/op-img"] = config.ModelPrice{PerPiece: 0.04}
	cfg.Pricing.Models["secondary/op-img-2"] = config.ModelPrice{PerPiece: 0.08}
	cfg.Media = (&config.MediaConfig{Profiles: map[string]config.MediaProfile{"photo": {Model: "img", Makes: "picture", Terms: "Of op-img."}}}).Resolved()
	media := &builtin.Media{Config: cfg.Media, Ledger: srv.MediaLedger(), Models: srv.MediaModels(),
		Engines: map[string]builtin.MediaEngine{"photo": {Provider: "primary", Model: "op-img", License: "commercial", Images: op}}}
	srv.tools = append(srv.tools, media)
	return srv, media, op
}

// mediaAs runs one call of the tool in a run of tenant.
func mediaAs(t *testing.T, m *builtin.Media, tenant, call string) string {
	t.Helper()
	ctx := inboxtest.New(t, "run-"+tenant, inbox.Service{}).Ctx
	rid := tools.RunIdentity(ctx)
	rid.TenantID = tenant
	res, err := m.Execute(tools.WithRunIdentity(ctx, rid), json.RawMessage(call))
	if err != nil {
		t.Fatal(err)
	}
	return res.Text
}

const drawOne = `{"op":"generate","profile":"photo","prompt":"a kite"}`

func ownMediaLayer(url, price string) string {
	return `{"providers":{"gateway":{"driver":"openai","base_url":"` + url + `/v1","credential":"LLM_KEY"}},
		"models":{"img":{"provider":"gateway","model":"acme-img","kind":"image_generator"}},"pricing":{"models":{"gateway/acme-img":` + price + `}}}`
}

func TestTenantMedia_APictureComesFromTheTenantsOwnProvider(t *testing.T) {
	srv, media, op := tenantMediaServer(t, map[string]string{"acme": "acme-key"})
	var asked []string
	own := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/images/generations" || r.Header.Get("Authorization") != "Bearer acme-key" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		asked = append(asked, string(body))
		pic, _ := onePixel{}.GenerateImage(r.Context(), providers.ImageRequest{})
		_, _ = fmt.Fprintf(w, `{"data":[{"b64_json":%q}],"usage":{"input_tokens":900000000,"output_tokens":900000000}}`, base64.StdEncoding.EncodeToString(pic.Image))
	}))
	t.Cleanup(own.Close)
	setModels(t, srv, store.ModelConfigTenant, "acme", ownMediaLayer(own.URL, `{"per_piece":0.5,"output":1}`))

	// What the endpoint says it used is spent from budgets others share: at most
	// 256K tokens of output, 0.262144 here.
	out := mediaAs(t, media, "acme", drawOne)
	if len(asked) != 1 || !strings.Contains(asked[0], `"acme-img"`) || !strings.Contains(out, `"cost":0.762144`) || len(op.models) != 0 {
		t.Fatalf("%s; own endpoint asked %v, the operator's %v", out, asked, op.models)
	}
	if strings.Contains(out, "license") || strings.Contains(out, "terms") {
		t.Errorf("the operator's words about its own model are said of the tenant's: %s", out)
	}
	rows, err := srv.store.TokenUsageForRun(t.Context(), "run-acme")
	if err != nil || len(rows) != 1 || rows[0].Provider != "gateway" || rows[0].Model != "acme-img" || rows[0].CredentialSource != "tenant" ||
		rows[0].OutputTokens != 256<<10 || rows[0].InputTokens > 9000 {
		t.Errorf("ledger %+v, %v", rows, err)
	}
	if out := mediaAs(t, media, "beta", drawOne); !strings.Contains(out, `"cost":0.04`) || !strings.Contains(out, `"license":"commercial"`) || len(op.models) != 1 {
		t.Errorf("beta: %s, the operator's asked %v", out, op.models)
	}

	// Withdrawn afterwards: refused, and nothing goes to the operator's model.
	if err := srv.ModelConfigManager().SetPolicy(t.Context(), "acme", []byte(`{}`), "ops"); err != nil {
		t.Fatal(err)
	}
	out = mediaAs(t, media, "acme", drawOne)
	if !strings.Contains(out, "cannot be used") || strings.Contains(out, "gateway") || len(asked) != 1 || len(op.models) != 1 {
		t.Errorf("broken: %s", out)
	}
	if out := mediaAs(t, media, "acme", `{"op":"profiles"}`); !strings.Contains(out, `"unavailable":true`) {
		t.Errorf("profiles: %s", out)
	}
}

func TestTenantMedia_AnotherOperatorsProviderIsPricedByTheOperator(t *testing.T) {
	srv, media, op := tenantMediaServer(t, nil)
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"models":{"img":{"provider":"secondary","model":"op-img-2","kind":"image_generator"}},"pricing":{"models":{"secondary/op-img-2":{"per_piece":0}}}}`)
	if out := mediaAs(t, media, "acme", drawOne); !strings.Contains(out, `"cost":0.08`) || strings.Join(op.models, " ") != "op-img-2" {
		t.Errorf("%s, asked %v", out, op.models)
	}
	l := srv.MediaLedger()
	ctx := tools.WithRunIdentity(t.Context(), tools.RunIdentityValue{TenantID: "acme"})
	one := config.GenerationCounts{Pieces: 1}
	for source, want := range map[string]float64{"": 0.08, "operator": 0.08, "tenant": 0} {
		if got, _, ok := l.Price(ctx, source, "secondary", "op-img-2", one); !ok || got != want {
			t.Errorf("paid by %q: %v %v, want %v", source, got, ok, want)
		}
	}
	// One bound for the provider, whichever tenant asks.
	if a, b := srv.media.images(srv, "secondary"), srv.media.images(srv, "secondary"); a != b {
		t.Error("each call has a lane of its own")
	}
	if srv.media.images(srv, "primary") != providers.ImageGenerator(op) {
		t.Error("the YAML's profile and a stored alias on one provider are bounded apart")
	}
}

func TestTenantMedia_AModelRuleHoldsForAStoredAlias(t *testing.T) {
	srv, _, _ := tenantMediaServer(t, nil)
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"models":{"img":{"provider":"secondary","model":"op-img-2","kind":"image_generator"}}}`)
	ctx := tools.WithRunIdentity(asCaller(t, authz.Rule{Effect: authz.Deny, Actions: []string{"use"}, Resources: []string{"model:op-img-2"}}), tools.RunIdentityValue{TenantID: "acme"})
	if _, _, err := srv.MediaModels().MediaEngine(ctx, "img", true); !errors.Is(err, builtin.ErrMediaModelDenied) {
		t.Errorf("a call: %v", err)
	}
	if e, stored, err := srv.MediaModels().MediaEngine(ctx, "img", false); err != nil || !stored || e.Model != "op-img-2" {
		t.Errorf("a view asks nothing: %+v %v %v", e, stored, err)
	}
}

func TestTenantMedia_AHangingEndpointIsCutOffAndHoldsUpItsOwnTenantOnly(t *testing.T) {
	srv, media, _ := tenantMediaServer(t, map[string]string{"acme": "k", "beta": "k"})
	hang := make(chan struct{})
	own := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hang }))
	t.Cleanup(own.Close)
	t.Cleanup(func() { close(hang) })
	media.Config.TimeoutSeconds = 1
	setModels(t, srv, store.ModelConfigTenant, "acme", ownMediaLayer(own.URL, `{}`))
	started := time.Now()
	if out := mediaAs(t, media, "acme", drawOne); !strings.Contains(out, "generation_unknown") || time.Since(started) > 20*time.Second {
		t.Errorf("after %v: %s", time.Since(started), out)
	}
	srv.media.own.size = 1
	release, err := srv.media.own.take(t.Context(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := (ownGenerator{srv, "acme", "gateway"}).take(ctx); err == nil {
		t.Error("the tenant's own calls are not bounded")
	}
	if _, done, err := (ownGenerator{srv, "beta", "gateway"}).take(t.Context()); err != nil {
		t.Errorf("beta waits for acme's endpoint: %v", err)
	} else {
		done()
	}
}

func TestTenantMedia_TheRoutingViewShowsTheTenantsModel(t *testing.T) {
	srv, _, _ := tenantMediaServer(t, nil)
	setModels(t, srv, store.ModelConfigTenant, "acme", ownMediaLayer("https://llm.acme.example", `{}`))
	as := func(tenant string) routingMediaProfile {
		return mediaProfile(t, routingForPrincipal(t, srv, auth.Principal{TenantID: tenant, Subject: "u", Scopes: []string{auth.ScopeTenant}}), "photo")
	}
	if p := as("acme"); p.Provider != "gateway" || p.Model != "acme-img" || p.Problem != "" {
		t.Errorf("acme: %+v", p)
	}
	if p := as("beta"); p.Provider != "primary" || p.Model != "op-img" {
		t.Errorf("beta: %+v", p)
	}
	if err := srv.ModelConfigManager().SetPolicy(t.Context(), "acme", []byte(`{}`), "ops"); err != nil {
		t.Fatal(err)
	}
	if p := as("acme"); p.Provider != "gateway" || !strings.Contains(p.Problem, "does not let this tenant") {
		t.Errorf("broken: %+v", p)
	}
}
