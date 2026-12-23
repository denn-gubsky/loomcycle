package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// mediaFakeModels answers for the alias p, the photo profile's.
type mediaFakeModels struct {
	engine MediaEngine
	err    error
}

func (f mediaFakeModels) MediaEngine(_ context.Context, alias string, _ bool) (MediaEngine, bool, error) {
	return f.engine, alias == "p" && f.err == nil, map[bool]error{true: f.err}[alias == "p"]
}

type unpricedLedger struct{ *mediaFakeLedger }

func (unpricedLedger) Price(context.Context, string, string, string, config.GenerationCounts) (float64, string, bool) {
	return 0, "", false
}

func TestMedia_AModelThatCannotBeUsedIsRefusedWithoutItsReason(t *testing.T) {
	r := newMediaRig(t)
	call := func(body string) string {
		t.Helper()
		res, err := r.tool.Execute(r.ctx, json.RawMessage(body))
		if err != nil {
			t.Fatal(err)
		}
		return res.Text
	}
	const photo = `{"op":"generate","profile":"photo","prompt":"x"}`
	for want, err := range map[string]error{
		"profile_not_allowed": fmt.Errorf("%w: secret-host", ErrMediaModelDenied),
		"cannot be read now":  fmt.Errorf("%w: secret-host", ErrMediaModelUnreadable),
		`its alias "p"`:       fmt.Errorf("secret-host"),
	} {
		r.tool.Models = mediaFakeModels{err: err}
		if out := call(photo); !strings.Contains(out, want) || strings.Contains(out, "secret-host") {
			t.Errorf("%v: %s, want %q", err, out, want)
		}
	}
	if len(r.engine.reqs) != 0 {
		t.Fatalf("%d calls to the operator's engine", len(r.engine.reqs))
	}
	if out := call(`{"op":"generate","profile":"draft","prompt":"x"}`); !strings.Contains(out, `"files"`) {
		t.Errorf("another profile: %s", out)
	}
	// A stored model nobody priced, under this run's money limit.
	r.tool.Models = mediaFakeModels{engine: MediaEngine{Provider: "gw", Model: "m", Stored: true, Own: true, Images: r.engine}}
	r.tool.Ledger = unpricedLedger{r.ledger}
	if out := call(photo); !strings.Contains(out, "has no price") {
		t.Errorf("unpriced: %s", out)
	}
	r.tool.Ledger = r.ledger
	r.ledger.sources = nil
	if out := call(photo); !strings.Contains(out, `"files"`) || strings.Contains(out, "Say it is generated") {
		t.Errorf("stored: %s", out)
	}
	if got := strings.Join(r.ledger.sources, " "); got != "tenant operator" { // the fake engine names the operator's key
		t.Errorf("prices asked for %q", got)
	}
}

// tenantPricedLedger has a price only once the tenant's key is known to have paid.
type tenantPricedLedger struct{ *mediaFakeLedger }

func (tenantPricedLedger) Price(_ context.Context, source, _, _ string, _ config.GenerationCounts) (float64, string, bool) {
	if source != "tenant" {
		return 0, "", false
	}
	return 0.3, "USD", true
}

type tenantKeyEngine struct{ *mediaFakeEngine }

func (e tenantKeyEngine) GenerateImage(ctx context.Context, r providers.ImageRequest) (providers.ImageResponse, error) {
	resp, err := e.mediaFakeEngine.GenerateImage(ctx, r)
	resp.CredentialSource = "tenant"
	return resp, err
}

