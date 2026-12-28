package builtin

import (
	"context"
	"crypto"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/cryptoops"
	"github.com/denn-gubsky/loomcycle/internal/kms"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// Crypto is the in-run cryptography tool (RFC EP): encrypt, decrypt, sign,
// verify, MAC, TOTP, hash and random, with keys the RUNTIME holds. The model
// names a key; the tool opens it here, uses it and returns only the result.
// Key material never reaches a tool result, a transcript, a log line or an
// audit record.
//
// A key comes from one of three places, and every one is gated by the run's
// crypto_scopes (RunPolicy.Crypto):
//   - a crypto-key credential, named by string: versioned, its type sealed in;
//   - an ordinary stored credential used as key material ({"cred": name});
//   - a credential the run's caller passed on the run ({"run": name}).
//
// Keyless ops (hash, random) need no scope.
type Crypto struct {
	// Engine resolves stored keys. Nil: every keyed op on a stored key refuses
	// (run credentials and keyless ops still work).
	Engine *credential.Engine
	// Audit records every keyed op. Nil: NopSink.
	Audit audit.Sink
	// MaxBytes caps each data argument (default 1 MiB).
	MaxBytes int
	// MaxOpsPerRun caps the ops one run may make (default 100).
	MaxOpsPerRun int
	// Memory and Docs are the stores a `from` / `to` reference reads and
	// writes (memory: and document:), through their own scope checks. Nil:
	// such a reference is refused. Pointers, read at call time, because the
	// tools' own stores are bound after construction.
	Memory *Memory
	Docs   *Document
	// KMS reaches keys held in an external KMS (shared with CredentialDef).
	// Nil: such a key is refused.
	KMS *KMSAccess
	// Workspaces is the workspace bookkeeping a workspace:<name>:<path>
	// from or to reaches (RFC GW P2 §3.4), under the run's workspace grant
	// and the Workspace pre-hooks (via "Crypto"). Nil: such a reference is
	// refused.
	Workspaces *lifecycle.Manager

	// PostQuantum is crypto.post_quantum; the empty value is warn.
	PostQuantum PostQuantumPolicy

	budget runBudget
	stats  cryptoStats
}

// CryptoToolName is the in-band tool name (tools:[Crypto]).
const CryptoToolName = "Crypto"

// CryptoPlaintextField is encrypt's input carrying the plaintext, and
// CryptoPasswordField the password ops' password. Both are masked out of the
// persisted tool call: the event is stored before the tool runs, so the mask,
// not a later registration, is what keeps them out.
const (
	CryptoPlaintextField = "plaintext"
	CryptoPasswordField  = "password"
)

const (
	defaultCryptoMaxBytes     = 1 << 20
	defaultCryptoMaxOpsPerRun = 100
)

func (c *Crypto) Name() string { return CryptoToolName }

func (c *Crypto) Description() string {
	return "Encrypt, decrypt, sign, verify, MAC, one-time codes, hashing and random values, with keys the runtime holds " +
		"(see Context op=help topic=Crypto). You name a key; its material is never shown to you. A key is a crypto key " +
		"stored with CredentialDef (key), an ordinary stored credential used as key material (cred), or a credential your " +
		"run's caller passed (run); which of those your run may use is its crypto scope. You can also encrypt to someone " +
		"else's public key, and read input from or write output to a file, memory key or document chunk (from / to) so " +
		"the data never passes through you. Ops: encrypt, decrypt, rewrap, mac, verify_mac, sign, verify, public_key, " +
		"totp, hash, random, hash_password, verify_password. Read the op's help (Context op=help topic=Crypto.<op>) " +
		"before your first call."
}

const cryptoInputSchema = `{
  "type": "object",
  "properties": {
    "op":         {"type": "string", "enum": ["encrypt","decrypt","rewrap","mac","verify_mac","sign","verify","public_key","totp","hash","random","hash_password","verify_password"], "description": "The operation."},
    "key":        {"type": "string", "description": "A crypto key stored with CredentialDef, by name. Its type and versions are stored with it. Give exactly one of key, cred, run (decrypt and rewrap of an envelope may omit all three)."},
    "cred":       {"type": "string", "description": "An ordinary stored credential, by name, used as key material. Needs key_type."},
    "run":        {"type": "string", "description": "A credential your run's caller passed with the run, by name, used as key material. Needs key_type."},
    "key_scope":  {"type": "string", "enum": ["agent","user","tenant"], "description": "key and cred only: which scope's key to use. Needed only when more than one scope your run may use holds one of that name; an envelope already records it."},
    "key_type":   {"type": "string", "enum": ["aes-256-gcm","xchacha20-poly1305","hmac-sha256","hmac-sha512","ed25519","ecdsa-p256","totp","mlkem768-x25519","mlkem1024-p384","ml-dsa-44","ml-dsa-65","ml-dsa-87","x25519","rsa-oaep-2048","rsa-oaep-3072","rsa-oaep-4096","rsa-pss-2048","rsa-pss-3072","rsa-pss-4096"], "description": "cred and run only: what kind of key the value is."},
    "key_encoding": {"type": "string", "enum": ["raw","base64","hex","base32","pem"], "description": "cred and run only: how the value is written (default by key_type: base64 for AEAD, HMAC, mlkem and ml-dsa types, base32 for totp, pem for the other asymmetric types; an ml-dsa PEM is recognised)."},
    "derive":     {"type": "boolean", "description": "cred and run only: true derives an AEAD or HMAC key from any secret instead of reading the value as a key."},
    "version":    {"type": "integer", "description": "key only: a version of the crypto key, for public_key or a raw ciphertext. Default: the current version (decrypt of raw ciphertext tries every usable version)."},
    "plaintext":  {"type": "string", "description": "encrypt: what to encrypt. Text, or base64 bytes with input_encoding base64. Masked from the stored transcript."},
    "ciphertext": {"type": "string", "description": "decrypt, rewrap: what encrypt returned."},
    "data":       {"type": "string", "description": "mac, verify_mac, sign, verify, hash: the data. Text, or base64 bytes with input_encoding base64."},
    "input_encoding":  {"type": "string", "enum": ["text","base64"], "description": "How plaintext / data is written (default text)."},
    "output_encoding": {"type": "string", "enum": ["hex","base64","text"], "description": "decrypt: text (default when the result is valid UTF-8) or base64. mac, hash, random bytes: hex (default) or base64."},
    "context":    {"type": "string", "description": "encrypt, decrypt, rewrap: optional associated data. A ciphertext made with a context decrypts only with the same context. Use it to tie a value to the record or field it belongs to. Not with format jwe."},
    "format":     {"type": "string", "enum": ["envelope","raw","jws","jwe"], "description": "encrypt: envelope (default for symmetric and mlkem keys, self-describing), raw (base64 of the sealed bytes) or jwe (aes-256-gcm and mlkem keys; the only form for x25519, rsa-oaep and public_key). rewrap with to_key: the new ciphertext's form, as encrypt with that key. sign: raw (default for signing keys) or jws (the only form for a MAC key)."},
    "sensitive":  {"type": "boolean", "description": "decrypt: true keeps the plaintext out of the stored transcript. You still read it in this turn."},
    "mac":        {"type": "string", "description": "verify_mac: the MAC to check, hex or base64."},
    "signature":  {"type": "string", "description": "verify: a raw signature (base64) or a JWS token (pass the token here and leave data empty)."},
    "public_key": {"type": "string", "description": "verify: a PEM or JWK public key, in place of key, for a signer whose key this deployment does not hold. encrypt: a JWK (AKP, HPKE-9 or HPKE-10) of an mlkem key, or a PEM or JWK X25519 or RSA public key, to encrypt to (the result is a JWE only that key's holder can open)."},
    "to_key":     {"type": "string", "description": "rewrap: move the ciphertext to this other crypto key instead of its own key's current version, for example from an rsa-oaep key to an mlkem768-x25519 one. Your run needs the scopes of both keys."},
    "to_key_scope": {"type": "string", "enum": ["agent","user","tenant"], "description": "rewrap with to_key: which scope's key, when more than one your run may use holds that name."},
    "from":       {"type": "string", "description": "Read the op's input from a store instead of plaintext, ciphertext or data: volume:<path> (or volume:<name>:<path>), memory:<scope>/<key>, document:<scope>/<chunk_id>, workspace:<name>:<path> (a workspace this run opened). Needs the matching tool (Read, Memory, Document), or for a workspace the workspace grant."},
    "to":         {"type": "string", "description": "encrypt, decrypt, rewrap: write the result there instead of returning it, so it never passes through you. Same forms as from; a volume needs Write, a workspace the workspace grant write."},
    "password":   {"type": "string", "description": "hash_password, verify_password: the password. Masked from the stored transcript."},
    "password_hash": {"type": "string", "description": "verify_password: the stored hash, as hash_password returned it."},
    "digits":     {"type": "integer", "description": "totp: code length, 6 to 8 (default 6)."},
    "period":     {"type": "integer", "description": "totp: seconds per code (default 30)."},
    "algorithm":  {"type": "string", "enum": ["sha256","sha512","sha3-256","sha3-512"], "description": "hash: the algorithm (default sha256)."},
    "kind":       {"type": "string", "enum": ["bytes","token","uuid"], "description": "random: what to make (default token)."},
    "length":     {"type": "integer", "description": "random: number of random bytes for bytes and token (default 32, at most 4096)."}
  },
  "required": ["op"]
}`

func (c *Crypto) InputSchema() json.RawMessage { return json.RawMessage(cryptoInputSchema) }

type cryptoInput struct {
	Op             string `json:"op"`
	Key            string `json:"key"`
	Cred           string `json:"cred"`
	Run            string `json:"run"`
	KeyScope       string `json:"key_scope"`
	KeyType        string `json:"key_type"`
	KeyEncoding    string `json:"key_encoding"`
	Derive         bool   `json:"derive"`
	Version        int    `json:"version"`
	Plaintext      string `json:"plaintext"`
	Ciphertext     string `json:"ciphertext"`
	Data           string `json:"data"`
	InputEncoding  string `json:"input_encoding"`
	OutputEncoding string `json:"output_encoding"`
	Context        string `json:"context"`
	Format         string `json:"format"`
	Sensitive      bool   `json:"sensitive"`
	MAC            string `json:"mac"`
	Signature      string `json:"signature"`
	PublicKey      string `json:"public_key"`
	ToKey          string `json:"to_key"`
	ToKeyScope     string `json:"to_key_scope"`
	From           string `json:"from"`
	To             string `json:"to"`
	Password       string `json:"password"`
	PasswordHash   string `json:"password_hash"`
	Digits         int    `json:"digits"`
	Period         int    `json:"period"`
	Algorithm      string `json:"algorithm"`
	Kind           string `json:"kind"`
	Length         int    `json:"length"`
}

// keyRef is the key the call names: exactly one of Name (a crypto key), Cred,
// Run, with the fields that qualify it.
type keyRef struct {
	Name     string
	Cred     string
	Run      string
	Scope    string // Name or Cred: the scope pinned by key_scope or the envelope
	Version  int
	KeyType  string
	Encoding string
	Derive   bool
}

var cryptoKeyNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Key sources, as the envelope and the AAD write them. A stored key's source
// names its kind and scope (cryptoops.KeySource / CredSource), so a
// ciphertext is bound to the scope whose key sealed it.
const srcRun = cryptoops.SourceRun

// isKeySource reports whether src is a crypto key's (any scope): the only
// kind with versions.
func isKeySource(src string) bool { return cryptoops.KeyScope(src) != "" }

func sourceWord(src string) string {
	switch {
	case cryptoops.CredScope(src) != "":
		return "cred"
	case src == srcRun:
		return "run"
	}
	return "key"
}

// cryptoKey is a resolved key: its material by version, and where it came from.
type cryptoKey struct {
	source   string // kt/ku/ka (crypto key) | ct/cu/ca (cred) | srcRun
	name     string
	scope    string // agent | user | tenant | run
	keyType  cryptoops.KeyType
	current  int            // 0 for an unversioned (cred / run) key
	min      int            // lowest usable version
	versions map[int][]byte // version → material (only usable versions)
	// ext is set for a key an external KMS holds: versions is then empty and
	// every op is a call to it.
	ext kms.Client
}

func (k *cryptoKey) material(v int) ([]byte, bool) {
	m, ok := k.versions[v]
	return m, ok
}

// sortedVersions lists the key's usable versions, newest first.
func (k *cryptoKey) sortedVersions() []int {
	out := make([]int, 0, len(k.versions))
	for v := range k.versions {
		out = append(out, v)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(out)))
	return out
}

