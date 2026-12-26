# External gate — `kind: external` (RFC FA P4)

[All configuration pages](../CONFIGURATION.md)

**Why.** A chat bridge, a website or a broker in front of an identity provider loomcycle has never heard of already knows who it is talking to. As an external gate it says so in a JWT signed with its own key, and loomcycle does the rest: it checks the signature, provisions the user by the gate's `identity_map`, and issues the token. The gate holds no loomcycle token, so a stolen bridge cannot act as an operator. It can only assert people inside its own `identity_map`.

```yaml
auth:
  gates:
    telegram:
      kind: external
      public_key: { kty: OKP, crv: Ed25519, x: "<the gate key's public x>" }   # or P-256 (ES256), or ML-DSA: { kty: AKP, alg: ML-DSA-65, pub: "…" }
      # hmac_secret_env: LOOMCYCLE_GATE_TG_SECRET   # instead of public_key, for a co-located gate
      issued_token: { ttl: 12h, agents: [chat], overrides: [interactive], rate: { per_minute: 6, burst: 10 }, max_active: 2 }   # required
      # for voice messages through the bridge (RFC GA), add to issued_token: surfaces: [speech, transcription]
      identity_map: { tenant: acme, provision: auto }
      # on_removed: { unbind_after: 72h }           # this gate's removal policy, over auth.lifecycle.on_removed
    hr:
      kind: external
      public_key: { kty: EC, crv: P-256, x: "…", y: "…" }
      callback_url: https://hr-sso.example/loomcycle/login   # a browser login starts here
      allowed_return_to: [https://app.example/welcome]
      issued_token: unrestricted   # written out: its users' tokens get their whole member reach
      identity_map: { tenant: acme, provision: known }
```

