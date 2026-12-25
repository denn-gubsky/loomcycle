package auth

import (
	"strings"
	"testing"
)

// LooksMinted decides what the worker endpoint leaves unpaced, so it must
// accept every minted token and refuse a hand-set secret, one that borrows the
// prefix included.
func TestLooksMinted_AcceptsMintedTokensAndNoShortOne(t *testing.T) {
	for i := 0; i < 200; i++ {
		tok, _, err := MintToken()
		if err != nil {
			t.Fatal(err)
		}
		if !LooksMinted(tok) {
			t.Fatalf("a minted token of %d characters was refused", len(tok))
		}
	}
	for name, s := range map[string]string{
		"empty": "", "prefix only": TokenPrefix, "short": TokenPrefix + "abc",
		"no prefix":      strings.Repeat("a", 44),
		"not base58":     TokenPrefix + strings.Repeat("a", 43) + "0",
		"not base58 mid": TokenPrefix + strings.Repeat("a", 20) + "-" + strings.Repeat("a", 23),
	} {
		if LooksMinted(s) {
			t.Errorf("%s: taken for a minted token", name)
		}
	}
}
