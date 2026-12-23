package http

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// mediaPurposes are the ledger purposes media.max_cost_per_tenant_month sums.
var mediaPurposes = []string{store.UsagePurposeImageGeneration, store.UsagePurposeSoundGeneration, store.UsagePurposeMusicGeneration}

// MediaLedger is the Media tool's view of this server's pricing table, usage
// ledger, token budgets and credentials.
func (s *Server) MediaLedger() builtin.MediaLedger { return mediaLedger{s} }

type mediaLedger struct{ s *Server }

// ImageReencoder is what fits a picture a model is shown, the conversion
// workers when there are any. Read it after SetConverter.
func (s *Server) ImageReencoder() tools.ImageReencoder { return s.imageReencoder }

// Price asks the tables of callPricing. A tenant's price in another currency
// than the money limits' is passed over: they could not count it.
func (l mediaLedger) Price(ctx context.Context, source, provider, model string, n config.GenerationCounts) (float64, string, bool) {
	tables := l.s.callPricing(ctx, tools.RunIdentity(ctx).TenantID, source)
	operators := tables[len(tables)-1]
	for _, t := range tables[:len(tables)-1] {
		if cost, currency, ok := t.CostGeneration(provider, model, n); ok && currency == operators.DefaultCurrency() {
			return cost, currency, true
		}
	}
	return operators.CostGeneration(provider, model, n)
}

func (l mediaLedger) Charge(ctx context.Context, c builtin.MediaCharge) error {
	row, ok := sideCallRow(ctx)
	if !ok || l.s.store == nil {
		return errors.New("no run or no store to charge the call to")
	}
	row.Purpose, row.Provider, row.Model = c.Purpose, c.Provider, c.Model
	row.CredentialSource, row.CredentialScopeID = cmp.Or(c.CredentialSource, "operator"), c.CredentialScopeID
	row.InputTokens, row.OutputTokens, row.Pieces = c.InputTokens, c.OutputTokens, int64(c.Pieces)
	row.AudioSeconds = c.Seconds
	if c.Priced {
		row.Cost, row.CostCurrency = c.Cost, c.Currency
	}
	_, err := l.s.appendUsageRow(ctx, row)
	return err
}

// MonthSpent sums what the ledger holds, pruned rows included, in the money
// limits' currency. Load refuses a profile priced in another one.
func (l mediaLedger) MonthSpent(ctx context.Context, from time.Time) (float64, error) {
	if l.s.store == nil {
		return 0, errors.New("no store")
	}
	tenant := tools.RunIdentity(ctx).TenantID
	// Grouped by tenant and matched here: to the query an empty tenant means
	// every tenant, and the shared tenant's name is empty.
	rows, err := l.s.store.UsageReport(ctx, store.UsageQuery{
		TenantID: tenant, From: from, GroupBy: []store.UsageDimension{store.UsageByTenant},
		Filters: map[store.UsageDimension][]string{store.UsageByPurpose: mediaPurposes},
	})
	if err != nil {
		return 0, err
	}
	currency, sum := l.s.operatorPricing(ctx).DefaultCurrency(), 0.0
	for _, r := range rows {
		if r.TenantID == tenant && r.Currency == currency {
			sum += r.Cost
		}
	}
	return sum, nil
}

func (l mediaLedger) TokenBudgetRefusal(ctx context.Context) string {
	rid := tools.RunIdentity(ctx)
	dec := l.s.limits.Check(rid.TenantID, rid.UserID)
	if dec.Allowed {
		return ""
	}
	if dec.Refusal != nil && dec.Refusal.Message != "" {
		return dec.Refusal.Message
	}
	return "a hard token limit is reached"
}

func (l mediaLedger) MayUse(ctx context.Context, provider string) error {
	rid := tools.RunIdentity(ctx)
	if rid.OperatorKeyRestricted && !l.s.providerKeyable(ctx, provider, rid.TenantID, tools.AgentName(ctx), rid.UserID) {
		return providers.ErrOperatorKeyForbidden
	}
	keys := &runKeys{ctx: ctx, tenantID: rid.TenantID, agentName: tools.AgentName(ctx), userID: rid.UserID}
	if l.s.checkOwnKey(keys, provider) != nil {
		return providers.ErrNoOperatorKey
	}
	return nil
}

// restartMediaOnTurn is onSteer, which the loop calls at each message a person
// sends the run and at no wake from a surface or a channel, with the tree's
// media counts started again first: only for the interactive run at the root.
// A message to a sub-agent must not lift the tree's bound.
func restartMediaOnTurn(ctx context.Context, interactive bool, onSteer func(steer.Message)) func(steer.Message) {
	if root := tools.RunIdentity(ctx).RootRunID; !interactive || (root != "" && root != tools.RunID(ctx)) {
		return onSteer
	}
	return func(m steer.Message) {
		builtin.RestartMediaBudget(ctx)
		if onSteer != nil {
			onSteer(m)
		}
	}
}

// mediaTool is the Media tool this server offers, nil when it offers none.
func (s *Server) mediaTool() *builtin.Media {
	for _, t := range s.tools {
		if m, ok := t.(*builtin.Media); ok {
			return m
		}
	}
	return nil
}
