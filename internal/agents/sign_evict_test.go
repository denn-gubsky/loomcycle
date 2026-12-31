package agents

import (
	"encoding/json"
	"testing"
)

// Hashes computed by the code before `context.evict` existed. A definition
// that does not use the block must keep its hash, or every stored row of it
// stops matching.
func TestSign_ContextWithoutEvictKeepsItsHash(t *testing.T) {
	for overlay, want := range map[string]string{
		`{"name":"x"}`:              "sha256:0229d37e33daae149bf40543a5ce1db4459d10f830d5139279aa2bfd5f6485a1",
		`{"name":"x","context":{}}`: "sha256:0229d37e33daae149bf40543a5ce1db4459d10f830d5139279aa2bfd5f6485a1",
		`{"name":"x","context":{"mode":"recap","keep_last_n":4,"harvest_to_memory":true}}`: "sha256:4c43548d058b698a81775c3802a7c8fdb228548ea020586603e46abd4dc713e8",
	} {
		c, err := FromOverlay(json.RawMessage(overlay))
		if err != nil {
			t.Fatal(err)
		}
		if got := Sign(c); got != want {
			t.Errorf("%s: hash = %s, want %s", overlay, got, want)
		}
	}
}

func TestFromOverlay_ContextEvictIsContentIdentifying(t *testing.T) {
	seen := map[string]string{}
	// The empty block is the grant, so it differs from no block at all.
	for _, overlay := range []string{
		`{"name":"x"}`,
		`{"name":"x","context":{"evict":{}}}`,
		`{"name":"x","context":{"evict":{"apply":"now"}}}`,
		`{"name":"x","context":{"evict":{"apply":"deferred"}}}`,
	} {
		c, err := FromOverlay(json.RawMessage(overlay))
		if err != nil {
			t.Fatal(err)
		}
		h := Sign(c)
		if other, dup := seen[h]; dup {
			t.Errorf("%s hashes the same as %s", overlay, other)
		}
		seen[h] = overlay
		if again, _ := FromOverlay(json.RawMessage(overlay)); Sign(again) != h {
			t.Errorf("%s: the hash is not stable", overlay)
		}
	}
}
