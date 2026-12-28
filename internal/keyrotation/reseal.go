package keyrotation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authgate/password"
	"github.com/denn-gubsky/loomcycle/internal/credential"
)

// resealPasses is how often Reseal reads the stores at most. A row another
// writer changed between the read and the write, or put back under the old key
// (a crypto key's rotation writes back the versions it read), is found by the
// next pass; one that keeps changing is left for the next run.
const resealPasses = 3

// resealPassWait is the pause before a pass that repeats rows: an OAuth
// refresh under way, or a writer at work, needs a moment to end.
const resealPassWait = 2 * time.Second

// sealedStores are the stores whose rows Reseal moves.
var sealedStores = [...]string{StoreCredentials, StoreTOTPSecrets, StoreOIDCSigningKeys, StoreQueuedSecrets}

// SealedRows counts the rows of one class in the stores Reseal moves.
func (s Status) SealedRows(c Class) int64 {
	var n int64
	for _, name := range sealedStores {
		n += s.Store(name).Rows(c)
	}
	return n
}

// Resealed is what a Reseal did, or in a dry run would do, in one store.
// Counts of rows, never names.
type Resealed struct {
	Store string `json:"store"`
	// Moved rows are now under the current key; in a dry run, would be.
	Moved int64 `json:"moved"`
	// Unopened rows name the previous key but do not open under it for the
	// row they are in. They are left as they are.
	Unopened int64 `json:"unopened"`
	// Busy rows changed while the command ran, or are an OAuth credential
	// being refreshed or connected. Another run moves them.
	Busy int64 `json:"busy"`
}

type outcome int

const (
	moved outcome = iota
	unopened
	busy
)

// sealedRow is one stored row under the previous key.
type sealedRow struct {
	store string
	// id tells rows of a store apart between passes. It holds names: never
	// printed.
	id string
	// reseal returns what writes the row back sealed under the current key.
	// It writes nothing itself.
	reseal func() (write func(context.Context) (bool, error), err error)
}

// Reseal moves every sealed value under the previous key to the current one.
// With write false it opens and seals each value and stores nothing.
//
// It is safe while servers run, once each of them has both keys, and safe to
// stop at any point: a row is one conditional write, all its values or none,
// and is under one key or the other. The rows are the progress record, so a
// second run finds what is left. On a store error it returns what was done
// before it.
func Reseal(ctx context.Context, st SurveyStore, keys Keys, write bool) ([]Resealed, error) {
	return reseal(ctx, st, keys, write, func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(resealPassWait):
			return nil
		}
	})
}

func reseal(ctx context.Context, st SurveyStore, keys Keys, write bool, wait func(context.Context) error) ([]Resealed, error) {
	movedRows := map[string]int64{}
	last := map[string]map[outcome]int64{}
	result := func() []Resealed {
		out := make([]Resealed, 0, len(sealedStores))
		for _, name := range sealedStores {
			out = append(out, Resealed{Store: name, Moved: movedRows[name], Unopened: last[name][unopened], Busy: last[name][busy]})
		}
		return out
	}
	done := map[string]bool{}
	for pass := 1; ; pass++ {
		rows, err := keys.sealedRows(ctx, st)
		if err != nil {
			return result(), err
		}
		last = map[string]map[outcome]int64{}
		again := false
		for _, r := range rows {
			o, err := resealOne(ctx, r, write)
			if err != nil {
				return result(), fmt.Errorf("%s: %w", r.store, err)
			}
			if o == moved {
				// A row put back under the old key and moved again is one row.
				if key := r.store + "\x00" + r.id; !done[key] {
					done[key] = true
					movedRows[r.store]++
				}
			} else {
				if last[r.store] == nil {
					last[r.store] = map[outcome]int64{}
				}
				last[r.store][o]++
			}
			again = again || o != unopened
		}
		if !write || !again || pass == resealPasses {
			return result(), nil
		}
		if slices.ContainsFunc(result(), func(r Resealed) bool { return r.Busy > 0 }) {
			if err := wait(ctx); err != nil {
				return result(), err
			}
		}
	}
}

