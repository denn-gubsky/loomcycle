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

// RowKeyIDs returns the key id of every value sealed in a credential row:
// one for an ordinary credential, one per version of a crypto key, one for
// the reference to a KMS key, one for an OAuth credential that holds a
// secret. A row that seals nothing (an external pointer, an OAuth credential
// never connected, a crypto key whose versions are all gone) returns none. A
// definition that cannot be read returns "", which no key matches.
func RowKeyIDs(row credentialdef.Row) []string {
	if row.Backend != BackendInline {
		return nil
	}
	switch defKind(row.Definition) {
	case kindCrypto:
		var d cryptoDefinition
		if err := json.Unmarshal(row.Definition, &d); err != nil {
			return []string{""}
		}
		var ids []string
		for _, v := range d.Versions {
			ids = append(ids, v.Value.KeyID)
		}
		if d.External != nil {
			ids = append(ids, d.External.KeyID)
		}
		return ids
	case kindOAuth:
		var d oauthDefinition
		if err := json.Unmarshal(row.Definition, &d); err != nil {
			return []string{""}
		}
		if d.Secret == nil {
			return nil
		}
		return []string{d.Secret.KeyID}
	default:
		var d inlineDefinition
		if err := json.Unmarshal(row.Definition, &d); err != nil {
			return []string{""}
		}
		return []string{d.Value.KeyID}
	}
}
