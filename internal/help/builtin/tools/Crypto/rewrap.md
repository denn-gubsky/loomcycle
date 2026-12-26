---
name: Crypto/rewrap
description: "Crypto op=rewrap — re-encrypt a crypto key's ciphertext under the key's current version without the plaintext ever reaching you; use it after a key rotation."
---
`rewrap` moves a ciphertext to its crypto key's **current** version. The
plaintext stays inside the runtime: you get only the new ciphertext. Use it
after the key was rotated, so the old version can be retired.

## Arguments

- `ciphertext` (required) — a ciphertext made with a crypto key (`key`).
  Ciphertexts made with `cred` or `run` keys have no versions to move between.
- `from` — read the ciphertext from a store instead: `volume:<path>`,
  `memory:<scope>/<key>`, `document:<scope>/<chunk_id>` or
  `workspace:<name>:<path>`.
- `to` — write the new ciphertext to a store instead of returning it.
- `key` — needed only for a `raw` ciphertext or a JWE; an envelope names its
  key.
- `version` — the crypto key's version that made a `raw` ciphertext, when you
  know it; an envelope and a JWE say theirs.
- `context` — the same `context` it was encrypted with, if any. The new
  ciphertext keeps it.

## Returns

`{ciphertext, from_version, key_version}`. Store the new ciphertext in place
of the old one.

## Examples

```json
{"op": "rewrap", "ciphertext": "lcx1:kt:customer-fields:1:Qk9HVVMtRVhBTVBMRS1PTkxZ", "context": "customer:42/card"}
```
