package keyrotation

import (
	"context"
	"fmt"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Left names one token, or one person's password or recovery codes, that
// still needs the previous key. Apart from Status on purpose: the HTTP route
// returns a Status and must never be able to carry these.
type Left struct {
	Store string `json:"store"`
	Key   Class  `json:"key"`
	// DefID is the token's def id; empty for a person's rows.
	DefID   string `json:"def_id,omitempty"`
	Tenant  string `json:"tenant"`
	Subject string `json:"subject"`
	Rows    int64  `json:"rows"`
}

// ListLeft names what only its owner can move: `secrets status --list`.
func ListLeft(ctx context.Context, st SurveyStore, keys Keys) ([]Left, error) {
	var out []Left
	tokens, err := liveTokens(ctx, st)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", StoreOperatorTokens, err)
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i].DefID < tokens[j].DefID })
	for _, r := range tokens {
		if c, ok := keys.tokenClass(r.TokenHash); ok && c == ClassPrevious {
			out = append(out, Left{Store: StoreOperatorTokens, Key: c, DefID: r.DefID, Tenant: r.TenantID, Subject: r.Subject, Rows: 1})
		}
	}
	people := func(name string, holders []store.PepperHolder, class func(string) Class) {
		for _, h := range holders {
			c := class(h.PepperKID)
			if c == ClassPrevious || (c == ClassNotRecorded && keys.previousID != "") {
				out = append(out, Left{Store: name, Key: c, Tenant: h.TenantID, Subject: h.Subject, Rows: h.Rows})
			}
		}
	}
	holders, err := st.UserCredentialPepperHolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", StorePasswords, err)
	}
	people(StorePasswords, holders, func(kid string) Class { return classify(kid, keys.currentPW, keys.previousPW) })
	holders, err = st.UserRecoveryCodePepperHolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", StoreRecoveryCodes, err)
	}
	people(StoreRecoveryCodes, holders, keys.recoveryClass)
	return out, nil
}
