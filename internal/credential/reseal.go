package credential

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
)

// Sealing stored values again under the current master key (RFC JE §4.2),
// so the previous one can be removed. A value is opened with the identity of
// the row it is stored in, never one read from the value, so a ciphertext
// copied between rows does not open and is not given a valid seal here.
// These functions change bytes in memory only: the caller writes them back,
// and only over the bytes it read.

// ErrOAuthBusy: an OAuth credential is being refreshed or connected right
// now, and must not be written until that ends.
var ErrOAuthBusy = errors.New("credential: an OAuth refresh or connect is under way")

// oauthLeaseMargin is how long past its end a lease still counts. The lease
// was written by another process's clock.
const oauthLeaseMargin = 30 * time.Second

// OIDCSigningKeyIdentity binds a sealed id_token signing key to its key id.
// The scope names the kind, so it cannot be opened as any other sealed value.
func OIDCSigningKeyIdentity(kid string) Identity {
	return Identity{Scope: "oidc_signing_key", Name: kid}
}

// QueuedSecretsIdentity binds a queued run's sealed secrets to one run of
// one tenant: a ciphertext copied onto another row does not open.
func QueuedSecretsIdentity(tenantID, runID string) Identity {
	return Identity{TenantID: tenantID, Scope: "queued_run", ScopeID: runID, Name: "run_secrets"}
}

// reseal opens sealed and seals the same bytes under the current key. A
// value already under it is returned as it is.
func (s *Sealer) reseal(sealed Sealed, id Identity) (Sealed, error) {
	if !s.NeedsReseal(sealed) {
		return sealed, nil
	}
	pt, err := s.Open(sealed, id)
	if err != nil {
		return Sealed{}, err
	}
	defer clear(pt)
	out, err := s.Seal(pt, id)
	if err != nil {
		return Sealed{}, err
	}
	// The old value is about to be replaced for good, so what replaces it is
	// proved to open first.
	back, err := s.Open(out, id)
	if err != nil {
		return Sealed{}, err
	}
	defer clear(back)
	if !bytes.Equal(back, pt) {
		return Sealed{}, errors.New("credential: a resealed value does not read back")
	}
	return out, nil
}

// ResealEnvelope returns the JSON of a stored envelope sealed again under the
// current key for the row id names.
func (s *Sealer) ResealEnvelope(envelope string, id Identity) (string, error) {
	var sealed Sealed
	if err := json.Unmarshal([]byte(envelope), &sealed); err != nil {
		return "", ErrDecrypt
	}
	out, err := s.reseal(sealed, id)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// UnopenedVersion is a version of a crypto key that no key held here opens.
type UnopenedVersion struct {
	Version int
	// Retired: below min_version, so nothing uses it any more.
	Retired bool
	// KeyID is the master key its envelope names.
	KeyID string
}

// ResealRow returns a credential row's definition with every value in it
// sealed again under the current key, and everything else in it unchanged,
// fields this release does not know included. A nil definition means there is
// nothing to write.
//
// A crypto key holds a value per version, and they do not stand or fall
// together: a retired version sealed under a key lost long ago is normal, and
// must not hold the others under the previous key. So each version that opens
// is moved and the others stay as they are and are returned. A row with one
// value that does not open is ErrDecrypt.
//
// An OAuth credential with a refresh or connect under way is ErrOAuthBusy:
// that ends in a conditional write over the definition as it is now, and
// losing that write loses the grant, because the authorization server has
// already retired the old refresh token.
func (s *Sealer) ResealRow(row credentialdef.Row, now time.Time) (json.RawMessage, []UnopenedVersion, error) {
	if row.Backend != BackendInline {
		return nil, nil, fmt.Errorf("credential: a %s credential holds no sealed value", row.Backend)
	}
	id := Identity{TenantID: row.TenantID, Scope: row.Scope, ScopeID: row.ScopeID, Name: row.Name}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(row.Definition, &fields); err != nil {
		return nil, nil, ErrDecrypt
	}
	moved := false
	var unopened []UnopenedVersion
	replace := func(in map[string]json.RawMessage, field string, sealed Sealed, bound []byte) error {
		if !s.NeedsReseal(sealed) {
			return nil
		}
		id.Bound = bound
		out, err := s.reseal(sealed, id)
		if err != nil {
			return err
		}
		moved = true
		in[field], err = json.Marshal(out)
		return err
	}
	switch defKind(row.Definition) {
	case kindCrypto:
		d, err := parseCryptoDef(row.Definition)
		if err != nil {
			return nil, nil, ErrDecrypt
		}
		if d.External != nil {
			if err := replace(fields, "external", *d.External, externalBound(d.Usage, d.KeyType, d.Backend)); err != nil {
				return nil, nil, err
			}
			break
		}
		var versions []map[string]json.RawMessage
		if err := json.Unmarshal(fields["versions"], &versions); err != nil || len(versions) != len(d.Versions) {
			return nil, nil, ErrDecrypt
		}
		for i, v := range d.Versions {
			if versions[i] == nil {
				return nil, nil, ErrDecrypt
			}
			err := replace(versions[i], "value", v.Value, cryptoBound(d.Usage, d.KeyType, v.Version))
			if errors.Is(err, ErrDecrypt) {
				unopened = append(unopened, UnopenedVersion{Version: v.Version, Retired: v.Version < d.MinVersion, KeyID: v.Value.KeyID})
				continue
			}
			if err != nil {
				return nil, nil, err
			}
		}
		if fields["versions"], err = json.Marshal(versions); err != nil {
			return nil, nil, err
		}
	case kindOAuth:
		d, err := parseOAuthDef(row.Definition)
		if err != nil || d.Secret == nil {
			return nil, nil, ErrDecrypt
		}
		if d.Lease != nil && now.Before(d.Lease.Until.Add(oauthLeaseMargin)) {
			return nil, nil, ErrOAuthBusy
		}
		if err := replace(fields, "secret", *d.Secret, oauthBound(d.Config, d.AllowedURLs)); err != nil {
			return nil, nil, err
		}
	default:
		var d inlineDefinition
		if err := json.Unmarshal(row.Definition, &d); err != nil {
			return nil, nil, ErrDecrypt
		}
		if err := replace(fields, "value", d.Value, boundURLs(d.AllowedURLs)); err != nil {
			return nil, nil, err
		}
	}
	if !moved {
		return nil, unopened, nil
	}
	def, err := json.Marshal(fields)
	return def, unopened, err
}