func (c *Crypto) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	var in cryptoInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errValidation("invalid input JSON: "+err.Error(), "Send a JSON object with an op (Context op=help topic=Crypto)."), nil
	}
	if in.Op == "" {
		return errValidation("missing required field: op", "Name one of: encrypt, decrypt, rewrap, mac, verify_mac, sign, verify, public_key, totp, hash, random."), nil
	}
	if res, ok := c.checkSizes(in); !ok {
		return res, nil
	}
	if res, ok := c.spend(ctx); !ok {
		return res, nil
	}
	var (
		res tools.Result
		ev  *audit.Event
	)
	in, res, ok := c.readFrom(ctx, in)
	if !ok {
		c.stats.count(opLabel(in.Op), true)
		return res, nil
	}
	if in.To != "" {
		// The output goes to a store, so ask the op for the exact bytes.
		if in.Op == "decrypt" {
			in.OutputEncoding = "base64"
		}
	}
	switch in.Op {
	case "hash":
		res = c.execHash(in)
	case "random":
		res = c.execRandom(in)
	case "hash_password":
		res = c.execArgon2idHash(in)
	case "verify_password":
		res = c.execArgon2idVerify(in)
	case "encrypt", "decrypt", "rewrap", "mac", "verify_mac", "sign", "verify", "public_key", "totp":
		res, ev = c.execKeyed(ctx, in)
	default:
		res = errValidation(fmt.Sprintf("unknown op %q", in.Op), "Use one of: encrypt, decrypt, rewrap, mac, verify_mac, sign, verify, public_key, totp, hash, random, hash_password, verify_password.")
	}
	if in.To != "" && !res.IsError {
		res = c.writeTo(ctx, in, res)
	}
	c.stats.count(opLabel(in.Op), res.IsError)
	if ev != nil {
		c.record(ctx, ev, res.IsError)
	}
	return res, nil
}

// opLabel is the metric label for an op. The op is the model's input: an
// unknown one is counted under one name, so the series stay bounded.
func opLabel(op string) string {
	if cryptoOps[op] {
		return op
	}
	return "unknown"
}

// cryptoOps is the op set, for the metric label.
var cryptoOps = map[string]bool{
	"encrypt": true, "decrypt": true, "rewrap": true, "mac": true, "verify_mac": true, "sign": true,
	"verify": true, "public_key": true, "totp": true, "hash": true, "random": true,
	"hash_password": true, "verify_password": true,
}

