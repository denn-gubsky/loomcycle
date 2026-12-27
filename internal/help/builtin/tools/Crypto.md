---
name: Crypto
description: "Crypto tool — encrypt, decrypt, sign, verify, MAC, one-time codes, password hashes, hashing and random values with keys the runtime holds; key sources, scopes, formats, encrypting to someone else's key, and keeping data away from you with from / to."
---
The `Crypto` tool does cryptography with **keys the runtime holds**. You name a
key; the runtime opens it, does the operation and gives you only the result.
You never see key material, and nothing you do with this tool can show it to
you.

## When to use it — and when not

- **Use it** to protect a value before you store it (`encrypt`, later
  `decrypt`), to sign or MAC data for another system (`sign`, `mac`), to check
  a signature or MAC on data you received (`verify`, `verify_mac`), to produce
  a one-time login code (`totp`), to encrypt for someone else with their
  public key (`encrypt` with `public_key`), to store and check passwords
  (`hash_password`, `verify_password`), and for hashes and random values
  (`hash`, `random`).
- **Not for secrets you were told in the conversation.** Encrypting text that
  is already in this conversation does not hide it from the conversation. To
  protect data you should not see at all, use `from` and `to` (below).
- **Not `hash` for passwords.** Store a password with `hash_password`, which is
  slow and salted on purpose; `hash` is not.

## Keys

Name a key in exactly one of three ways:

- `key` — a **crypto key** stored with CredentialDef. Its type and versions
  are stored with it, so you pass only the name.
- `cred` — an **ordinary stored credential** used as key material, such as a
  partner's webhook secret. Pass `key_type` too, and `key_encoding` when the
  value is not written the default way for that type.
- `run` — a **credential your run's caller passed** with the run. Pass
  `key_type` too.

Which of these your run may use is its **crypto scope**: `agent`, `user`,
`tenant` (where stored keys are looked up) and `run`. `Context op=permissions`
lists them. With no scope you can still use `hash`, `random`, the password
ops, `verify` with a `public_key` and `encrypt` to a `public_key`.

A `key` name is used when exactly one of your scopes holds a crypto key of
that name, and a `cred` name when exactly one holds an ordinary credential of
that name. If more than one does, the call is refused until you name the one
you mean with `key_scope` (`agent`, `user` or `tenant`); a key in one scope
never stands in for another's. An envelope records its key's scope, so a
`decrypt` or `rewrap` of an envelope needs no `key_scope`.

Each key type does certain operations:

- `aes-256-gcm`, `xchacha20-poly1305` — `encrypt`, `decrypt`, `rewrap`
- `hmac-sha256`, `hmac-sha512` — `mac`, `verify_mac`, and `sign` / `verify`
  as a JWS token
- `ml-dsa-44` / `-65` / `-87` — `sign`, `verify`, `public_key`. **Use
  `ml-dsa-65` to sign** when the other side can verify it: it is post-quantum.
  Its signature is long (about 4,400 characters of base64)
- `ed25519`, `ecdsa-p256`, `rsa-pss-2048` / `-3072` / `-4096` — the same ops,
  with short signatures every system can verify. A quantum computer could forge
  them
- `mlkem768-x25519`, `mlkem1024-p384` — `encrypt` (to the key's own public
  half), `decrypt`, `rewrap`, `public_key`. **Use these to encrypt to a public
  key**: they combine a post-quantum algorithm (ML-KEM) with an elliptic curve,
  so the data stays safe as long as either one holds
- `mlkem768`, `mlkem1024` — the same ops, only for a key AWS KMS holds. ML-KEM
  without the elliptic curve, so prefer `mlkem768-x25519` elsewhere
- `x25519`, `rsa-oaep-2048` / `-3072` / `-4096` — the same ops, for a partner
  that cannot use an `mlkem` key. A quantum computer could break them
- `totp` — `totp`

A symmetric key (`aes-256-gcm`, `xchacha20-poly1305`, HMAC) is already safe
against quantum computers. `CredentialDef op=list` marks a key type that is not
with `quantum_vulnerable: true`. To move data to a new key, use `rewrap` with
`to_key`. An operator may set the runtime to refuse new use of such keys; it
still decrypts and verifies with them.

An RSA key either signs (`rsa-pss-*`) or decrypts (`rsa-oaep-*`), never both.

### Keys held in an external KMS

A crypto key may be held in **Vault Transit, AWS KMS or Google Cloud KMS**
instead of by the runtime (`CredentialDef op=list` shows `key_backend`). You
use it the same way, by name; each operation is then a call to that KMS, so it
can fail as `transient` when the KMS is unreachable or `permission` when it
refuses. Its versions are the KMS's: `key_version` is the KMS's own version
(0 for AWS, which has none). It cannot make an `aes-256-gcm` JWE. Its owner
rotates and retires it in the KMS, not with CredentialDef.

## Formats and context

`encrypt` with a symmetric or an `mlkem` key returns an **envelope** by default:
`lcx1:<source>:<name>:<version>:…`. It names its key and that key's scope, so
`decrypt` of a crypto key's envelope needs only the ciphertext (for a `cred` or
`run` key, name it again with its `key_type`). Ask for `format: "raw"` (base64
of nonce, ciphertext and tag) only for a system that reads that form.

A **JWE** (`format: "jwe"`) is the standard JOSE form other systems read. It
is the only form for an `x25519` or `rsa-oaep` key and for `encrypt` with a
`public_key`; an `aes-256-gcm` or `mlkem` key can make one too. Decrypting a JWE
needs the key named. An `mlkem` JWE follows an IETF draft (`HPKE-9`,
`HPKE-10`), so few other systems read it yet; for your own data prefer the
envelope.

`context` ties a ciphertext to what it belongs to, such as `invoice:1234`. It
decrypts only with the same `context`. Use it whenever a value belongs to one
record or field. A JWE carries no context.

## Reading and writing a store: from and to

`from` reads an op's input from a store, and `to` writes `encrypt`,
`decrypt` or `rewrap` output there, so the data never passes through you:

- `volume:<path>` — a file on your default volume (`volume:<name>:<path>` for
  another bound volume); needs `Read` to read and `Write` to write;
- `memory:<scope>/<key>` — a Memory key; needs `Memory`;
- `document:<scope>/<chunk_id>` — a document chunk's body; needs `Document`;
- `workspace:<name>:<path>` — a file in a workspace this run opened; needs
  your agent's `workspace` grant (`read` for `from`, `write` for `to`), not
  the `Workspace` tool. The operator's `Workspace` hooks judge it as
  `{op: read|write, name, path, via: "Crypto"}`, and only the run that opened
  the workspace reaches it. A `to` there replaces the file and counts against
  the workspace's disk quota.

You get the same access you would have with those tools, no more. With `to`,
the result says where the output went and how many bytes, never the content.
Memory and document chunks hold text, so binary output goes to a volume or a
workspace.

## Keeping a decrypted value out of storage

`decrypt` with `sensitive: true` keeps the plaintext out of the stored
transcript; you still read it in this turn. Without it, the result is stored
like any tool result. The `plaintext` you pass to `encrypt` is never stored.

## Limits

Each data argument is capped (1 MiB by default), and a run may make a limited
number of Crypto calls (100 by default). Failures to decrypt or verify never
say why, so a wrong key, a wrong `context` and a changed byte all look alike.

## Examples

```json
{"op": "encrypt", "key": "customer-fields", "plaintext": "4111 1111 1111 1111", "context": "customer:42/card"}
```
