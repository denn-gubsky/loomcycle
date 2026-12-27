---
name: Crypto/sign
description: "Crypto op=sign — sign data with an ML-DSA, Ed25519, ECDSA P-256, RSA-PSS or HMAC key the runtime holds; a raw base64 signature or a compact JWS token."
---
`sign` signs `data` so someone else can check it came from you.

## Arguments

- `key`, `cred` or `run` (one is required) — an `ml-dsa-*`,
  `ed25519`, `ecdsa-p256` or `rsa-pss-*` key, or an `hmac-sha256` / `hmac-sha512` key for a JWS token.
- `data` (required) — what to sign. Text, or base64 with
  `input_encoding: "base64"`. For a JWS it becomes the token's payload.
- `input_encoding` — `text` (default), or `base64` when `data` is base64 bytes.
- `from` — read the data from a store instead: `volume:<path>`,
  `memory:<scope>/<key>`, `document:<scope>/<chunk_id>` or
  `workspace:<name>:<path>`.
- `format` — `raw` (default for signing keys: a base64 signature) or `jws` (a
  compact JWS token, the only form for an HMAC key). The token's algorithm
  comes from the key: ML-DSA-65, EdDSA, ES256, PS256, HS256 and so on.

## Returns

`{signature, format, key_version}`. A verifier needs the public key: get it
with `public_key`.

## Examples

```json
{"op": "sign", "key": "report-signing", "data": "quarterly report sha256 3a7bd3e2360a3d29eea436fcfb7e44c735d117c4", "format": "raw"}
```

```json
{"op": "sign", "key": "service-token-hmac", "data": "{\"sub\":\"billing-agent\",\"exp\":1792200000}", "format": "jws"}
```
