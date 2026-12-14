// Package useraddr picks the address a person is named by outside loomcycle:
// a commit's author (RFC ID part A) and an OpenID Connect email claim (part
// C). The user record holds no address; each sign-in identity carries the
// one its gate reported, and whether the gate says it is verified.
package useraddr

import (
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Verified is the address on the most recently used identity in ids whose
// gate reports it verified, among gates (nil trusts every gate). ok is false
// when there is none. "Verified" is only what the gate says: an OIDC gate
// reads the email_verified claim, while some OAuth gates mark any address
// verified, which is why an operator may narrow the gates trusted.
func Verified(ids []store.UserIdentityRow, gates []string) (email string, ok bool) {
	var best *store.UserIdentityRow
	for i := range ids {
		id := &ids[i]
		if !id.EmailVerified || !Usable(id.Email) {
			continue
		}
		if gates != nil && !slices.Contains(gates, id.Gate) {
			continue
		}
		// Most recently used first; a tie goes to the gate name, so the
		// choice does not depend on the order the store returns.
		if best == nil || id.LastLoginAt.After(best.LastLoginAt) ||
			id.LastLoginAt.Equal(best.LastLoginAt) && id.Gate < best.Gate {
			best = id
		}
	}
	if best == nil {
		return "", false
	}
	return best.Email, true
}

// Usable reports whether s can stand as an address: one @ with text on both
// sides, and nothing a commit header or a mail header cannot carry.
func Usable(s string) bool {
	at := strings.IndexByte(s, '@')
	return at > 0 && at < len(s)-1 && strings.Count(s, "@") == 1 && !strings.ContainsAny(s, "<> \t\n\r\x00")
}
