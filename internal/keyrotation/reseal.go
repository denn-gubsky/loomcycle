package keyrotation

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
// Counts of rows, and no names but those in Versions.
type Resealed struct {
	Store string `json:"store"`
	// Moved rows need the previous key no more; in a dry run, would not.
	Moved int64 `json:"moved"`
	// Unopened rows hold a value in use that names the previous key and does
	// not open under it for the row it is in. That value is left as it is.
	Unopened int64 `json:"unopened"`
	// Busy rows changed while the command ran, or are an OAuth credential
	// being refreshed or connected. Another run moves them.
	Busy int64 `json:"busy"`
	// Versions names the versions of Crypto keys that do not open, in the
	// rows this run looked at. The one place a name is given: the other
	// versions of such a key are good, and only its owner can tell whether
	// the bad one may be removed.
	Versions []UnopenedVersion `json:"versions,omitempty"`
}

// UnopenedVersion is one version of a Crypto key that neither key opens.
type UnopenedVersion struct {
	Tenant  string `json:"tenant"`
	Scope   string `json:"scope"`
	ScopeID string `json:"scope_id,omitempty"`
	Name    string `json:"name"`
	Version int    `json:"version"`
	// Retired versions are used by nothing and keep no key needed.
	Retired bool `json:"retired"`
}

type outcome int

const (
	moved outcome = iota
	unopened
	busy
	// settled: nothing in the row can be moved, and nothing that is left in
	// it needs the previous key.
	settled
)

// sealedRow is one stored row under the previous key.
type sealedRow struct {
	store string
	// id tells rows of a store apart between passes. It holds names: never
	// printed.
	id string
	// reseal prepares the row's write. It writes nothing itself.
	reseal func() (prepared, error)
}

// prepared is a row sealed again and not yet written.
type prepared struct {
	// write puts the row back if it is still what was read; nil when there is
	// nothing to write.
	write func(context.Context) (bool, error)
	// held: a value in use still needs the previous key and does not open.
	held     bool
	versions []UnopenedVersion
}

// Reseal moves every sealed value under the previous key to the current one.
// With write false it opens and seals each value and stores nothing.
//
// It is safe while servers run, once each of them has both keys, and safe to
// stop at any point: a row is one conditional write of all its values that
// open. The rows are the progress record, so a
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
	// versions are the unopened ones by credential, as last seen: a row that
	// has moved is not read again, and what was left in it still is.
	versions := map[string][]UnopenedVersion{}
	result := func() []Resealed {
		out := make([]Resealed, 0, len(sealedStores))
		for _, name := range sealedStores {
			out = append(out, Resealed{Store: name, Moved: movedRows[name], Unopened: last[name][unopened], Busy: last[name][busy]})
			if name == StoreCredentials {
				for _, id := range slices.Sorted(maps.Keys(versions)) {
					out[len(out)-1].Versions = append(out[len(out)-1].Versions, versions[id]...)
				}
			}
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
			o, bad, err := resealOne(ctx, r, write)
			if err != nil {
				return result(), fmt.Errorf("%s: %w", r.store, err)
			}
			if len(bad) > 0 {
				versions[r.id] = bad
			} else {
				delete(versions, r.id)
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
			again = again || o == moved || o == busy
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

func resealOne(ctx context.Context, r sealedRow, write bool) (outcome, []UnopenedVersion, error) {
	p, err := r.reseal()
	switch {
	case errors.Is(err, credential.ErrOAuthBusy):
		return busy, nil, nil
	case errors.Is(err, credential.ErrDecrypt):
		return unopened, nil, nil
	case err != nil:
		return 0, nil, err
	}
	if write && p.write != nil {
		if ok, err := p.write(ctx); err != nil {
			return 0, nil, err
		} else if !ok {
			return busy, nil, nil
		}
	}
	switch {
	case p.held:
		return unopened, p.versions, nil
	case p.write == nil:
		return settled, p.versions, nil
	}
	return moved, p.versions, nil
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
		out = append(out, sealedRow{StoreCredentials, fmt.Sprintf("%q %q %q %q", r.TenantID, r.Scope, r.ScopeID, r.Name), func() (prepared, error) {
			def, bad, err := k.sealer.ResealRow(r, time.Now())
			if err != nil {
				return prepared{}, err
			}
			var p prepared
			if def != nil {
				p.write = func(ctx context.Context) (bool, error) { return st.CredentialDefReseal(ctx, r, def) }
			}
			for _, v := range bad {
				p.held = p.held || (!v.Retired && k.needsPrevious(v.KeyID))
				p.versions = append(p.versions, UnopenedVersion{Tenant: r.TenantID, Scope: r.Scope, ScopeID: r.ScopeID, Name: r.Name, Version: v.Version, Retired: v.Retired})
			}
			return p, nil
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
		out = append(out, sealedRow{StoreTOTPSecrets, fmt.Sprintf("%q %q", r.TenantID, r.Subject), func() (prepared, error) {
			sealed, err := password.ResealTOTP(k.sealer, r.TenantID, r.Subject, r.Sealed)
			return prepared{write: func(ctx context.Context) (bool, error) { return st.UserTOTPReseal(ctx, r, sealed) }}, err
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
		out = append(out, sealedRow{StoreOIDCSigningKeys, fmt.Sprintf("%q %q", r.Alg, r.KID), func() (prepared, error) {
			sealed, err := k.sealer.ResealEnvelope(r.PrivateSealed, credential.OIDCSigningKeyIdentity(r.KID))
			return prepared{write: func(ctx context.Context) (bool, error) { return st.OIDCSigningKeyReseal(ctx, r, sealed) }}, err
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
		out = append(out, sealedRow{StoreQueuedSecrets, r.RunID, func() (prepared, error) {
			sealed, err := k.sealer.ResealEnvelope(r.Secrets, credential.QueuedSecretsIdentity(r.TenantID, r.RunID))
			return prepared{write: func(ctx context.Context) (bool, error) { return st.QueuedSecretsReseal(ctx, r, sealed) }}, err
		}})
	}
	return out, nil
}
