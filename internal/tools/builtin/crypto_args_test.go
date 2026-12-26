package builtin

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The dispatcher refuses an argument that an op's help page does not list and
// a sibling op's does, so a page that leaves out an argument the op reads
// makes the op unusable with it. `verify` was: its page named key, cred and
// run in nested bullets, so no held key could verify anything.
func TestArgumentCheck_AcceptsEveryArgumentACryptoOpReads(t *testing.T) {
	set := bundledHelp(t)
	d := tools.NewDispatcher([]tools.Tool{&Crypto{}, &Context{Help: set}})
	const held = "key cred run key_scope key_type key_encoding derive "
	for op, args := range map[string]string{
		"encrypt":    held + "public_key plaintext from to input_encoding context format",
		"decrypt":    held + "version ciphertext from to context sensitive output_encoding",
		"rewrap":     held + "version ciphertext from to context to_key to_key_scope format",
		"mac":        held + "data from input_encoding output_encoding",
		"verify_mac": held + "data from input_encoding mac",
		"sign":       held + "data from input_encoding format",
		"verify":     held + "public_key signature data from input_encoding",
		"public_key": held + "version",
		"totp":       held + "digits period",
		"hash":       "data from input_encoding algorithm output_encoding",
		"random":     "kind length output_encoding",

		"hash_password":   "password",
		"verify_password": "password password_hash",
	} {
		for _, arg := range strings.Fields(args) {
			in, _ := json.Marshal(map[string]any{"op": op, arg: "x"})
			if msg, refused := d.ArgumentRefusal("Crypto", in); refused {
				t.Errorf("%s refuses its own argument %q: %s", op, arg, msg)
			}
		}
	}
	// The check still works: another op's argument is refused.
	if _, refused := d.ArgumentRefusal("Crypto", json.RawMessage(`{"op":"hash","password":"x"}`)); !refused {
		t.Error("hash accepts password, which is hash_password's")
	}
}