// Caps on the small arguments, independent of the data cap.
const (
	cryptoMaxContextBytes   = 4096
	cryptoMaxMACBytes       = 1024
	cryptoMaxPublicKeyBytes = 16384
	// A PHC string with the largest parameters and salt/hash verify accepts
	// is well under this.
	cryptoMaxPasswordHashBytes = 512
	cryptoMaxRefBytes          = 1024
)

// checkSizes refuses an argument past its cap before anything is decoded.
// Every string argument has one: the data arguments the operator's cap (with
// room for their base64 or envelope text), the rest a fixed one.
// ciphertextCap is the longest ciphertext accepted, inline or through from,
// when plaintext is capped at limit: whatever encrypt makes can be decrypted.
// It is base64 plus a header, and for an ML-KEM hybrid key an encapsulated key
// of up to 2.2 KB of base64.
func ciphertextCap(limit int) int { return limit/3*4 + 4096 }

func (c *Crypto) checkSizes(in cryptoInput) (tools.Result, bool) {
	limit := c.MaxBytes
	if limit <= 0 {
		limit = defaultCryptoMaxBytes
	}
	dataCap := limit/3*4 + 1024 // base64 of a value at the cap, plus an envelope header
	for _, f := range []struct {
		name string
		v    string
		max  int
	}{
		{"plaintext", in.Plaintext, dataCap},
		{"ciphertext", in.Ciphertext, ciphertextCap(limit)},
		{"data", in.Data, dataCap},
		{"signature", in.Signature, dataCap},
		{"context", in.Context, cryptoMaxContextBytes},
		{"mac", in.MAC, cryptoMaxMACBytes},
		{"public_key", in.PublicKey, cryptoMaxPublicKeyBytes},
		{"password", in.Password, cryptoops.MaxPasswordBytes},
		{"password_hash", in.PasswordHash, cryptoMaxPasswordHashBytes},
		{"from", in.From, cryptoMaxRefBytes},
		{"to", in.To, cryptoMaxRefBytes},
	} {
		if len(f.v) > f.max {
			return errValidation(fmt.Sprintf("%s is %d bytes, over its %d-byte limit", f.name, len(f.v), f.max),
				"Split the data."), false
		}
	}
	return tools.Result{}, true
}

// spend takes one op from the run's budget.
func (c *Crypto) spend(ctx context.Context) (tools.Result, bool) {
	limit := c.MaxOpsPerRun
	if limit <= 0 {
		limit = defaultCryptoMaxOpsPerRun
	}
	runID := tools.RunID(ctx)
	if tools.IsOffRunPlane(ctx) {
		// The operator API: no run, so no run's budget. The token's rate bounds it.
		return tools.Result{}, true
	}
	if runID == "" && tools.HasRunIdentity(ctx) {
		// A run's call that carries no run id still spends from a budget: its
		// agent's, so the cap is never skipped for a run.
		runID = "agent:" + tools.RunIdentity(ctx).AgentID
	}
	if runID == "" {
		return tools.Result{}, true // not a run's call (tests, the operator API)
	}
	if !c.budget.take(runID, limit) {
		return errBusiness(fmt.Sprintf("this run has used its %d Crypto operations", limit),
			"Finish with what you have; a later run gets a new budget."), false
	}
	return tools.Result{}, true
}

// ---- keyless ops -----------------------------------------------------------

func (c *Crypto) execHash(in cryptoInput) tools.Result {
	alg := in.Algorithm
	if alg == "" {
		alg = "sha256"
	}
	data, res, ok := decodeInput(in.Data, in.InputEncoding, "data")
	if !ok {
		return res
	}
	sum, err := cryptoops.Hash(alg, data)
	if err != nil {
		return errValidation("hash: "+err.Error(), "Use sha256, sha512, sha3-256 or sha3-512.")
	}
	out, res, ok := encodeBytes(sum, in.OutputEncoding)
	if !ok {
		return res
	}
	return cryptoJSON(map[string]any{"algorithm": alg, "digest": out})
}

func (c *Crypto) execRandom(in cryptoInput) tools.Result {
	n := in.Length
	if n == 0 {
		n = 32
	}
	switch in.Kind {
	case "", "token":
		tok, err := cryptoops.RandomToken(n)
		if err != nil {
			return errValidation("random: "+err.Error(), "Use a length from 1 to 4096.")
		}
		return cryptoJSON(map[string]any{"kind": "token", "value": tok})
	case "bytes":
		b, err := cryptoops.RandomBytes(n)
		if err != nil {
			return errValidation("random: "+err.Error(), "Use a length from 1 to 4096.")
		}
		out, res, ok := encodeBytes(b, in.OutputEncoding)
		if !ok {
			return res
		}
		return cryptoJSON(map[string]any{"kind": "bytes", "value": out})
	case "uuid":
		u, err := cryptoops.UUIDv4()
		if err != nil {
			return errTransient("random: "+err.Error(), "Try again.")
		}
		return cryptoJSON(map[string]any{"kind": "uuid", "value": u})
	default:
		return errValidation(fmt.Sprintf("random: unknown kind %q", in.Kind), "Use bytes, token or uuid.")
	}
}

// execArgon2idHash returns an Argon2id hash of a password to store. The
// password is masked out of the stored tool call (CryptoPasswordField); the
// hash is safe to keep and show.
func (c *Crypto) execArgon2idHash(in cryptoInput) tools.Result {
	if in.Password == "" {
		return errValidation("hash_password: password is required", "")
	}
	h, err := cryptoops.Argon2idHash([]byte(in.Password))
	if err != nil {
		return errValidation("hash_password: "+err.Error(), "")
	}
	return cryptoJSON(map[string]any{"password_hash": h, "algorithm": "argon2id"})
}

// execArgon2idVerify checks a password against a stored hash. A hash that is
// malformed, or names parameters outside the accepted bounds, is refused
// rather than answered false: something is wrong with what was stored.
func (c *Crypto) execArgon2idVerify(in cryptoInput) tools.Result {
	if in.Password == "" || in.PasswordHash == "" {
		return errValidation("verify_password: password and password_hash are required", "")
	}
	ok, err := cryptoops.Argon2idVerify([]byte(in.Password), in.PasswordHash)
	if err != nil {
		return errValidation("verify_password: "+err.Error(), "Pass the hash exactly as hash_password returned it.")
	}
	return cryptoJSON(map[string]any{"valid": ok})
}

// ---- keyed ops -------------------------------------------------------------

