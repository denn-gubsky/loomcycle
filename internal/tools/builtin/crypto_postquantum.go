package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/cryptoops"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// PostQuantumPolicy is crypto.post_quantum (RFC JD §5.4): what to do about the
// elliptic-curve and RSA key types, which a quantum computer would break.
// allow says nothing; warn (the default, and the empty value) says so when
// such a key is made; require refuses to make one, and to encrypt or sign with
// one already there. Decrypting and verifying always go on: refusing them
// would lose data and protect nothing.
type PostQuantumPolicy string

func (p PostQuantumPolicy) requires() bool { return p == config.PostQuantumRequire }

// refusesUse refuses an op that would make something new under a vulnerable
// key: a ciphertext or a signature.
func (p PostQuantumPolicy) refusesUse(k cryptoops.KeyType, op string) (tools.Result, bool) {
	if !p.requires() || !k.QuantumVulnerable() {
		return tools.Result{}, false
	}
	switch op {
	case cryptoops.OpEncrypt, cryptoops.OpRewrap, cryptoops.OpSign:
		return errPermission(fmt.Sprintf("%s: this deployment requires post-quantum keys, and a quantum computer would break %s", op, k), replacementHint(k)), true
	}
	return tools.Result{}, false
}

// refusesNew refuses a new key, or a new version of a key, of a vulnerable type.
func (p PostQuantumPolicy) refusesNew(op string, k cryptoops.KeyType) (tools.Result, bool) {
	if !p.requires() || !k.QuantumVulnerable() {
		return tools.Result{}, false
	}
	return errPermission(fmt.Sprintf("%s: this deployment requires post-quantum keys, and a quantum computer would break %s", op, k), replacementHint(k)), true
}

// warning is the note a new vulnerable key carries, "" for none.
func (p PostQuantumPolicy) warning(k cryptoops.KeyType) string {
	r := k.Replacement()
	if p == config.PostQuantumAllow || r == "" {
		return ""
	}
	if k.IsSigning() {
		return fmt.Sprintf("a quantum computer could forge %s signatures, which matters for one that must hold for years; use %s unless the other side cannot verify it (Git hosts cannot)", k, r)
	}
	return fmt.Sprintf("a quantum computer would break %s, and what is encrypted to it today can be kept until then; use %s unless the other side cannot", k, r)
}

func replacementHint(k cryptoops.KeyType) string {
	if k.IsSigning() {
		return fmt.Sprintf("Use an %s key; verify still works with the old one.", k.Replacement())
	}
	return fmt.Sprintf("Use an %s key. Move what an old key encrypted with rewrap and to_key; decrypt still works.", k.Replacement())
}

// rewrapTo moves a ciphertext to another crypto key: it is opened with its own
// key and sealed under to_key, and the plaintext never leaves this process.
// A key's type is fixed, so this is how data leaves an old type. The run must
// be allowed both keys: the first as for decrypt, the second as for encrypt.
//
// context is the associated data of both sides. A JWE carries none, so for a
// JWE it applies to the new ciphertext only.
func (c *Crypto) rewrapTo(ctx context.Context, k *cryptoKey, tenant string, in cryptoInput, env *cryptoops.Envelope, ref keyRef, ev *audit.Event) tools.Result {
	toRef, res, ok := parseKeyRef(keyRef{Name: in.ToKey, Scope: in.ToKeyScope}, nil)
	if !ok {
		return res
	}
	// The second key's use is its own audit record, a refused one included:
	// rewrapping is a decrypt with one key and an encrypt with the other.
	toEv := *ev
	toEv.CryptoOp, toEv.TargetName = "rewrap_to", in.ToKey
	toEv.CryptoSource, toEv.CryptoScope, toEv.CryptoKeyType, toEv.CryptoVersion = "", in.ToKeyScope, "", 0
	refuse := func(r tools.Result) tools.Result {
		c.record(ctx, &toEv, true)
		return r
	}
	to, res, ok := c.resolveKey(ctx, toRef, nil)
	if !ok {
		return refuse(res)
	}
	toEv.CryptoSource, toEv.CryptoScope = sourceWord(to.source), to.scope
	toEv.CryptoKeyType, toEv.CryptoVersion = string(to.keyType), to.current
	if !to.keyType.Allows(cryptoops.OpEncrypt) {
		return refuse(errValidation(fmt.Sprintf("rewrap: to_key %q is a %s key, which cannot encrypt", in.ToKey, to.keyType), "Name a key that encrypts."))
	}
	if res, refused := c.PostQuantum.refusesUse(to.keyType, cryptoops.OpRewrap); refused {
		return refuse(res)
	}
	if in.Ciphertext == "" {
		return errValidation("rewrap: ciphertext is required", "")
	}

	src := in
	if env == nil && cryptoops.IsJWE(strings.TrimSpace(in.Ciphertext)) {
		src.Context = ""
	}
	var (
		pt   []byte
		from int
	)
	if k.ext != nil {
		if pt, from, res, ok = c.openExternal(ctx, k, tenant, src, env, ref); !ok {
			return res
		}
	} else if pt, from, ok = c.open(k, tenant, src, env, ref); !ok {
		return didNotDecrypt()
	}
	// This key did its part, whatever the new one says below.
	ev.CryptoVersion, ev.CryptoOutcome = from, "ok"

	enc := cryptoInput{Op: cryptoops.OpEncrypt, Plaintext: base64.StdEncoding.EncodeToString(pt), InputEncoding: "base64",
		Context: in.Context, Format: in.Format}
	if to.ext != nil {
		res = c.execExternal(ctx, to, tenant, enc, nil, toRef, &toEv)
	} else {
		res = c.encrypt(to, tenant, enc, &toEv)
	}
	c.record(ctx, &toEv, res.IsError)
	if res.IsError {
		return res
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		return errTransient("rewrap failed", "Try again.")
	}
	out["from_key"], out["from_version"], out["key"] = k.name, from, to.name
	return cryptoJSON(out)
}
