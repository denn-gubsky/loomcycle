---
name: Crypto/rewrap
description: "Crypto op=rewrap — re-encrypt a ciphertext under its key's current version, or under another key with to_key, without the plaintext ever reaching you; use it after a key rotation or to move data to a post-quantum key."
---
`rewrap` moves a ciphertext to its crypto key's **current** version. The
plaintext stays inside the runtime: you get only the new ciphertext. Use it
after the key was rotated, so the old version can be retired.

With `to_key` it moves the ciphertext to **another crypto key** instead, for
example from an `rsa-oaep-2048` key to an `mlkem768-x25519` one. Your run needs
the crypto scope of both keys. It proves nothing new about where the value came
from: what someone encrypted to your public key is still theirs under any
`to_key`. Data under a symmetric key is already quantum-safe and need not move.

## Arguments

- `ciphertext` (required) — a ciphertext made with a crypto key (`key`).
  One made with a `cred` or `run` key has no versions to move between, so it
  needs `to_key`.
- `from` — read the ciphertext from a store instead: `volume:<path>`,
  `memory:<scope>/<key>`, `document:<scope>/<chunk_id>` or
  `workspace:<name>:<path>`.
- `to` — write the new ciphertext to a store instead of returning it.
- `key` — needed only for a `raw` ciphertext or a JWE; an envelope names its
  key.
- `cred` or `run` — with `to_key` only: the key the ciphertext was made with,
  with its `key_type` as for `decrypt`.
- `version` — the crypto key's version that made a `raw` ciphertext, when you
  know it; an envelope and a JWE say theirs.
- `context` — the same `context` it was encrypted with, if any. The new
  ciphertext keeps it. A JWE has none: with `to_key`, what you give here
  binds the new ciphertext only.
- `to_key` — the crypto key to move it to. It must be able to `encrypt`.
- `to_key_scope` — whose `to_key`, when more than one of your scopes holds the
  name.
- `format` — only with `to_key`: the new ciphertext's form, as in `encrypt`.

## Returns

`{ciphertext, from_version, key_version}`, plus `from_key` and `key` with
`to_key`. Store the new ciphertext in place of the old one.

## Examples

```json
{"op": "rewrap", "ciphertext": "lcx1:kt:customer-fields:1:Qk9HVVMtRVhBTVBMRS1PTkxZ", "context": "customer:42/card"}
```

```json
{"op": "rewrap", "key": "old-rsa", "ciphertext": "eyJhbGciOiJSU0EtT0FFUC0yNTYifQ.a.b.c.d", "to_key": "customer-vault", "context": "customer:42/card"}
```
