package credential

import (
	"encoding/json"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
)

// Which master key a stored value was sealed under (RFC JE), read from the
// key id beside it. Nothing here opens a value, so a survey of a whole
// database holds no secret at any point.

// KeyID is the id of a master key (LOOMCYCLE_SECRET_KEY or its _PREVIOUS),
// parsed as NewSealer parses it: what every value sealed under it names, and
// what an operator compares between two processes. It is a truncated SHA-256
// of 32 random bytes, so it does not help to find the key. "" for an empty
// key.
func KeyID(secretKeyB64 string) (string, error) {
	if strings.TrimSpace(secretKeyB64) == "" {
		return "", nil
	}
	kek, err := decodeKey(secretKeyB64)
	if err != nil {
		return "", err
	}
	return keyID(kek), nil
}

// SealedKeyID is the key id a stored envelope names, "" when the text is not
// an envelope or names none: no key opens such a value.
func SealedKeyID(envelope string) string {
	var s Sealed
	if err := json.Unmarshal([]byte(envelope), &s); err != nil {
		return ""
	}
	return s.KeyID
}

// RowKeyIDs returns the key id of every value sealed in a credential row. A
// row that seals nothing (an external pointer, an OAuth credential never
// connected, a crypto key whose versions are all gone) has none. A definition
// that cannot be read gives "", which no key matches.
//
// inUse holds what the row needs to work: the value of an ordinary or an
// OAuth credential, the reference to a KMS key, and each version of a crypto
// key from min_version on. retired holds a crypto key's versions below it,
// which nothing resolves again (min_version is only ever raised): one of
// those that no key opens takes nothing away from the credential.
func RowKeyIDs(row credentialdef.Row) (inUse, retired []string) {
	if row.Backend != BackendInline {
		return nil, nil
	}
	switch defKind(row.Definition) {
	case kindCrypto:
		var d cryptoDefinition
		if err := json.Unmarshal(row.Definition, &d); err != nil {
			return []string{""}, nil
		}
		for _, v := range d.Versions {
			if v.Version < d.MinVersion {
				retired = append(retired, v.Value.KeyID)
			} else {
				inUse = append(inUse, v.Value.KeyID)
			}
		}
		if d.External != nil {
			inUse = append(inUse, d.External.KeyID)
		}
		return inUse, retired
	case kindOAuth:
		var d oauthDefinition
		if err := json.Unmarshal(row.Definition, &d); err != nil {
			return []string{""}, nil
		}
		if d.Secret == nil {
			return nil, nil
		}
		return []string{d.Secret.KeyID}, nil
	default:
		var d inlineDefinition
		if err := json.Unmarshal(row.Definition, &d); err != nil {
			return []string{""}, nil
		}
		return []string{d.Value.KeyID}, nil
	}
}