func TestMedia_ACostSaysItsCurrencyWhereOnlyTheBillKnewThePrice(t *testing.T) {
	r := newMediaRig(t)
	none := 0.0
	r.tool.Config.MaxCostPerRun, r.tool.Config.MaxCostPerTenantMonth = &none, &none
	r.tool.Ledger = tenantPricedLedger{r.ledger}
	r.tool.Models = mediaFakeModels{engine: MediaEngine{Provider: "cloud", Model: "m", Stored: true, Images: tenantKeyEngine{r.engine}}}
	res, err := r.tool.Execute(r.ctx, json.RawMessage(`{"op":"generate","profile":"photo","prompt":"x","count":2}`))
	if err != nil || !strings.Contains(res.Text, `"cost":0.6`) || !strings.Contains(res.Text, `"currency":"USD"`) {
		t.Errorf("%v %s", err, res.Text)
	}
}

func TestMediaPlan_AReferenceIsBilledByItsPixels(t *testing.T) {
	e := &mediaFakeEngine{usage: &providers.ImageUsage{ImageInput: 19200, ImageOutput: 1 << 30}}
	p := mediaPlan{profile: config.MediaProfile{Makes: "picture"}, engine: MediaEngine{Images: e}, refs: make([]providers.ImageReference, 16)}
	a, err := p.ask(t.Context(), 1)
	if err != nil || a.usage.ImageInput != 19200 || a.usage.ImageOutput != mediaMaxOutputTokens {
		t.Errorf("%+v %v", a.usage, err)
	}
}

func TestMedia_ALoopSearchWaitsBehindOnePieceOfAnotherTenant(t *testing.T) {
	m := &Media{}
	as := func(tenant string) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		t.Cleanup(cancel)
		return tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: tenant})
	}
	// acme has a piece in the line: its next waits outside, and not for ever.
	leave, err := m.loops.take(t.Context(), "tenant acme")
	if err != nil {
		t.Fatal(err)
	}
	for tenant, want := range map[string]string{"acme": "the run was ended", "beta": "could not be decoded"} {
		var made mediaChecked
		if m.findLoop(as(tenant), &made); !strings.Contains(made.note, want) {
			t.Errorf("%s: %q, want %q", tenant, made.note, want)
		}
	}
	leave()
	if len(m.loops.of) != 0 {
		t.Errorf("turns kept with nobody in them: %v", m.loops.of)
	}
}

// keylessLedger has no key at all for one provider.
type keylessLedger struct {
	*mediaFakeLedger
	provider string
}

func (l keylessLedger) MayUse(_ context.Context, provider string) error {
	if provider == l.provider {
		return providers.ErrNoOperatorKey
	}
	return nil
}

func TestMedia_TheKeyAskedForIsTheStoredModelsNotTheYamls(t *testing.T) {
	for keyless, refused := range map[string]bool{"theirs": true, "cloud": false} {
		r := newMediaRig(t)
		r.tool.Ledger = keylessLedger{r.ledger, keyless}
		r.tool.Models = mediaFakeModels{engine: MediaEngine{Provider: "theirs", Model: "m", Stored: true, Images: r.engine}}
		res, err := r.tool.Execute(r.ctx, json.RawMessage(`{"op":"generate","profile":"photo","prompt":"x"}`))
		if err != nil || res.IsError != refused || strings.HasPrefix(res.Text, "Media: provider_key_missing: ") != refused || (len(r.engine.reqs) == 0) != refused {
			t.Errorf("no key for %s: %v %s", keyless, err, res.Text)
		}
	}
}

func TestMedia_AKeyOfTheCallersOwnThatCannotBeUsedIsNotWorthARetry(t *testing.T) {
	for _, cause := range []error{providers.ErrOwnProviderKey, providers.ErrCredentialUnusable} {
		r := newMediaRig(t)
		r.engine.errs = []error{fmt.Errorf("THEIR_API_KEY at theirs: %w", cause)}
		res, err := r.tool.Execute(r.ctx, json.RawMessage(`{"op":"generate","profile":"photo","prompt":"x"}`))
		if err != nil || !strings.HasPrefix(res.Text, "Media: provider_key_missing: ") || res.Error == nil || res.Error.Retryable || strings.Contains(res.Text, "THEIR") {
			t.Errorf("%v: %v %s", cause, err, res.Text)
		}
	}
}
