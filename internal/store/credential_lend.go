package store

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/runident"
)

// EncodeCredentialLend is how both stores keep a run's credential lend (RFC
// IK) in runs.credential_lend: a JSON object, or "" for none. One function for
// both, so they cannot drift.
func EncodeCredentialLend(l *runident.CredentialLend) string {
	if l == nil || l.Parent == "" {
		return ""
	}
	b, err := json.Marshal(l)
	if err != nil {
		return ""
	}
	return string(b)
}

// DecodeCredentialLend reads runs.credential_lend back. A value that does not
// parse, or names no parent, is no lend: the run then resolves every name as
// a run that was lent nothing does.
func DecodeCredentialLend(s string) *runident.CredentialLend {
	if s == "" {
		return nil
	}
	var l runident.CredentialLend
	if err := json.Unmarshal([]byte(s), &l); err != nil || l.Parent == "" || l.Child == "" {
		return nil
	}
	return &l
}
