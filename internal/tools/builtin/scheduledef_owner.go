package builtin

import (
	"context"
	"encoding/json"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ScheduleOwnerView is a schedule's recorded owner as the schedule listings
// report it (RFC HO D7). A fire runs under the owner's (tenant, subject)
// rules; the token that wrote the schedule is provenance only, so a schedule
// outlives it. TokenRetired lets an operator find the schedules whose author
// can no longer sign in with that token: true when it no longer
// authenticates (retired, expired or removed), false while it does, absent
// when no token was recorded or its status is not the caller's to see.
type ScheduleOwnerView struct {
	TenantID     string `json:"tenant_id"`
	Subject      string `json:"subject"`
	TokenDefID   string `json:"token_def_id,omitempty"`
	TokenRetired *bool  `json:"token_retired,omitempty"`
}

// ScheduleOwners returns the recorded owner of each row that has one, keyed
// by def_id, looking every owner token up in one store call.
//
// allTenants is whether the caller sees every tenant (an admin). Anyone else
// learns a token's status only when the owner is of the schedule's own
// tenant: a schedule an admin of another tenant wrote into this one names
// that admin's token, whose status is not this tenant's business.
//
// A failed token lookup leaves TokenRetired absent on every row and returns
// the error beside the owners, so a listing can still be served.
func ScheduleOwners(ctx context.Context, st store.Store, rows []store.ScheduleDefRow, allTenants bool, now time.Time) (map[string]ScheduleOwnerView, error) {
	owners := map[string]ScheduleOwnerView{}
	refs := map[string]*authz.SubjectRef{}
	var tokenIDs []string
	seen := map[string]bool{}
	for _, r := range rows {
		var def struct {
			ACLOwner *authz.SubjectRef `json:"acl_owner"`
		}
		if json.Unmarshal(r.Definition, &def) != nil || def.ACLOwner == nil {
			continue
		}
		refs[r.DefID] = def.ACLOwner
		id := def.ACLOwner.TokenDefID
		if id == "" || seen[id] || (!allTenants && def.ACLOwner.TenantID != r.TenantID) {
			continue
		}
		seen[id] = true
		tokenIDs = append(tokenIDs, id)
	}
	var tokens map[string]store.OperatorTokenDefRow
	var err error
	if len(tokenIDs) > 0 {
		tokens, err = st.OperatorTokenDefGetMany(ctx, tokenIDs)
	}
	for _, r := range rows {
		ref, ok := refs[r.DefID]
		if !ok {
			continue
		}
		v := ScheduleOwnerView{TenantID: ref.TenantID, Subject: ref.Subject, TokenDefID: ref.TokenDefID}
		if ref.TokenDefID != "" && err == nil && (allTenants || ref.TenantID == r.TenantID) {
			tok, found := tokens[ref.TokenDefID]
			switch {
			case !found:
				// Removed: an expired token's row is swept away in time.
				v.TokenRetired = ptrTo(true)
			case tok.TenantID != ref.TenantID:
				// The record and the token disagree; say nothing.
			default:
				v.TokenRetired = ptrTo(!tok.ValidAt(now))
			}
		}
		owners[r.DefID] = v
	}
	return owners, err
}

func ptrTo[T any](v T) *T { return &v }