func resealOne(ctx context.Context, r sealedRow, write bool) (outcome, error) {
	put, err := r.reseal()
	switch {
	case errors.Is(err, credential.ErrOAuthBusy):
		return busy, nil
	case errors.Is(err, credential.ErrDecrypt):
		return unopened, nil
	case err != nil:
		return 0, err
	case !write:
		return moved, nil
	}
	ok, err := put(ctx)
	if err != nil {
		return 0, err
	}
	if !ok {
		return busy, nil
	}
	return moved, nil
}

// needsPrevious reports whether any of a row's values is under the previous
// key.
func (k Keys) needsPrevious(ids ...string) bool {
	return slices.ContainsFunc(ids, func(id string) bool {
		return classify(id, k.currentID, k.previousID) == ClassPrevious
	})
}

// sealedRows lists the rows of every sealed store that need the previous key.
func (k Keys) sealedRows(ctx context.Context, st SurveyStore) ([]sealedRow, error) {
	var out []sealedRow
	creds, err := st.CredentialDefListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", StoreCredentials, err)
	}
	for _, r := range creds {
		if inUse, retired := credential.RowKeyIDs(r); !k.needsPrevious(append(inUse, retired...)...) {
			continue
		}
		out = append(out, sealedRow{StoreCredentials, fmt.Sprintf("%q %q %q %q", r.TenantID, r.Scope, r.ScopeID, r.Name), func() (func(context.Context) (bool, error), error) {
			def, err := k.sealer.ResealRow(r, time.Now())
			return func(ctx context.Context) (bool, error) { return st.CredentialDefReseal(ctx, r, def) }, err
		}})
	}
	totp, err := st.UserTOTPSealedList(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", StoreTOTPSecrets, err)
	}
	for _, r := range totp {
		if !k.needsPrevious(credential.SealedKeyID(r.Sealed)) {
			continue
		}
		out = append(out, sealedRow{StoreTOTPSecrets, fmt.Sprintf("%q %q", r.TenantID, r.Subject), func() (func(context.Context) (bool, error), error) {
			sealed, err := password.ResealTOTP(k.sealer, r.TenantID, r.Subject, r.Sealed)
			return func(ctx context.Context) (bool, error) { return st.UserTOTPReseal(ctx, r, sealed) }, err
		}})
	}
	signing, err := st.OIDCSigningKeyListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", StoreOIDCSigningKeys, err)
	}
	for _, r := range signing {
		if !k.needsPrevious(credential.SealedKeyID(r.PrivateSealed)) {
			continue
		}
		out = append(out, sealedRow{StoreOIDCSigningKeys, fmt.Sprintf("%q %q", r.Alg, r.KID), func() (func(context.Context) (bool, error), error) {
			sealed, err := k.sealer.ResealEnvelope(r.PrivateSealed, credential.OIDCSigningKeyIdentity(r.KID))
			return func(ctx context.Context) (bool, error) { return st.OIDCSigningKeyReseal(ctx, r, sealed) }, err
		}})
	}
	queued, err := st.QueuedSecretsList(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", StoreQueuedSecrets, err)
	}
	for _, r := range queued {
		if !k.needsPrevious(credential.SealedKeyID(r.Secrets)) {
			continue
		}
		out = append(out, sealedRow{StoreQueuedSecrets, r.RunID, func() (func(context.Context) (bool, error), error) {
			sealed, err := k.sealer.ResealEnvelope(r.Secrets, credential.QueuedSecretsIdentity(r.TenantID, r.RunID))
			return func(ctx context.Context) (bool, error) { return st.QueuedSecretsReseal(ctx, r, sealed) }, err
		}})
	}
	return out, nil
}