func (c *Crypto) execKeyed(ctx context.Context, in cryptoInput) (tools.Result, *audit.Event) {
	ident := tools.RunIdentity(ctx)
	ev := &audit.Event{
		Action:        "crypto_op",
		ActorTenant:   ident.TenantID,
		ActorSubject:  ident.UserID,
		TargetTenant:  ident.TenantID,
		CryptoOp:      in.Op,
		CryptoRunID:   tools.RunID(ctx),
		CryptoAgent:   tools.AgentName(ctx),
		CryptoBytesIn: len(in.Plaintext) + len(in.Ciphertext) + len(in.Data) + len(in.Signature),
	}
	// The actor is who asked, the target the tenant whose key was used. They
	// differ on the operator API, where an admin may use another tenant's keys,
	// so the actor comes from the authenticated principal when there is one.
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		ev.ActorTenant, ev.ActorSubject, ev.ActorTokenSuffix = p.TenantID, p.Subject, p.TokenSuffix
	}

	// decrypt and rewrap read the key from an envelope when one is given.
	var env *cryptoops.Envelope
	if (in.Op == "decrypt" || in.Op == "rewrap") && strings.HasPrefix(in.Ciphertext, "lcx1:") {
		e, err := cryptoops.ParseEnvelope(in.Ciphertext)
		if err != nil {
			return errValidation("ciphertext is not a valid envelope", "Pass the ciphertext exactly as encrypt returned it."), ev
		}
		env = &e
	}

	// verify against, or encrypt to, a public key the caller supplies needs no
	// stored key, and so no crypto scope.
	if (in.Op == "verify" || in.Op == "encrypt") && in.PublicKey != "" {
		if in.Key != "" || in.Cred != "" || in.Run != "" {
			return errValidation(in.Op+": give a key or public_key, not both", "Drop one of them."), ev
		}
		if in.Op == "encrypt" {
			return c.encryptToPublicKey(in, ev), ev
		}
		return c.verifyWithPublicKey(in), ev
	}

	ref, res, ok := parseKeyRef(keyRef{
		Name: in.Key, Cred: in.Cred, Run: in.Run, Scope: in.KeyScope, Version: in.Version,
		KeyType: in.KeyType, Encoding: in.KeyEncoding, Derive: in.Derive,
	}, env)
	if !ok {
		return res, ev
	}
	ev.TargetName = refName(ref)
	key, res, ok := c.resolveKey(ctx, ref, env)
	if !ok {
		return res, ev
	}
	ev.CryptoSource = sourceWord(key.source)
	ev.CryptoScope = key.scope
	ev.CryptoKeyType = string(key.keyType)
	ev.CryptoVersion = key.current
	if !key.keyType.Allows(in.Op) {
		return errValidation(fmt.Sprintf("%s: a %s key cannot do %s (it can: %s)", in.Op, key.keyType, in.Op, strings.Join(key.keyType.Ops(), ", ")),
			"Use a key of a type that does this operation."), ev
	}
	if in.ToKey == "" && in.ToKeyScope != "" || in.Op != "rewrap" && in.ToKey != "" {
		return errValidation("to_key applies only to rewrap, and to_key_scope only with to_key", "Drop it."), ev
	}
	tenant := ident.TenantID
	if in.Op == "rewrap" && in.ToKey != "" {
		return c.rewrapTo(ctx, key, tenant, in, env, ref, ev), ev
	}
	if res, refused := c.PostQuantum.refusesUse(key.keyType, in.Op); refused {
		return res, ev
	}
	if key.ext != nil {
		return c.execExternal(ctx, key, tenant, in, env, ref, ev), ev
	}
	switch in.Op {
	case "encrypt":
		return c.encrypt(key, tenant, in, ev), ev
	case "decrypt":
		return c.decrypt(ctx, key, tenant, in, env, ref, ev), ev
	case "rewrap":
		return c.rewrap(key, tenant, in, env, ref, ev), ev
	case "mac":
		return c.mac(key, in), ev
	case "verify_mac":
		return c.verifyMAC(key, in), ev
	case "sign":
		return c.sign(key, in), ev
	case "verify":
		return c.verify(key, in), ev
	case "public_key":
		return c.publicKey(key, ref), ev
	case "totp":
		return c.totp(key, in), ev
	}
	return errValidation("unknown op", ""), ev
}

// parseKeyRef checks the key the call names. An envelope supplies the key for
// a stored crypto key; for a cred or run key the caller still names it (its
// type is not in the envelope), and it must agree with the envelope.
func parseKeyRef(ref keyRef, env *cryptoops.Envelope) (keyRef, tools.Result, bool) {
	n := 0
	for _, v := range []string{ref.Name, ref.Cred, ref.Run} {
		if v != "" {
			n++
		}
	}
	if n == 0 && env != nil {
		if !isKeySource(env.Source) {
			return ref, errValidation("this ciphertext was made with a "+sourceWord(env.Source)+" key; name it again",
				"Pass "+sourceWord(env.Source)+": \""+env.Name+"\" with its key_type."), false
		}
		ref.Name, ref.Version, n = env.Name, env.Version, 1
	}
	if n != 1 {
		return ref, errValidation("name exactly one of key, cred, run", "key names a crypto key; cred an ordinary stored credential; run a credential the run's caller passed."), false
	}
	if ref.Name != "" && (ref.KeyType != "" || ref.Encoding != "" || ref.Derive) {
		return ref, errValidation("a crypto key's type is stored with it; key_type, key_encoding and derive apply only to cred and run", "Pass the key by name only."), false
	}
	if ref.Scope != "" {
		if ref.Run != "" {
			return ref, errValidation("key_scope applies only to key and cred", "Drop key_scope: a run key has no scope."), false
		}
		if cryptoops.KeySource(ref.Scope) == "" {
			return ref, errValidation(fmt.Sprintf("key_scope %q", ref.Scope), "Use agent, user or tenant."), false
		}
	}
	if !cryptoKeyNameRe.MatchString(refName(ref)) {
		return ref, errValidation("key name must match ^[A-Za-z0-9_-]{1,128}$", ""), false
	}
	if env != nil {
		// An envelope names its key and, for a stored one, its scope: the
		// call opens that scope's key and no other.
		if ref.Scope == "" {
			switch {
			case ref.Name != "":
				ref.Scope = cryptoops.KeyScope(env.Source)
			case ref.Cred != "":
				ref.Scope = cryptoops.CredScope(env.Source)
			}
		}
		if refSource(ref) != env.Source || refName(ref) != env.Name {
			// The same opaque answer a wrong key gets.
			return ref, didNotDecrypt(), false
		}
		if isKeySource(env.Source) {
			ref.Version = env.Version
		}
	}
	return ref, tools.Result{}, true
}

func refName(r keyRef) string {
	switch {
	case r.Cred != "":
		return r.Cred
	case r.Run != "":
		return r.Run
	}
	return r.Name
}

// refSource is the source the ref names; for a stored key not pinned to a
// scope, "" (its scope is known once it resolves).
func refSource(r keyRef) string {
	switch {
	case r.Cred != "":
		return cryptoops.CredSource(r.Scope)
	case r.Run != "":
		return srcRun
	}
	return cryptoops.KeySource(r.Scope)
}

// pinScopes narrows scopes to the one a ref pins (key_scope, or the
// envelope's), refusing a pin the run may not use. Unpinned: scopes as is.
func pinScopes(ref keyRef, scopes credential.Scopes) (credential.Scopes, bool) {
	if ref.Scope == "" {
		return scopes, true
	}
	pinned := credential.Scopes{Agent: ref.Scope == "agent", User: ref.Scope == "user", Tenant: ref.Scope == "tenant"}
	if (pinned.Agent && !scopes.Agent) || (pinned.User && !scopes.User) || (pinned.Tenant && !scopes.Tenant) {
		return credential.Scopes{}, false
	}
	return pinned, true
}

