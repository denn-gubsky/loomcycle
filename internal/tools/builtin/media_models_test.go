package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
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