- **Routes.** None takes a bearer: the gate's signature is the authentication. Each verifies under that gate's key only, checks `aud` (`LOOMCYCLE_PUBLIC_URL`, required), a lifetime of at most five minutes, the route's purpose (`lc_use`) and a single-use `jti` shared by every replica. Failures are throttled per client source and refused with one opaque error, and audited; a request the gate's key signed still goes through from a throttled source.
  - `POST /v1/_auth/assert {gate, assertion}` — the person's issued token, held to `issued_token` (an assertion can only narrow it). This is what a bridge does per person.
  - `POST /v1/_auth/revoke {gate, request}` — the person is gone; they are removed by the removal policy below. A gate can revoke only users linked to it. With `on_revoke: unlink` on the gate, a revoke means the gate is gone rather than the person (a bot uninstalled): a user who also holds an identity at another gate loses only this gate's link — its identity, the tokens it issued and the user's memberships of its own groups — audited as `auth_identity_unlinked` with the reason `revoked`, and stays active; a later assertion from the gate links them again. A password or a passkey does not keep a user this way (one could be enrolled from a session the gate itself signed in), so such a user is removed. The default, `on_revoke: remove`, removes every revoked user.
  - `POST /v1/_auth/sync {gate, request}` — bulk provisioning and group sync. With `complete: true`, from a gate whose `identity_map` says `authoritative_for_users`, the users it omits are removed — or, on a gate with `on_revoke: unlink`, unlinked as a revoke does (counted in `removed` and against `max_sync_removals` alike). A complete sync of nobody is refused, and so is one that would remove more than `max_sync_removals` (a count, `25`, or a share of the gate's linked users, `20%`; default 10%, never fewer than 5): `409 sync_removal_limit`, and nothing changes. One sync lists at most 10,000 users, so a gate with more cannot send a complete sync yet.
  - With `callback_url`: `GET /v1/_auth/login/{gate}` sends the browser to the gate with a one-time `login_state`, and the gate sends it back to `/v1/_auth/complete/{gate}` with the assertion. The state is bound to the browser that began the login.
  - `GET /v1/_authgate` (admin) lists the gates with each key's fingerprint, never the key; `?probe=1` also reads each gate's `/.well-known/loomcycle-authgate`.
- **What a gate may not say.** The tenant and the reach come from the `identity_map`, not the assertion. Only a gate marked `trusted: true` may assert an `access_mode` or groups, and only its own `<gate>:` groups. The sign-in method it reports is not taken: its sessions and tokens show `amr: [ext]`, so a gate can never stand in for a second factor. Its `auth_time` is never later than when it signed.
- **Keys.** `public_key` is an Ed25519 or P-256 public JWK, or an ML-DSA one as RFC 9964 writes it (`kty: AKP`, `alg` one of `ML-DSA-44`, `ML-DSA-65`, `ML-DSA-87`, and `pub`), which a quantum computer could not forge. `@loomcycle/bridge-core` signs with Ed25519, P-256 or a shared secret, not yet with ML-DSA. `hmac_secret_env` names a `LOOMCYCLE_*` env var holding an HS256 secret (at least 32 bytes); a literal or a `$cred:` reference is refused. A key is its gate's alone: two gates with the same key (one public key, or one secret under one env var or two) fail the load, since the gate's name is only a claim the key holder writes, and so does an `hmac_secret_env` that also holds a principal's `token_env` or a gate's `client_secret_env`. A gate is registered in config only: its key is a trust anchor, and one an API call could add is one a stolen admin token could add too.
- **The ceiling is required.** `issued_token` is the most any token the gate gets issued may do, and whoever holds the gate's key can ask for exactly that much, for any of its users. It bounds the tokens the gate issues, not a browser sign-in: on a gate with `callback_url`, the key holder can sign any of the gate's users in to the Web UI, and that session has the user's whole member reach (from which the person can start an app sign-in or a device login). Treat the key of a gate with `callback_url` as able to act as any of its users; only a gate without `callback_url` (a bridge) is held to `issued_token` alone. A gate without it fails the load, and so does one that names neither `agents` nor `overrides` (a `ttl` or `rate` alone limits no reach). `issued_token: unrestricted` loads: the tokens then carry their user's whole member reach (every agent the user's access control allows, every per-run override), now a choice written in the config rather than what a missing key means. To keep a lifetime, a rate or `max_active` with it, write the mapping form, `issued_token: { unrestricted: true, ttl: 12h, rate: { per_minute: 6, burst: 10 } }`; `unrestricted` with `agents`, `overrides` or `surfaces` is refused (an unrestricted token is not confined to agents, so it already reaches the speech routes). Before RFC FZ an omitted `issued_token` meant exactly that, so a config that relied on it must now say `unrestricted` or name a ceiling.
- **Issued tokens** stop the moment their user is not `active` (disabled, revoked, pending), or their gate is taken out of the config, checked on every request on every replica. `issued_token.ttl` is at most 30 days; `max_active` (0–100) caps a user's live tokens, retiring the oldest. `issued_token.surfaces` (`speech`, `transcription`, `inbox_put`, only beside `agents`) is the most a token from this gate may be granted of the off-run surfaces ([Granting the speech routes](token-limits.md#granting-the-speech-routes)): `inbox_put` lets a chat bridge put the files a person sends into that person's run: an assertion's `token.surfaces` is narrowed to it, and with `agents` set and no `surfaces`, an issued token gets none.
- **Removal.** A revoke, an authoritative sync, or (with `auth.lifecycle.dormant_after`) no sign-in through any gate for that long starts a removal in three stages that never skip:

  ```yaml
  auth:
    lifecycle:
      on_removed: { disable: at_once, unbind_after: 7d, erase_after: never, reactivate: operator }
      dormant_after: never     # or e.g. 90d; at least 24h
  ```

  **Disable** at once: sessions end, app sign-ins end, issued tokens retire, the user's live runs in the tenant are cancelled (`owner removed: user disabled`), nothing is deleted. **Unbind** after `unbind_after`: gate-managed group memberships and the user's own ACL bindings go, and the login identities stay, so a returning person is recognised. **Erase** after `erase_after` (at least 24h): the subject erasure, by default never (an operator runs it), and only with an audit sink (the store-backed stream, on whenever a gate is configured, or `LOOMCYCLE_AUDIT_LOG_PATH`). The due times are fixed when the removal starts. An operator who sets the user `active` again re-enables them at the new-user defaults, not their old groups, and restarts none of their cancelled runs — and a user that was awaiting approval when it was removed comes back pending, never active. That re-enable is refused (`409 removal_in_progress`) while a stage runs, after an erasure, or when the removal changed while it was being re-enabled (a revoke landing meanwhile stands). A stage is claimed in one database write that re-checks the user is still disabled, so nothing is unbound or erased under a user who is active again. Disabling a pending user (its rejection) runs as a removal that remembers it is pending, so a later re-enable brings it back pending. **A locked list holds through a removal.** A list that only denies (no allow rule) and whose retiring is denied — by any rule bound tenant-wide, or by a rule naming that exact list bound to the user or a group it is in — is kept by the unbind (audited `auth_unbind_kept_locked`) and defers the erase: the stage is re-checked on each hourly sweep and every deferral is audited (`erase_deferred_locked`, naming the lists). So a locked list postpones an `on_removed` erase for as long as it is bound, and only an admin lifts it, by retiring the lock or erasing the subject with `POST /v1/_erasure`. An allow list is never kept.
- **A bridge as a gate.** `@loomcycle/bridge-core` 0.3 and later can run a bridge this way: its README lists the `BRIDGE_GATE*` settings. A person is the loomcycle user `<gate>:<platform id>`.
- **Keeping a bridge's existing users.** A bridge that ran with a loomcycle token made its users as `<platform>-<id>` (`telegram-42`, a group chat `telegram-conv-<hash>`). Set `identity_map.legacy_subject_prefix: telegram-` on its gate and a person's first login links that user instead of making `telegram:42`, so their runs, memory and documents stay theirs; the link is audited as `auth_identity_linked` with the reason `legacy subject`. The legacy subject is the prefix plus the platform id with `:` read as `-`. It links only a user in the gate's tenant that has no way to sign in of its own (no password, no passkey and no identity at any gate), so a person's own account is never taken; such a user gets a new `<gate>:<id>` user instead. The prefix ends in `-` and holds no `:`, and only an external gate takes it. Add the gate with the prefix before switching the bridge to it: a login without the prefix makes a new user, and the old one is not linked afterwards. Once everyone has signed in through the gate, the prefix can go: the links stay.
- **One user across two gates (`same_subject_as`).** When a bridge and a sign-in gate key the same person on the same identifier — the Teams bridge asserts the Entra object id, and an Entra OIDC gate with `identity_map.subject: oid` keys its users on it too — set `identity_map.same_subject_as: <that gate>` on the external gate. A first login for `<value>` then links to the user `<that gate>:<value>` instead of making `<gate>:<value>`, so one person keeps one history, memory, runs list and set of groups across both; the link is audited as `auth_identity_linked` with the reason `same subject`, and after it the gate's identity answers directly.

  ```yaml
  auth:
    gates:
      entra:
        kind: oidc
        preset: entra
        allowed_tids: [<one Entra tenant id>]
        identity_map: { tenant: acme, subject: oid, provision: known }
      teams:
        kind: external
        trusted: true
        public_key: { ... }
        issued_token: { ... }
        identity_map:
          tenant: acme
          provision: known          # "has been let in through Entra"
          same_subject_as: entra    # "<oid>" signs in as entra:<oid>
      on_revoke: unlink             # an uninstall ends the Teams link, not the person's Web UI access
  ```

  It links only a user that signed in through the named gate (holds an identity there): a user an operator made under that name and never signed in is not linked, and the login goes on as without the key. A disabled user is refused and stays disabled (no `<gate>:<value>` user is made to get round it), and an erased one is not linked. A user already linked to this gate under another value is refused. The issued token is still held to this gate's `issued_token`, and group sync from this gate still touches only its own `<gate>:` groups. Only an external gate takes the key, and the configuration does not load unless: the gate is `trusted: true`; the named gate exists, has an identity map, does not itself use `same_subject_as`, and maps the same single `tenant`; the named gate keys on a claim other than `sub` (a `sub` can differ per application, as on Entra — use `subject: oid`); and an OIDC named gate admits exactly one issuer (one Entra tenant in `allowed_tids`), since an object id is unique only within one directory. The bridge must be fenced to that same directory. Values compare exactly: Entra issues `oid` lower-case and the Teams bridge lower-cases the object id it asserts. `same_subject_as` may sit beside `legacy_subject_prefix`; it is tried first. It acts only on a first login: a person this gate already linked (an existing `teams:<oid>` user) keeps signing in as that user. To move them, unlink the gate's identity (`DELETE /v1/_users/{subject}/identities/{gate}`); their next login links to the named gate's user. The old user's history is not merged into it.