// resolveKey opens the key for this run, within its crypto scopes.
func (c *Crypto) resolveKey(ctx context.Context, ref keyRef, env *cryptoops.Envelope) (*cryptoKey, tools.Result, bool) {
	policy := tools.PolicyOf(ctx).Crypto
	ident := tools.RunIdentity(ctx)
	scopes := credential.Scopes{
		Agent:  policy.Allows("agent"),
		User:   policy.Allows("user") && !ident.NoUserScope(),
		Tenant: policy.Allows("tenant"),
	}
	userID := ident.UserID
	if !scopes.User {
		userID = ""
	}
	agentName := tools.AgentName(ctx)
	offRun := tools.IsOffRunPlane(ctx)
	noScope := func(which string) tools.Result {
		if offRun {
			// The operator API: there is no agent and no run whose keys these
			// would be, and no crypto_scopes to grant.
			return errPermission(which+" keys are not reachable outside a run",
				"Outside a run you use your tenant's keys and your own user keys (key_scope tenant or user).")
		}
		return errPermission("this run may not use "+which+" keys", "An operator grants key scopes with the agent's crypto_scopes (agent, user, tenant, run).")
	}
	notFound := func(name string) tools.Result {
		return errNotFound(fmt.Sprintf("no key %q this run may use", name), "Check the name with CredentialDef op=list, and the run's crypto scopes with Context op=self.")
	}

	if ref.Run != "" {
		if !policy.Allows("run") {
			return nil, noScope("run"), false
		}
		val, ok := ident.UserCredentials[ref.Run]
		if !ok || val == "" {
			return nil, notFound(ref.Run), false
		}
		return keyFromSecret(srcRun, ref, "run", []byte(val))
	}

	// A stored key: a crypto key (key) or an ordinary credential (cred).
	scopes, ok := pinScopes(ref, scopes)
	if !ok {
		if env != nil {
			return nil, didNotDecrypt(), false
		}
		return nil, noScope(ref.Scope), false
	}
	if !scopes.Agent && !scopes.User && !scopes.Tenant {
		return nil, noScope("stored"), false
	}

	if ref.Cred != "" {
		if c.Engine == nil {
			return nil, errBusiness("no credential store is configured", "Use a run credential, or ask the operator to configure LOOMCYCLE_SECRET_KEY."), false
		}
		r, found, err := c.Engine.ResolveKeyMaterial(ctx, ident.TenantID, agentName, userID, ref.Cred, scopes)
		if err != nil {
			return nil, keyLookupFailure(ref.Cred, err), false
		}
		if !found {
			return nil, notFound(ref.Cred), false
		}
		if refused, ok := aclRefusesKey(ctx, env, r.Scope, userID, ref.Cred); ok {
			return nil, refused, false
		}
		return keyFromSecret(cryptoops.CredSource(r.Scope), ref, r.Scope, []byte(r.Value))
	}

	// A crypto-key credential.
	if c.Engine == nil {
		return nil, errBusiness("no credential store is configured", "Ask the operator to configure LOOMCYCLE_SECRET_KEY."), false
	}
	k, found, err := c.Engine.ResolveCryptoKey(ctx, ident.TenantID, agentName, userID, ref.Name, scopes)
	if err != nil {
		if env != nil {
			return nil, didNotDecrypt(), false
		}
		return nil, keyLookupFailure(ref.Name, err), false
	}
	if !found {
		if env != nil {
			return nil, didNotDecrypt(), false
		}
		return nil, notFound(ref.Name), false
	}
	if refused, ok := aclRefusesKey(ctx, env, k.Scope, userID, ""); ok {
		return nil, refused, false
	}
	kt, err := cryptoops.ParseKeyType(k.KeyType)
	if err != nil {
		return nil, errBusiness(fmt.Sprintf("key %q has a type this build does not know", ref.Name), ""), false
	}
	if k.External != nil {
		if c.KMS == nil {
			return nil, errBusiness(fmt.Sprintf("key %q is held in an external KMS, which this deployment does not reach", ref.Name), ""), false
		}
		cl, err := c.KMS.client(c.Engine, ident.TenantID, k)
		if err != nil {
			return nil, kmsFailure("key "+ref.Name, err), false
		}
		return &cryptoKey{source: cryptoops.KeySource(k.Scope), name: ref.Name, scope: k.Scope, keyType: kt,
			current: k.Current, min: k.MinVersion, versions: k.Versions, ext: cl}, tools.Result{}, true
	}
	return &cryptoKey{source: cryptoops.KeySource(k.Scope), name: ref.Name, scope: k.Scope, keyType: kt, current: k.Current, min: k.MinVersion, versions: k.Versions}, tools.Result{}, true
}

// aclRefusesKey asks the caller's access-control rules `use crypto:<scope>`
// of a stored key the call resolved, and, for an ordinary credential named as
// key material (cred), `use credential:<scope>:<name>` as well (review
// 2026-11-29 B-3). The route asks only the type-level question, so before
// this a rule naming one scope or one credential decided nothing. Asked after
// the key resolves, so the scope is the key's own, not the call's guess. A
// decrypt of an envelope is refused as an opaque failure, as every other
// reason it could not open is. No set (an open-mode or unbound caller): not
// asked.
func aclRefusesKey(ctx context.Context, env *cryptoops.Envelope, scope, userID, cred string) (tools.Result, bool) {
	acl := tools.CallerACL(ctx)
	if acl == nil {
		return tools.Result{}, false
	}
	questions := []authz.Resource{{Type: "crypto", Name: scope}}
	if cred != "" {
		questions = append(questions, credentialACLResource(scope, userID, cred))
	}
	for _, res := range questions {
		if tools.ACLAllowsInstance(ctx, acl, "use", res) {
			continue
		}
		if env != nil {
			return didNotDecrypt(), true
		}
		return errPermission(fmt.Sprintf("the caller's access-control rules do not allow use on %s:%s", res.Type, res.Name),
			"This key is outside what the caller may use; do not retry it."), true
	}
	return tools.Result{}, false
}

// keyFromSecret turns a cred or run secret into key material of the type the
// caller named.
func keyFromSecret(src string, ref keyRef, scope string, secret []byte) (*cryptoKey, tools.Result, bool) {
	if ref.KeyType == "" {
		return nil, errValidation("key_type is required for a "+sourceWord(src)+" key", "Add key_type: aes-256-gcm, xchacha20-poly1305, hmac-sha256, hmac-sha512, ed25519, ecdsa-p256, ml-dsa-65, mlkem768-x25519 or totp."), false
	}
	kt, err := cryptoops.ParseHeldKeyType(ref.KeyType)
	if err != nil {
		return nil, errValidation(err.Error(), ""), false
	}
	var m []byte
	if ref.Derive {
		if ref.Encoding != "" {
			return nil, errValidation("derive and key_encoding cannot be combined", "Drop key_encoding: derive reads the secret as written."), false
		}
		m, err = cryptoops.Derive(kt, secret, refName(ref))
	} else {
		m, err = cryptoops.ParseMaterial(kt, string(secret), ref.Encoding)
	}
	if err != nil {
		// Never quote the secret: say only that it does not fit.
		return nil, errValidation(fmt.Sprintf("%s %q is not a valid %s key", sourceWord(src), refName(ref), kt),
			"Name the encoding it is stored in, or pass derive: true to derive a key from it (AEAD and HMAC types only)."), false
	}
	return &cryptoKey{source: src, name: refName(ref), scope: scope, keyType: kt, versions: map[int][]byte{0: m}}, tools.Result{}, true
}

// keyLookupFailure turns an engine refusal into the model's answer. None of
// these texts carries the value.
func keyLookupFailure(name string, err error) tools.Result {
	switch {
	case errors.Is(err, credential.ErrCryptoKey), errors.Is(err, credential.ErrUseKeyName):
		return errValidation(fmt.Sprintf("%q is a crypto key", name), "Name it with key: \""+name+"\".")
	case errors.Is(err, credential.ErrAmbiguousKey):
		return errValidation(fmt.Sprintf("more than one scope you may use holds %q", name),
			"Name the one you mean with key_scope: agent, user or tenant (CredentialDef op=list shows each one's scope).")
	case errors.Is(err, credential.ErrNotCryptoKey):
		return errValidation(fmt.Sprintf("%q is an ordinary credential, not a crypto key", name), "Use it as key material: cred: \""+name+"\" with its key_type.")
	case errors.Is(err, credential.ErrRestricted):
		return errBusiness(fmt.Sprintf("%q is restricted to where it may be sent, so it cannot be used as a key", name), "Use a crypto key, or a credential without allowed_urls.")
	case errors.Is(err, credential.ErrExpired):
		return errBusiness(fmt.Sprintf("key %q has expired", name), "Ask its owner to rotate it.")
	case errors.Is(err, credential.ErrFormerHolder):
		return errBusiness(fmt.Sprintf("%q was written by a former holder of the agent", name), "Ask the agent's holder or an operator to store it again.")
	case errors.Is(err, credential.ErrUnopenable):
		return errBusiness(fmt.Sprintf("key %q is stored but cannot be opened", name), "Ask the operator to check LOOMCYCLE_SECRET_KEY.")
	}
	return errTransient("key lookup failed", "Try again.")
}

