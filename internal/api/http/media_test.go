package http

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox/inboxtest"
)

func TestMediaLedger_ChargesTheRunAndSumsItsTenantsMonth(t *testing.T) {
	srv, st := newUsageTestServer(t)
	l := srv.MediaLedger()
	seconds := map[string]float64{store.UsagePurposeMusicGeneration: 30.5}
	charge := func(ctx context.Context, purpose, currency string, cost float64) {
		t.Helper()
		if err := l.Charge(ctx, builtin.MediaCharge{Purpose: purpose, Provider: "cloud", Model: "nano",
			InputTokens: 10, OutputTokens: 1100, Pieces: 1, Seconds: seconds[purpose], Cost: cost, Currency: currency, Priced: true}); err != nil {
			t.Fatal(err)
		}
	}
	mine := runCtx("run-1")
	charge(mine, store.UsagePurposeImageGeneration, "USD", 0.5)
	charge(mine, store.UsagePurposeMusicGeneration, "USD", 0.25)
	shared := tools.WithRunIdentity(tools.WithRunID(context.Background(), "run-2"), tools.RunIdentityValue{UserID: "u2"})
	charge(shared, store.UsagePurposeImageGeneration, "USD", 3)
	// Neither a chat call nor another currency is the month's generation.
	for _, row := range []store.TokenUsageRow{
		{RunID: "run-1", TenantID: "t1", Provider: "p", Model: "m", CredentialSource: "operator", InputTokens: 1, Cost: 9, CostCurrency: "USD", TS: time.Now()},
		{RunID: "run-1", TenantID: "t1", Provider: "p", Model: "m", CredentialSource: "operator", Purpose: store.UsagePurposeImageGeneration, Pieces: 1, Cost: 9, CostCurrency: "EUR", TS: time.Now()},
	} {
		if err := st.RecordCallUsage(context.Background(), row); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := st.TokenUsageForRun(context.Background(), "run-1")
	if err != nil || len(rows) != 4 {
		t.Fatalf("%d rows, %v", len(rows), err)
	}
	if r := rows[0]; r.Purpose != store.UsagePurposeImageGeneration || r.Pieces != 1 || r.OutputTokens != 1100 || r.Cost != 0.5 ||
		r.CredentialSource != "operator" || r.UserID != "u1" || r.AgentID != "clerk" || r.SessionID != "s1" {
		t.Errorf("row = %+v", r)
	}
	if r := rows[1]; r.Purpose != store.UsagePurposeMusicGeneration || r.AudioSeconds != 30.5 {
		t.Errorf("row = %+v", r)
	}
	from := time.Now().UTC().Add(-time.Hour)
	if got, err := l.MonthSpent(mine, from); err != nil || got != 0.75 {
		t.Errorf("tenant t1 spent %v, %v; want 0.75", got, err)
	}
	// The shared tenant's name is empty, which a usage query reads as "every
	// tenant".
	if got, err := l.MonthSpent(shared, from); err != nil || got != 3 {
		t.Errorf("the shared tenant spent %v, %v; want its own 3", got, err)
	}
	if got, err := l.MonthSpent(mine, time.Now().Add(time.Hour)); err != nil || got != 0 {
		t.Errorf("spent since later = %v, %v", got, err)
	}
}

func TestMediaLedger_ARestrictedRunMayUseOnlyAProviderItHoldsAKeyFor(t *testing.T) {
	srv, _ := newUsageTestServer(t)
	l := srv.MediaLedger()
	if !l.MayUse(runCtx("r"), "any") {
		t.Error("an unrestricted run was refused")
	}
	ctx := runCtx("r")
	rid := tools.RunIdentity(ctx)
	rid.OperatorKeyRestricted = true
	ctx = tools.WithRunIdentity(ctx, rid)
	srv.providers = &stubResolver{p: keyedProvider{}}
	if l.MayUse(ctx, "cloud") {
		t.Error("a restricted run with no key of its own may use a keyed provider")
	}
	srv.credKeyable = func(_ context.Context, tenant, _, user, env string) bool {
		return tenant == "t1" && user == "u1" && env == "CLOUD_API_KEY"
	}
	if !l.MayUse(ctx, "cloud") {
		t.Error("a restricted run may not use a provider it holds a key for")
	}
}

// keyedProvider is a provider that needs CLOUD_API_KEY.
type keyedProvider struct{ providers.Provider }

func (keyedProvider) KeyEnvName() string { return "CLOUD_API_KEY" }

// TestRestartMediaOnTurn_OnlyAPersonAtTheRootRestartsTheCounts — a message to
// a sub-agent, or to a run that is no conversation, leaves the bound alone.
func TestRestartMediaOnTurn_OnlyAPersonAtTheRootRestartsTheCounts(t *testing.T) {
	srv, _ := newUsageTestServer(t)
	cfg := (&config.MediaConfig{Profiles: map[string]config.MediaProfile{"p": {Model: "m", Makes: "picture"}}}).Resolved()
	for name, tc := range map[string]struct {
		root        string
		interactive bool
		want        bool
	}{
		"interactive root": {"r1", true, true},
		"sub-agent":        {"r0", true, false},
		"not interactive":  {"r1", false, false},
	} {
		ctx := inboxtest.New(t, "r1", inbox.Service{}).Ctx
		rid := tools.RunIdentity(ctx)
		rid.RootRunID = tc.root
		ctx = tools.WithRunIdentity(ctx, rid)
		media := &builtin.Media{Config: cfg, Ledger: srv.MediaLedger(), Engines: map[string]builtin.MediaEngine{"p": {Provider: "x", Model: "m", Images: onePixel{}}}}
		if res, err := media.Execute(ctx, json.RawMessage(`{"op":"generate","makes":"picture","prompt":"x"}`)); err != nil || res.IsError {
			t.Fatalf("%s: %v %s", name, err, res.Text)
		}
		called := false
		restartMediaOnTurn(ctx, tc.interactive, func(steer.Message) { called = true })(steer.Message{Text: "more"})
		res, err := media.Execute(ctx, json.RawMessage(`{"op":"profiles"}`))
		if err != nil {
			t.Fatal(err)
		}
		if restarted := strings.Contains(res.Text, `"pictures":20`); !called || restarted != tc.want {
			t.Errorf("%s: onSteer called %v, counts restarted %v, want %v: %s", name, called, restarted, tc.want, res.Text)
		}
	}
}

// onePixel is an engine that draws one pixel.
type onePixel struct{}

func (onePixel) GenerateImage(context.Context, providers.ImageRequest) (providers.ImageResponse, error) {
	var b bytes.Buffer
	err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 1, 1)))
	return providers.ImageResponse{Image: b.Bytes()}, err
}

func TestMediaLedger_PricesAGenerationFromTheLiveTable(t *testing.T) {
	srv, _ := newUsageTestServer(t)
	if _, _, priced := srv.MediaLedger().Price(runCtx("r"), "", "cloud", "nano", config.GenerationCounts{Pieces: 1}); priced {
		t.Error("a model absent from the table has a price")
	}
}