func didNotDecrypt() tools.Result {
	return errValidation("did not decrypt", "Check the ciphertext, the key and the context are the ones it was made with.")
}

func (c *Crypto) encrypt(k *cryptoKey, tenant string, in cryptoInput, ev *audit.Event) tools.Result {
	pt, res, ok := decodeInput(in.Plaintext, in.InputEncoding, "plaintext")
	if !ok {
		return res
	}
	v := k.current
	m, ok := k.material(v)
	if !ok {
		return errBusiness("the key's current version is not usable", "")
	}
	ev.CryptoVersion = v
	if in.Format == "jwe" || k.keyType.IsRecipient() && !k.keyType.IsHybridKEM() {
		return c.encryptJWE(k, m, v, pt, in)
	}
	body, err := cryptoops.Seal(k.keyType, m, pt, cryptoops.AAD(tenant, k.source, k.name, v, in.Context))
	if err != nil {
		return errTransient("encrypt failed", "Try again.")
	}
	switch in.Format {
	case "", "envelope":
		env := cryptoops.Envelope{Source: k.source, Name: k.name, Version: v, Body: body}
		return cryptoJSON(map[string]any{"ciphertext": env.String(), "key_version": v})
	case "raw":
		return cryptoJSON(map[string]any{"ciphertext": base64.StdEncoding.EncodeToString(body), "key_version": v})
	default:
		return errValidation(fmt.Sprintf("encrypt: format %q", in.Format), "Use envelope, raw or jwe.")
	}
}

// encryptJWE seals as a compact JWE: to a recipient key's own public half
// (mlkem768-x25519, mlkem1024-p384, x25519, rsa-oaep-*), or under an aes-256-gcm key with alg dir. A JWE has
// no associated data, so a context is refused rather than silently dropped.
func (c *Crypto) encryptJWE(k *cryptoKey, m []byte, v int, pt []byte, in cryptoInput) tools.Result {
	if in.Format != "" && in.Format != "jwe" {
		return errValidation(fmt.Sprintf("encrypt: a %s key encrypts only as jwe", k.keyType), "Drop format, or use format jwe.")
	}
	if in.Context != "" {
		return errValidation("encrypt: a JWE carries no context", "Drop context, or use an aes-256-gcm key with the default envelope to bind the value to a record.")
	}
	if !k.keyType.IsRecipient() && k.keyType != cryptoops.AES256GCM {
		return errValidation(fmt.Sprintf("encrypt: a %s key has no JWE form", k.keyType), "Use an aes-256-gcm key for jwe, or the default envelope.")
	}
	tok, err := sealHeldJWE(k, m, v, pt)
	if err != nil {
		return errTransient("encrypt failed", "Try again.")
	}
	return cryptoJSON(map[string]any{"ciphertext": tok, "format": "jwe", "key_version": v})
}

// sealHeldJWE makes a JWE under version v of a held key: to a recipient key's
// own public half, or with alg dir under an aes-256-gcm key.
func sealHeldJWE(k *cryptoKey, m []byte, v int, pt []byte) (string, error) {
	if !k.keyType.IsRecipient() {
		return cryptoops.EncryptJWEDirect(m, pt, kidOf(k, v))
	}
	pub, err := cryptoops.PublicKeyOf(k.keyType, m)
	if err != nil {
		return "", err
	}
	return cryptoops.EncryptJWETo(k.keyType, pub, pt, kidOf(k, v))
}

// encryptToPublicKey seals plaintext to someone else's public key (an ML-KEM
// hybrid JWK, or X25519 or RSA as PEM or JWK) as a JWE only that key's holder can open. It holds no key,
// so it needs no crypto scope.
func (c *Crypto) encryptToPublicKey(in cryptoInput, ev *audit.Event) tools.Result {
	if in.Format != "" && in.Format != "jwe" {
		return errValidation("encrypt: encrypting to a public key gives only jwe", "Drop format.")
	}
	if in.Context != "" {
		return errValidation("encrypt: a JWE carries no context", "Drop context.")
	}
	kt, pub, err := cryptoops.ParseRecipientKey(in.PublicKey)
	if err != nil {
		return errValidation("encrypt: public_key is not an ML-KEM hybrid JWK (AKP, HPKE-9 or HPKE-10), nor a PEM or JWK X25519 or RSA (2048, 3072 or 4096-bit) public key", "")
	}
	if res, refused := c.PostQuantum.refusesUse(kt, in.Op); refused {
		return res
	}
	pt, res, ok := decodeInput(in.Plaintext, in.InputEncoding, "plaintext")
	if !ok {
		return res
	}
	ev.CryptoSource, ev.CryptoKeyType = "public_key", string(kt)
	tok, err := cryptoops.EncryptJWETo(kt, pub, pt, "")
	if err != nil {
		return errTransient("encrypt failed", "Try again.")
	}
	return cryptoJSON(map[string]any{"ciphertext": tok, "format": "jwe"})
}

// open decrypts a ciphertext (envelope, raw or JWE) and reports the version
// used.
func (c *Crypto) open(k *cryptoKey, tenant string, in cryptoInput, env *cryptoops.Envelope, ref keyRef) ([]byte, int, bool) {
	if tok := strings.TrimSpace(in.Ciphertext); env == nil && cryptoops.IsJWE(tok) {
		return openJWE(k, tok, ref)
	}
	var (
		body     []byte
		versions []int
	)
	if env != nil {
		body = env.Body
		versions = []int{env.Version}
	} else {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in.Ciphertext))
		if err != nil {
			return nil, 0, false
		}
		body = b
		if ref.Version != 0 || !isKeySource(k.source) {
			versions = []int{ref.Version}
		} else {
			versions = k.sortedVersions() // raw: try each usable version, newest first
		}
	}
	for _, v := range versions {
		m, ok := k.material(v)
		if !ok {
			continue
		}
		if pt, err := cryptoops.Open(k.keyType, m, body, cryptoops.AAD(tenant, k.source, k.name, v, in.Context)); err == nil {
			return pt, v, true
		}
	}
	return nil, 0, false
}

// openJWE opens a compact JWE with a held key. The kid names a version when it
// is "<this key>.v<n>": that version only, and only if it is usable; otherwise
// (no kid, or a kid of another shape) every usable version, newest first.
// The kid is read before decryption, but the header it sits in is covered by
// the AEAD tag, so a changed kid can only make the token fail, never open it
// under a key it was not made with.
func openJWE(k *cryptoKey, tok string, ref keyRef) ([]byte, int, bool) {
	versions := k.sortedVersions()
	switch {
	case ref.Version != 0:
		versions = []int{ref.Version}
	case isKeySource(k.source):
		if n, ok := kidVersion(k.name, cryptoops.JWEKid(tok)); ok {
			versions = []int{n}
		}
	}
	for _, v := range versions {
		m, ok := k.material(v)
		if !ok {
			continue
		}
		if pt, _, ok := cryptoops.DecryptJWE(k.keyType, m, tok); ok {
			return pt, v, true
		}
	}
	return nil, 0, false
}

// kidVersion reads the version from a kid of the form "<name>.v<n>".
func kidVersion(name, kid string) (int, bool) {
	rest, ok := strings.CutPrefix(kid, name+".v")
	if !ok || rest == "" || (len(rest) > 1 && rest[0] == '0') {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func (c *Crypto) decrypt(ctx context.Context, k *cryptoKey, tenant string, in cryptoInput, env *cryptoops.Envelope, ref keyRef, ev *audit.Event) tools.Result {
	if in.Ciphertext == "" {
		return errValidation("decrypt: ciphertext is required", "")
	}
	if in.Context != "" && cryptoops.IsJWE(strings.TrimSpace(in.Ciphertext)) {
		return errValidation("decrypt: a JWE carries no context", "Drop context.")
	}
	pt, v, ok := c.open(k, tenant, in, env, ref)
	if !ok {
		return didNotDecrypt()
	}
	ev.CryptoVersion = v
	return decryptOutput(ctx, in, pt, v)
}

// decryptOutput is decrypt's result: the plaintext in the encoding asked for.
func decryptOutput(ctx context.Context, in cryptoInput, pt []byte, v int) tools.Result {
	if in.Sensitive {
		tools.MarkContentNotRetained(ctx)
	}
	out := map[string]any{"key_version": v}
	switch in.OutputEncoding {
	case "base64":
		out["plaintext"], out["encoding"] = base64.StdEncoding.EncodeToString(pt), "base64"
	case "", "text":
		if utf8.Valid(pt) {
			out["plaintext"], out["encoding"] = string(pt), "text"
		} else if in.OutputEncoding == "text" {
			return errValidation("decrypt: the plaintext is not valid UTF-8 text", "Ask for output_encoding base64.")
		} else {
			out["plaintext"], out["encoding"] = base64.StdEncoding.EncodeToString(pt), "base64"
		}
	default:
		return errValidation(fmt.Sprintf("decrypt: output_encoding %q", in.OutputEncoding), "Use text or base64.")
	}
	return cryptoJSON(out)
}

func (c *Crypto) rewrap(k *cryptoKey, tenant string, in cryptoInput, env *cryptoops.Envelope, ref keyRef, ev *audit.Event) tools.Result {
	if !isKeySource(k.source) {
		return errValidation("rewrap works on a crypto key's ciphertext", "A cred or run key has no versions to move between; to move to a crypto key, name it with to_key.")
	}
	isJWE := cryptoops.IsJWE(strings.TrimSpace(in.Ciphertext))
	if isJWE && in.Context != "" {
		return errValidation("rewrap: a JWE carries no context", "Drop context.")
	}
	pt, from, ok := c.open(k, tenant, in, env, ref)
	if !ok {
		return didNotDecrypt()
	}
	m, ok := k.material(k.current)
	if !ok {
		return errBusiness("the key's current version is not usable", "")
	}
	if isJWE {
		// A JWE stays a JWE, under the current version.
		tok, err := sealHeldJWE(k, m, k.current, pt)
		if err != nil {
			return errTransient("rewrap failed", "Try again.")
		}
		ev.CryptoVersion = k.current
		return cryptoJSON(map[string]any{"ciphertext": tok, "format": "jwe", "from_version": from, "key_version": k.current})
	}
	body, err := cryptoops.Seal(k.keyType, m, pt, cryptoops.AAD(tenant, k.source, k.name, k.current, in.Context))
	if err != nil {
		return errTransient("rewrap failed", "Try again.")
	}
	ev.CryptoVersion = k.current
	ct := base64.StdEncoding.EncodeToString(body)
	if env != nil {
		ct = cryptoops.Envelope{Source: k.source, Name: k.name, Version: k.current, Body: body}.String()
	}
	return cryptoJSON(map[string]any{"ciphertext": ct, "from_version": from, "key_version": k.current})
}

func (c *Crypto) mac(k *cryptoKey, in cryptoInput) tools.Result {
	data, res, ok := decodeInput(in.Data, in.InputEncoding, "data")
	if !ok {
		return res
	}
	m, _ := k.material(k.current)
	sum, err := cryptoops.MAC(k.keyType, m, data)
	if err != nil {
		return errTransient("mac failed", "Try again.")
	}
	out, res, ok := encodeBytes(sum, in.OutputEncoding)
	if !ok {
		return res
	}
	return cryptoJSON(map[string]any{"mac": out, "key_version": k.current})
}

func (c *Crypto) verifyMAC(k *cryptoKey, in cryptoInput) tools.Result {
	data, res, ok := decodeInput(in.Data, in.InputEncoding, "data")
	if !ok {
		return res
	}
	want, ok := decodeHexOrBase64(in.MAC)
	if !ok {
		return errValidation("verify_mac: mac must be hex or base64", "")
	}
	for _, v := range k.sortedVersions() {
		m, _ := k.material(v)
		if cryptoops.VerifyMAC(k.keyType, m, data, want) {
			return cryptoJSON(map[string]any{"valid": true, "key_version": v})
		}
	}
	return cryptoJSON(map[string]any{"valid": false})
}

func (c *Crypto) sign(k *cryptoKey, in cryptoInput) tools.Result {
	data, res, ok := decodeInput(in.Data, in.InputEncoding, "data")
	if !ok {
		return res
	}
	m, _ := k.material(k.current)
	format := in.Format
	if format == "" {
		format = "raw"
		if k.keyType.IsMAC() {
			format = "jws"
		}
	}
	switch format {
	case "jws":
		tok, err := cryptoops.SignJWS(k.keyType, m, data, kidOf(k, k.current))
		if err != nil {
			return errTransient("sign failed", "Try again.")
		}
		return cryptoJSON(map[string]any{"signature": tok, "format": "jws", "key_version": k.current})
	case "raw":
		if k.keyType.IsMAC() {
			return errValidation("a MAC key signs only as jws", "Use format jws, or op mac for a bare MAC.")
		}
		sig, err := cryptoops.Sign(k.keyType, m, data)
		if err != nil {
			return errTransient("sign failed", "Try again.")
		}
		return cryptoJSON(map[string]any{"signature": base64.StdEncoding.EncodeToString(sig), "format": "raw", "key_version": k.current})
	default:
		return errValidation(fmt.Sprintf("sign: format %q", format), "Use raw or jws.")
	}
}

// kidOf names a key version in a JWS header: "<name>.v<version>" for a
// crypto key, the bare name for an unversioned one.
func kidOf(k *cryptoKey, v int) string {
	if isKeySource(k.source) {
		return fmt.Sprintf("%s.v%d", k.name, v)
	}
	return k.name
}

func (c *Crypto) verify(k *cryptoKey, in cryptoInput) tools.Result {
	if in.Signature == "" {
		return errValidation("verify: signature is required", "")
	}
	isJWS := strings.Count(in.Signature, ".") == 2 && in.Data == ""
	for _, v := range k.sortedVersions() {
		m, _ := k.material(v)
		var pub crypto.PublicKey
		if k.keyType.IsSigning() {
			p, err := cryptoops.PublicKeyOf(k.keyType, m)
			if err != nil {
				continue
			}
			pub = p
		}
		if isJWS {
			secret := m
			if k.keyType.IsSigning() {
				secret = nil
			}
			if payload, kid, ok := cryptoops.VerifyJWS(k.keyType, secret, pub, in.Signature); ok {
				return cryptoJSON(map[string]any{"valid": true, "key_version": v, "kid": kid, "payload": string(payload)})
			}
			continue
		}
		if !k.keyType.IsSigning() {
			return errValidation("a MAC key verifies a jws token, or use verify_mac", "")
		}
		data, res, ok := decodeInput(in.Data, in.InputEncoding, "data")
		if !ok {
			return res
		}
		sig, ok := decodeHexOrBase64(in.Signature)
		if ok && cryptoops.Verify(k.keyType, pub, data, sig) {
			return cryptoJSON(map[string]any{"valid": true, "key_version": v})
		}
	}
	return cryptoJSON(map[string]any{"valid": false})
}

func (c *Crypto) verifyWithPublicKey(in cryptoInput) tools.Result {
	kt, pub, err := cryptoops.ParsePublicKey(in.PublicKey)
	if err != nil {
		return errValidation("verify: public_key is not a PEM or JWK ML-DSA, Ed25519, P-256 or RSA (2048, 3072 or 4096-bit) public key", "")
	}
	if strings.Count(in.Signature, ".") == 2 && in.Data == "" {
		payload, kid, ok := cryptoops.VerifyJWS(kt, nil, pub, in.Signature)
		if !ok {
			return cryptoJSON(map[string]any{"valid": false})
		}
		return cryptoJSON(map[string]any{"valid": true, "kid": kid, "payload": string(payload)})
	}
	data, res, ok := decodeInput(in.Data, in.InputEncoding, "data")
	if !ok {
		return res
	}
	sig, ok := decodeHexOrBase64(in.Signature)
	return cryptoJSON(map[string]any{"valid": ok && cryptoops.Verify(kt, pub, data, sig)})
}

func (c *Crypto) publicKey(k *cryptoKey, ref keyRef) tools.Result {
	v := k.current
	if ref.Version != 0 {
		v = ref.Version
	}
	m, ok := k.material(v)
	if !ok {
		return errNotFound(fmt.Sprintf("key %q has no usable version %d", k.name, v), "Omit version for the current one.")
	}
	pub, err := cryptoops.PublicKeyOf(k.keyType, m)
	if err != nil {
		return errTransient("public_key failed", "")
	}
	return publicKeyResult(k, pub, v, kidOf(k, v))
}

// publicKeyResult is public_key's result: the key as a JWK and, where it has
// one, as PEM.
func publicKeyResult(k *cryptoKey, pub crypto.PublicKey, v int, kid string) tools.Result {
	jwk, err := cryptoops.PublicKeyJWK(pub, kid)
	if err != nil {
		return errTransient("public_key failed", "")
	}
	// The key type says what the key is for, which an RSA key alone cannot:
	// say it in the JWK, so a JOSE library uses it only that way.
	switch {
	case k.keyType == cryptoops.X25519:
		jwk["use"], jwk["alg"] = "enc", "ECDH-ES"
	case k.keyType.IsMLKEM():
		jwk["use"] = "enc" // its "alg" is part of the key
	case k.keyType.IsMLDSA():
		jwk["use"] = "sig"
	case k.keyType.IsRecipient():
		jwk["use"], jwk["alg"] = "enc", "RSA-OAEP-256"
	case strings.HasPrefix(string(k.keyType), "rsa-pss-"):
		jwk["use"], jwk["alg"] = "sig", "PS256"
	}
	out := map[string]any{"jwk": jwk, "key_version": v}
	// An ML-KEM hybrid key has no registered PEM form: the JWK is the key, for
	// ML-KEM alone too.
	if !k.keyType.IsMLKEM() {
		if out["pem"], err = cryptoops.PublicKeyPEM(pub); err != nil {
			return errTransient("public_key failed", "")
		}
	}
	return cryptoJSON(out)
}

func (c *Crypto) totp(k *cryptoKey, in cryptoInput) tools.Result {
	m, _ := k.material(k.current)
	code, until, err := cryptoops.TOTPCode(m, time.Now(), in.Digits, in.Period)
	if err != nil {
		return errValidation("totp: "+err.Error(), "digits is 6 to 8, period a positive number of seconds.")
	}
	return cryptoJSON(map[string]any{"code": code, "valid_until": until.UTC().Format(time.RFC3339)})
}

// ---- helpers ---------------------------------------------------------------

func decodeInput(v, enc, field string) ([]byte, tools.Result, bool) {
	switch enc {
	case "", "text":
		return []byte(v), tools.Result{}, true
	case "base64":
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, errValidation(field+" is not valid base64", ""), false
		}
		return b, tools.Result{}, true
	}
	return nil, errValidation(fmt.Sprintf("input_encoding %q", enc), "Use text or base64."), false
}

func encodeBytes(b []byte, enc string) (string, tools.Result, bool) {
	switch enc {
	case "", "hex":
		return hex.EncodeToString(b), tools.Result{}, true
	case "base64":
		return base64.StdEncoding.EncodeToString(b), tools.Result{}, true
	}
	return "", errValidation(fmt.Sprintf("output_encoding %q", enc), "Use hex or base64."), false
}

func decodeHexOrBase64(s string) ([]byte, bool) {
	s = strings.TrimSpace(s)
	if b, err := hex.DecodeString(s); err == nil && len(s)%2 == 0 {
		return b, true
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, true
	}
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, true
	}
	return nil, false
}

func cryptoJSON(v any) tools.Result {
	b, err := json.Marshal(v)
	if err != nil {
		return errTransient("could not encode the result", "")
	}
	return tools.Result{Text: string(b)}
}

// record writes the audit record of one keyed op.
func (c *Crypto) record(ctx context.Context, ev *audit.Event, failed bool) {
	if c.Audit == nil {
		return
	}
	if ev.CryptoOutcome == "" { // rewrapTo has already said how its key did
		ev.CryptoOutcome = "ok"
		if failed {
			ev.CryptoOutcome = "refused"
		}
	}
	_ = c.Audit.Record(*ev) // best effort: audit never blocks the op
}

// ---- per-run budget --------------------------------------------------------

// runBudget counts the ops each run has made. Entries untouched for a day are
// dropped, so the map is bounded by the runs active in that window.
type runBudget struct {
	mu   sync.Mutex
	runs map[string]*budgetEntry
	gc   time.Time
}

type budgetEntry struct {
	n    int
	seen time.Time
}

func (b *runBudget) take(runID string, limit int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if b.runs == nil {
		b.runs = map[string]*budgetEntry{}
	}
	if now.Sub(b.gc) > time.Hour {
		for id, e := range b.runs {
			if now.Sub(e.seen) > 24*time.Hour {
				delete(b.runs, id)
			}
		}
		b.gc = now
	}
	e := b.runs[runID]
	if e == nil {
		e = &budgetEntry{}
		b.runs[runID] = e
	}
	e.seen = now
	if e.n >= limit {
		return false
	}
	e.n++
	return true
}

// ---- metrics ---------------------------------------------------------------

// cryptoStats counts ops by name and outcome for /metrics.
type cryptoStats struct {
	mu sync.Mutex
	m  map[string]*atomic.Uint64 // "<op>|ok" / "<op>|error"
}

func (s *cryptoStats) count(op string, failed bool) {
	outcome := "ok"
	if failed {
		outcome = "error"
	}
	key := op + "|" + outcome
	s.mu.Lock()
	if s.m == nil {
		s.m = map[string]*atomic.Uint64{}
	}
	ctr := s.m[key]
	if ctr == nil {
		ctr = &atomic.Uint64{}
		s.m[key] = ctr
	}
	s.mu.Unlock()
	ctr.Add(1)
}

// Stats returns a snapshot of op counts keyed "<op>|<outcome>".
func (c *Crypto) Stats() map[string]uint64 {
	c.stats.mu.Lock()
	defer c.stats.mu.Unlock()
	out := make(map[string]uint64, len(c.stats.m))
	for k, v := range c.stats.m {
		out[k] = v.Load()
	}
	return out
}
