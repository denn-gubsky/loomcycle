# App sign-in — `auth.clients` and ClientDef (RFC FL)

[All configuration pages](../CONFIGURATION.md)

**Why loomcycle signs its apps in, and not each app.** An app such as loomboard (web, Chrome extension, desktop) should not ask a person to paste a token, nor carry its own copy of every gate and its secrets. loomcycle is an **OAuth 2.0 authorization server for its own registered apps**: the app sends the person to loomcycle's sign-in page, which offers exactly the [gates](web-ui-sign-in.md) configured, and gets back a short-lived token for that same user in that same tenant. The app never sees a password, a provider secret or the gate configuration, and every call it makes is authorized as the user is anywhere else (`access_mode`, groups, ACL bindings, `pending`/`disabled`). For a client registered `oidc: true` it is also an OpenID Connect provider (see **OpenID Connect clients** below), and it has no consent screen: only clients the operator registered exist.

```yaml
auth:
  clients:
    loomboard:
      kind: public                      # no secret; PKCE S256 is mandatory (or confidential, below)
      label: loomboard                  # what the sign-in page shows
      redirect_uris:
        - https://board.example.com/auth/callback       # web: exact match
        - https://<extension-id>.chromiumapp.org/        # Chrome extension
        - http://127.0.0.1/callback                       # desktop: loopback, any port, exact path
        - loomboard://auth/callback                       # desktop: private-use scheme
      allowed_origins: [https://board.example.com]      # CORS on /v1/_oauth/token and /revoke only
      access_token_ttl: 1h              # 1m–24h
      refresh: { idle: 7d, absolute: 30d }   # Go durations or whole days; absolute ≤ 365d
      restrictions: {}                  # narrows every token of this client (agents, overrides, rate, retention)
      allowed_gates: [entra, people]    # optional: only these gates sign people in to this app (absent = every gate)
      guest_tenants: false              # true: the app may enter a tenant its person is a guest of (below)
```

**The `loomboard` preset.** `LOOMCYCLE_PRESETS=…,loomboard` declares the `loomboard` client with the addresses that are the same on every install: the desktop app's loopback callback `http://127.0.0.1/auth/callback` (any port) and its private-use scheme `com.loomboard.app:/auth/callback`, plus the origins a Tauri webview stamps on its token calls (`tauri://localhost` on macOS/Linux, `http://tauri.localhost` on Windows). The two addresses that differ per install are yours to add:

- **the web app** — the exact callback of the origin you serve it from (`https://board.example.com/auth/callback`; the host must answer that path with the app's `index.html`), and that origin in `allowed_origins`. A dev server or the standalone `loomboard` CLI on `127.0.0.1` needs no redirect entry — the preset's loopback callback matches any port — only its origin, e.g. `http://127.0.0.1:5173` (Vite) or `http://127.0.0.1:4173` (CLI), in `allowed_origins`: the proxy forwards the page's `Origin` to the token endpoint. Open it at `127.0.0.1`, not `localhost`: plain `http` redirects are accepted only to a loopback IP literal;
- **the Chrome extension** — `https://<extension-id>.chromiumapp.org/` (what `chrome.identity.getRedirectURL()` returns; the extension shows it on its sign-in screen) and `chrome-extension://<extension-id>` in `allowed_origins`. The ID depends on how the extension was installed (a store install and an unpacked one differ), which is why the preset cannot ship it.

Add them in your own config with `!append` — a plain list in a later layer **replaces** the preset's:

```yaml
auth:
  clients:
    loomboard:
      redirect_uris: !append
        - https://board.example.com/auth/callback
        - https://<extension-id>.chromiumapp.org/
      allowed_origins: !append
        - https://board.example.com
        - chrome-extension://<extension-id>
```

Sign-in also needs `LOOMCYCLE_PUBLIC_URL` (the issuer; metadata is a 404 without it, and loomboard then offers only the pasted-token path) and an interactive gate in `auth.gates`. loomboard signs in only when the issuer is on the origin of the Base URL the person entered, with no override: it sends the code exchange to the Base URL, so a server naming another server's issuer would receive that server's code. People enter `LOOMCYCLE_PUBLIC_URL` itself as the Base URL. The desktop app also opens only an `https` issuer, or `http` to the same machine.

**Redirect URIs** are `https` with a host; `http` only to the loopback literals `127.0.0.1` or `[::1]` (any port at sign-in, path exact — a desktop app listens where the OS lets it); or a private-use scheme that names the app (`loomboard://…`, `com.example.app:/…`). Never `http` to another host, a fragment, a wildcard, userinfo, or a browser scheme (`javascript:`, `data:`, …). They are matched **exactly**. A redirect URI decides where a person's sign-in code goes: list only addresses the app really owns.

**The flow** (authorization code with PKCE; RFC 6749, 7636, 8252, 9700):

1. The app opens `GET /v1/_oauth/authorize?response_type=code&client_id=…&redirect_uri=…&code_challenge=<S256>&code_challenge_method=S256&state=…`. An unknown client or an unregistered `redirect_uri` ends on loomcycle's own error page — it never redirects there.
2. With no session in this browser, loomcycle sends the person to `/ui/login?oauth=<the request>`; the page names the app and where the sign-in goes, offers the configured gates, and returns to the authorize step once they are signed in. A browser already signed in to the Web UI goes straight through (single sign-on).
   An app may name [the theme of that page](#app-page-theme) with `&ui_theme=light` or `&ui_theme=dark`.
   **A gate hint skips the login page.** `&gate=<name>` on the authorize request names an `oidc` or `oauth` gate: when no session is visible on the request, loomcycle starts that gate's login itself and the person sees only the identity provider and the app. The gate's callback (`/v1/_auth/complete/<name>`) signs the person in to the Web UI as any gate login does and then issues the app's code, with the same checks as step 3. The app's request (client, registered `redirect_uri`, PKCE challenge, `state`) waits in the server-side login state, bound to the browser that started the sign-in, and the client is resolved again at the callback: one retired or no longer registering the `redirect_uri` meanwhile gets no redirect at all. A refusal after the provider returns goes back to the app as `redirect_uri?error=…&state=…&iss=…` — `access_denied` for a provider refusal, a refused identity, an unknown person under `provision: known` or a disabled user, `access_denied` with `error_description=pending` for a user awaiting approval, `temporarily_unavailable` for a provider or store fault — except a person of another tenant than a tenant client's, who stops on loomcycle's page as at authorize. A callback that cannot be tied to this browser (no state, an expired one, another browser's) ends on loomcycle's login page and is audited, as for any gate login. A hint naming an unknown gate, a gate of another kind (`password`, `passkey`, `token`, `external`) or a gate the client's `allowed_gates` does not list is ignored: the request continues to `/ui/login?oauth=` as without one. With a session visible on the request the hint is ignored too. Starting the gate is throttled per client address as `/v1/_auth/login/{gate}` is, on top of authorize's own throttle; a start that cannot go ahead (that throttle, a provider that cannot be reached) goes back to the app as `error=temporarily_unavailable`, while a server that may not start sessions over plain HTTP in strict mode answers on loomcycle's login page (`insecure_transport`), as for any gate login.
3. loomcycle redirects to `redirect_uri?code=…&state=…&iss=…`. The code is single-use, lives 60 s, and is bound to the client, the exact `redirect_uri`, the PKCE challenge, the user and the session. A `pending` user gets `error=access_denied&error_description=pending` and no code.
4. The app exchanges it: `POST /v1/_oauth/token` (form-encoded, nothing in the URL) with `grant_type=authorization_code, code, redirect_uri, client_id, code_verifier` → `{access_token, token_type: Bearer, expires_in, refresh_token}`, `Cache-Control: no-store`.
5. Every `/v1/*` call carries `Authorization: Bearer <access_token>`; `GET /v1/_me` reports `auth.app`, `auth.gate` and `auth.amr`.
6. `grant_type=refresh_token` rotates the refresh token. Presenting a used one again revokes the whole sign-in (every token it issued). A refresh is refused for a revoked or expired sign-in, a user who is no longer `active`, a client that was removed or retired, and a gate taken out of the config.
7. `POST /v1/_oauth/revoke` (RFC 7009) — a refresh token ends its sign-in, an access token is retired. Signing out of the Web UI does **not** end app sign-ins; a password reset or change does (see the password gate's **Sessions**).
8. **Disabling a user ends its app sign-ins for good.** An operator's `PATCH /v1/_users/{subject}` `status: disabled`, a removal-policy disable and a SCIM deprovision revoke every sign-in of the user and retire the access tokens issued through them, before the user's other tokens. Re-enabling the user restores none of them: the person signs in to each app again. A subject erasure deletes them. Unlinking one sign-in account (`DELETE /v1/_users/{subject}/identities/{gate}`, or an external gate's `on_revoke: unlink`) ends the app sign-ins made through that gate only. One approved from a session opened by pasting a token that gate issued counts as made through it. Such a sign-in and its access tokens also last no longer than the pasted token would have lived; that alone bounds one made before loomcycle recorded the issuing gate, which the unlink does not find (end it by itself, item 9).
9. **Listing and ending app sign-ins.** `GET /v1/_users/{subject}/app-sign-ins` lists the apps a user is signed in to — `family_id`, `client_id`, `client_name` (the app's label), `gate`, `created_at`, `last_used_at`, `expires_at` (the earlier of the idle and absolute expiry), never a token — and `DELETE /v1/_users/{subject}/app-sign-ins/{family_id}` ends one: the sign-in is revoked and the access tokens issued through it retire on every replica, recorded as `oauth_revoked`. They are the tenant operator's, like the other `/v1/_users/{subject}` routes (`substrate:tenant`, not a member's; an admin focuses a tenant with `?tenant=`), and ask `read` / `manage principal:user:<subject>`. `GET /v1/_me/app-sign-ins` and `DELETE /v1/_me/app-sign-ins/{family_id}` are the signed-in person's own: any credential that names a person lists and ends its own sign-ins, and only those. An app's own token (one an app sign-in issued) is refused by all four routes and their gRPC twins (`403 app_token_refused`), so one app cannot sign the person out of the others. Ending a sign-in that a fault left half-ended (revoked, its access tokens not yet retired) finishes the job on a retry. A family that is not a live sign-in of that user answers `404 app_sign_in_not_found`. The gRPC twins are `ListUserAppSignIns` / `EndUserAppSignIn` and `ListMyAppSignIns` / `EndMyAppSignIn`; the TypeScript client has `listUserAppSignIns` / `endUserAppSignIn` / `listMyAppSignIns` / `endMyAppSignIn`, the Python client `list_user_app_sign_ins` / `end_user_app_sign_in` / `list_my_app_sign_ins` / `end_my_app_sign_in`.

**Entering another tenant as a guest** (RFC IP). With `guest_tenants: true` on the client and at least one tenant in `auth.guests.sources`, the app may add `tenant=<id>` to the authorize request. When the signed-in person has a standing membership in that tenant, the code and every token are for their guest user there (`guest:<home tenant>:<home subject>`); it is a sign-in of its own beside the home one.

- **Refusals.** `error=access_denied&error_description=tenant` when the tenant does not exist, never admitted the person, or the membership is over: one answer for all. `error_description=gate` when the admitting tenant's gate policy does not take the gate the person used at home.
- **A client without `guest_tenants`** has the parameter ignored and signs the person in to their home tenant, so a crafted link cannot move an app that does not show which tenant it is in. The same holds while guests are off. The setting is for `auth.clients` only; a ClientDef that sets it is refused. Taking it away ends refreshes of the guest sign-ins the app has; an access token already issued runs out on its own `access_token_ttl`.
- **What the guest may do** is the membership's `access_mode`, whatever the person's mode at home. A home session narrower than its user (opened with a narrow pasted token) still caps the guest at the scopes it holds, and its restrictions carry over.
- **The membership is asked at the exchange, at every refresh and on every request.** Signing out of the Web UI voids a code not yet exchanged and leaves the app signed in, as for anyone. A password reset or change, a removed factor and a gate's unlink at home end the guest sign-ins made with that credential too; the membership stands and the person signs in again.
- **With `tenant=` a `gate=` hint is not used:** a person with no session gets the login page, which returns to the same request.
- **`GET /v1/_me/tenants`** is what an app builds its tenant picker from: `{"tenants": [{"tenant_id", "home", "subject", "groups", "expires_at"}]}`, the caller's home tenant first, then the tenants of their standing memberships. It answers any credential that names a person, for that person only; a guest's token reads only the tenant it is for, and a token of an app without `guest_tenants` only the home one. `404` while guests are off.

**Confidential clients** (RFC ID part C). A server-side app — a self-hosted forge, say — keeps a client secret on its server and authenticates with it at the token and revoke endpoints, `client_secret_basic` (HTTP Basic, both halves form-urlencoded, RFC 6749 §2.3.1) or `client_secret_post` (`client_secret` in the form). PKCE is optional for it and checked in full when sent; a `code_verifier` for a code that had no challenge is refused (`invalid_grant`), so PKCE cannot be stripped from the authorize request unnoticed. A wrong or missing secret answers `401 invalid_client` with `WWW-Authenticate: Basic` before the code is touched (a wrong secret never burns a code), audited `oauth_client_auth_failed` with the reason; a public client that sends a secret is refused the same way rather than ignored; sending both methods at once, or a form `client_id` naming another client than the Basic header, is `invalid_request`. The metadata lists `token_endpoint_auth_methods_supported: [none, client_secret_basic, client_secret_post]`, and the same for revocation.

```yaml
auth:
  clients:
    forge:
      kind: confidential
      label: Forge
      secret_env: LOOMCYCLE_FORGE_CLIENT_SECRET          # at least 32 characters; read at load, kept only as a hash
      previous_secret_env: LOOMCYCLE_FORGE_OLD_SECRET    # optional: the secret being replaced, accepted too
      redirect_uris: [https://forge.example.com/user/oauth2/loomcycle/callback]
```

A config client's secret comes from the environment, never the yaml: `secret_env` names the variable (`LOOMCYCLE_*` or an allowlisted name, never one of loomcycle's own infrastructure secrets), and the value is hashed at load and never interpolated into a definition. To rotate it, set the new secret in `secret_env` and the old one in `previous_secret_env`, restart, move the app over, then drop `previous_secret_env`. A ClientDef with `kind: confidential` gets a **generated** secret instead (256 bits, prefixed `lccs_`): the `create` answer carries it as `client_secret`, **once** — only its SHA-256 is stored, and `get`, `list` and the audit records never show it. `op: rotate_secret` (`name`, optional `overlap`: a Go duration or whole days, default `24h`, at most `30d`, `0s` ends the old secrets at once) returns a new `client_secret` and `previous_secret_expires_at`, the moment the secrets it replaced stop working; it is audited `client_def_secret_rotated`. An `update` that makes a client confidential returns a new secret the same way; one that makes it public ends its secrets, and so does `retire`. A ClientDef may not set `secret_env`. Every comparison is constant-time and checks every live secret. A snapshot never carries client secrets: the `client_secrets` table is never in an envelope, like the sign-ins themselves, and ClientDefs are not restored either, so a client registered again on the target gets a new secret (or `rotate_secret` makes one).

**`allowed_gates`** names the gates a person may sign in to this app through: a session from any other gate (the pasted-token box, say) gets `error=access_denied&error_description=gate` at authorize and no code (audited `oauth_refused` with reason `gate`), and an authorize gate hint is honoured only for a listed gate. Narrowing the list also refuses a code issued before the change at its exchange, and a refresh of a sign-in made through a gate no longer listed (`oauth_token_refused`, reason `gate`); access tokens already issued run out on their own `access_token_ttl`. The login page an app sign-in lands on (`/ui/login?oauth=…`) offers only the listed gates, and does not continue on its own with a Web UI session from another gate (which the authorize step would refuse): it says the app needs a different sign-in and shows the listed gates, and signing in through one of them continues to the app. Without `allowed_gates` the page offers every gate, as before. Absent means every gate; an empty list is refused, as is a name that is not a gate-name slug or a list longer than 32. A name that matches no gate in `auth.gates` (checked once the config layers are merged) is a load warning, not an error, so a list may name a gate another layer declares or one added later; a ClientDef's list is not checked against the gates.

**Branding (config clients only).** A config client may carry a `branding` block — a logo, and one accent colour or [its own colours per theme](#app-page-colours). loomcycle's own sign-in page for the app (`/ui/login?oauth=…`), and the invite and reset pages of a link that names the app (the password gate's `app`), then show the logo beside the app's `label` and use the accent on the primary button and the links. The loomcycle mark stays, and every page shown for an app (branded or not) says `Signing in to <app> through loomcycle` in every step. Nothing else about the pages changes: the person still types the password into loomcycle's page, and the pages post the same forms to the same routes.

```yaml
auth:
  clients:
    loomboard:
      label: Loomboard
      branding:
        logo_file: branding/loomboard.png   # PNG, JPEG, WebP or SVG, at most 256 KiB
        accent: "#1f6feb"                   # #rrggbb
```

- `logo_file` is read when the config loads and kept in memory: relative to the directory of the last config file of the stack (as `system_prompt_file` is), or absolute. A missing file, one over 256 KiB, or one that is not a PNG, JPEG or WebP (decided by its first bytes, not its name) or an SVG (an XML document whose root element is `<svg>`) fails the load, so `loomcycle validate` reports it. A config reload (`POST /v1/_config/reload`) re-reads the file even when the yaml did not change.
- The logo is served at `GET /v1/_oauth/clients/{id}/logo`, unauthenticated like the other `/v1/_oauth` routes, with its own `Content-Type`, `X-Content-Type-Options: nosniff`, a sandboxed `Content-Security-Policy` that runs no script (so an SVG opened on its own is inert), a content-hash `ETag` and `Cache-Control: public, max-age=300`. A client with no logo, a runtime client and an unknown id are the same 404. The pages load it only as an `<img>`; an SVG is never inlined.
- `accent` must be `#rrggbb`. The pages apply it only through a CSS custom property, and pick black or white button text by the colour's luminance, so the label reads in both themes.
- The login page's `/ui/login-config.json` carries `app.logo_url`, `app.accent`, `app.colors` and `app.ui_theme` only for a valid `?oauth=` request, exactly as it carries the label.

<a id="app-page-colours"></a>**Colours per theme (config clients only).** Instead of one accent, a client may give the pages its own colours for the light theme, the dark theme or both:

```yaml
auth:
  clients:
    acme-app:
      label: Acme
      branding:
        logo_file: branding/acme.svg
        light: { accent: "#0f0e9f", background: "#eff2f4", surface: "#ffffff", text: "#282828" }
        dark:  { accent: "#4c60d8", background: "#0e1120", surface: "#181c2f", text: "#e4e7f0" }
```

- **The keys**, each `#rrggbb`: `accent` (the primary button), `background` (the page), `surface` (the card), `text`, and an optional `link`. A block needs all of the first four, except that `accent` may be left out when the client sets the single `branding.accent`, which means both themes. Setting both is an error. A theme without a block keeps loomcycle's colours, with the single `accent` when there is one.
- **The rest is derived**: borders and quieter text from `text` and `surface`, the button label (white or black, whichever reads better), and the link colour when `link` is not given: the accent, moved toward the text only as far as it must go to read. The error and focus colours stay loomcycle's, and an error keeps loomcycle's own background, so a refusal always reads.
- **The contrast is checked when the config loads.** `text`, and `link` when given, must reach a contrast of 4.5:1 (WCAG AA) on both `surface` and `background`. A pair that does not fails the load, so `loomcycle validate` reports it, for example: `auth.clients.acme-app.branding.dark: link #4c60d8 on surface #181c2f has a contrast of 3.19:1; it must be at least 4.5:1`.
- The colours reach the page only as CSS custom properties.

<a id="app-page-theme"></a>**The theme of the pages: `ui_theme`.** loomcycle's pages are in the theme the person chose in loomcycle's console, else the system's. An app that has its own light and dark theme adds `ui_theme=light` or `ui_theme=dark` to the authorize request, and the sign-in page is then in that theme, in every step of it.

- **Any client may send it**, a runtime client (ClientDef) too: it only picks one of the page's two themes. Any other value is ignored.
- **It lasts for that sign-in only.** The person's own choice for the console is not changed.
- **It survives a gate.** When an identity provider's sign-in is refused, the person comes back to the login page with the app's request still on it (`/ui/login?error=…&gate=…&oauth=…`): the page keeps the app's name, theme and colours, and signing in another way still continues to the app. When the sign-in took longer than its 10 minutes, or came back to another browser, the page no longer knows the app and is loomcycle's own.
- **An invite or reset link** that names the app takes it too: add it to the link's query, before the `#`, as in `/ui/invite?app=acme-app&ui_theme=dark#lci_…`. It is ignored on a link that names no app.

**The token never exceeds the user**: it is an ordinary gate-issued user token (scopes from the user's `access_mode`, named `u-app-<client>`, tagged with the gate that signed the person in), capped by the signing-in session's own scopes and restrictions and by the client's `restrictions`. The tenant is the session's, never the request's. It stands only while its client does: removing a client from the config or retiring its ClientDef stops its tokens on their next use.

<a id="asking-for-a-new-sign-in-prompt"></a>**Asking for a new sign-in: `prompt`.** A person who signs out of an app usually still has a loomcycle session, so the app's next authorize request is answered at once with the same person's code. An app that wants the person asked adds `prompt=login` or `prompt=select_account` to the authorize request, for a plain or an OpenID Connect client:

- **A session counts only if it was created after the app asked.** Without one the person gets the login page, which says the app asks them to sign in again and does not continue with the session the browser has. The new sign-in has 10 minutes, and answers one request.
- **With a gate hint** (`&gate=`, a plain client) that gate's login starts at once, even when the browser has a session.
- **The identity provider is asked too**: an OIDC gate is sent the same `prompt`; Google, which has no `login` value, and every OAuth gate (GitHub) are sent `select_account`. What the provider then shows is its own decision: one that keeps its own session may sign the person in again without asking for a password. loomcycle guarantees a new sign-in at the gate, not a typed password.
- **Nothing is signed out by the request**, so a link on another site cannot end a person's session. Signing in replaces the browser's session, as it always does.
- A plain client's other `prompt` values are ignored.

**OpenID Connect clients** (RFC ID part C). An app that signs people in to itself with OpenID Connect — a self-hosted forge, say — is registered with `oidc: true`, public or confidential:

```yaml
auth:
  clients:
    forge:
      kind: confidential
      secret_env: LOOMCYCLE_FORGE_CLIENT_SECRET
      redirect_uris: [https://forge.example.com/user/oauth2/loomcycle/callback]
      oidc: true
      oidc_groups: true                  # optional: the person's groups in the groups claim
      oidc_email_gates: [entra, google]  # optional: whose verified address may fill email (absent = every gate)
      oidc_fallback_email: true          # optional: else the git.author fallback address, email_verified false
      # oidc_id_token_alg: ML-DSA-65     # optional: what signs the id_token (default ES256); see below
```

- **It needs** `LOOMCYCLE_PUBLIC_URL` (the issuer) and `LOOMCYCLE_SECRET_KEY` (the signing keys are sealed with it). Without both, `GET /.well-known/openid-configuration` and the JWKS answer 404 `oidc_unavailable`, an OIDC client's authorize goes back to the app as `error=temporarily_unavailable`, and a ClientDef with `oidc: true` is refused.
- **Discovery** is at `GET /.well-known/openid-configuration`, the keys at `GET /v1/_oauth/jwks`, userinfo at `GET /v1/_oauth/userinfo`. Authorization code only (`response_type=code`), PKCE as for any client of its kind.
- **The authorize request must ask for `openid`** (else `error=invalid_scope`); `profile`, `email` and `offline_access` are honoured, other values ignored. A `nonce` (at most 512 printable ASCII characters) comes back in the id_token. A gate hint (`&gate=`) is not used for an OIDC request: the person goes through the login page, which keeps the scope and nonce. `prompt=login` and `prompt=select_account` ask for a new sign-in ([below](#asking-for-a-new-sign-in-prompt)); any other `prompt` and `max_age` are refused rather than ignored: `prompt=none` goes back as `error=login_required`, the rest as `error=invalid_request` (`auth_time` is not a claim).
- **The token answer** carries an `id_token` signed with ES256, or with ML-DSA-65 for a client set to it (`iss`, `aud` = the client id, `sub`, `exp`, `iat`, `nonce`, `loomcycle_tenant`; `name` with `profile`; `email` and `email_verified` with `email`; `groups` for an `oidc_groups` client), the granted `scope`, and an `access_token` good **only** for userinfo — never a loomcycle API token, which an OIDC client does not get at all (an API token it held from before it was marked `oidc` stops working too). A refresh token comes only with `offline_access`, and each refresh returns a new id_token.
- **`sub`** is the tenant and the subject together, `<tenant>:<subject>`, each with every character outside `A-Z a-z 0-9 - . _ ~ @ +` percent-escaped (so `acme:google%3A100`). The same person has the same `sub` at every client, and one subject in two tenants is two people.
- **`email`** is only ever a verified address: the one most recently used to sign in among the person's verified sign-in identities of the gates `oidc_email_gates` lists (every gate when absent) — the same choice the Git tool makes for a commit author. With none, `email` is left out — unless the client sets `oidc_fallback_email: true`: then `email` is the fallback address commits name the person by (the [`git.author` rule](volumes.md#9d21-a-volume-from-a-git-source): `domain` and `tenant_in_address`, applied whatever `git.author.mode` is) with `email_verified: false`, so the account a forge creates holds the address its commits are made under. A forge that links accounts on an unverified address does so by its own setting; leave it off there. Each login through an identity gate replaces the stored address and its verified flag with what the provider asserts then, so an address the provider dropped or stopped verifying is no longer asserted after the person's next login. An empty `oidc_email_gates` is refused, and `oidc_groups`/`oidc_email_gates`/`oidc_fallback_email`/`oidc_id_token_alg` without `oidc: true` are refused.
- **Throttling**: userinfo counts only tokens that fail to verify, per client address (3,000 per 10 minutes), so junk tokens from a shared proxy cannot lock out the relying parties behind it; a verified token is then throttled per client and address (300 per 10 minutes), apart from the client's token requests.
- **Userinfo** answers the same claims as the id_token while the sign-in still stands: the access token's signature, issuer, audience and expiry are checked, then that the sign-in is not revoked, the client still exists, is still OIDC and serves the tenant, the gate is still allowed and the user active; otherwise `401` with `WWW-Authenticate: Bearer error="invalid_token"`. Revoking the access token (or the refresh token) at `/v1/_oauth/revoke` ends the sign-in.
- **A post-quantum `id_token`** (RFC JD). `oidc_id_token_alg: ML-DSA-65` signs the client's id_tokens with ML-DSA-65, which a quantum computer could not forge. Set it only for an app that can verify that algorithm; few can today. Such an app is configured with **another issuer**, `<LOOMCYCLE_PUBLIC_URL>/v1/_oauth/ml-dsa-65`, which has its own discovery document (`…/ml-dsa-65/.well-known/openid-configuration`) and its own keys (`…/ml-dsa-65/jwks`); the other endpoints and `sub` are the same. The keys are apart because many apps refuse a whole key set when it holds one key of a type they do not know. A client that changes its algorithm changes its issuer, so change the app's setting at the same time; an app that ties accounts to the issuer will see new ones. For a runtime client (ClientDef) the change ends its sign-ins, so people sign in to the app again. For a client in the config they stay, and the next refresh returns an `id_token` of the new issuer, which a strict app refuses. **Set it only when every replica runs a version that knows the field**, and unset it before going back to an older one: an older server ignores the field and signs ES256 under the main issuer, which the app refuses. The access token stays ES256, since only loomcycle reads it.
- **A sign-in keeps its kind**: a code or a refresh token issued while the client was OIDC is refused once it is not (and the reverse), `invalid_grant`, audited `oauth_token_refused` with reason `client_kind`.
- **Signing keys** are generated by loomcycle, one deployment-wide P-256 key at a time (and one ML-DSA-65 key, made when a client that uses it signs someone in or the ML-DSA issuer's keys are first read), private half sealed in the store. A key signs for 30 days; its successor is published in the JWKS 24 hours before it starts signing, and the old key stays published 7 days after it stops, so a relying party that caches the JWKS (served with `max-age=300`) never meets an unknown `kid`. Replicas rotating at once mint one key between them. A key sealed under a `LOOMCYCLE_SECRET_KEY` the server no longer has is replaced at the next signature once it is an hour old, rather than at its next rotation. Signing keys are never carried in snapshots: a restored one would let the target sign tokens relying parties trust as the source's.

**Metadata** (RFC 8414) is published at `GET /.well-known/oauth-authorization-server` with `issuer` = `LOOMCYCLE_PUBLIC_URL` (404 until that is set). The endpoints are throttled per client and client address, 300 requests per 10 minutes. A confidential client that sends its right secret is counted differently: per client, from all its addresses together, `auth.oauth.client_requests_per_10m` requests (default 6000), because its server renews every user's token from one address. Its wrong secrets still count per client and address and stop at 300; past that the address is refused for that client, the right secret included, until the 10 minutes are over. Past any of these limits the answer is `429` with `Retry-After`. Audit actions: `oauth_code_issued`, `oauth_token_issued`, `oauth_code_reuse`, `oauth_refresh_reuse`, `oauth_client_mismatch`, `oauth_revoked`, `oauth_refused`, `oauth_token_refused`. A replayed code or refresh token, or a refresh token presented by another client, ends its sign-in and is recorded once, on the first replay even when the sign-in had already ended for another reason; replaying the same stale token again is recorded as `oauth_code_reuse_repeat` or `oauth_refresh_reuse_repeat`, and an app revoking a sign-in that had already ended as `oauth_revoke_repeat` — queued observations.

**Runtime clients (ClientDef).** A client can also be registered at runtime, with the same fields under `client`, through `POST /v1/_clientdef` (`op`: `create`, `update`, `get`, `list`, `retire`, `verify`, `rotate_secret`; `GET /v1/_clientdef/names`), the MCP `clientdef` tool and the gRPC `ClientDef` RPC:

```json
{"op": "create", "name": "acme-board", "description": "Acme's board",
 "client": {"kind": "public", "redirect_uris": ["https://board.acme.example/cb"], "allowed_origins": ["https://board.acme.example"]}}
```

- **Who**: an admin for any tenant (`"tenant": "acme"`), or for every tenant (no `tenant`); a tenant operator (`substrate:tenant`) for its own tenant only, asked the ACL verb `author def:client/<name>`. A member cannot. Config clients are listed read-only and are never changed or retired through the API.
- **Whom**: a tenant's client signs in only that tenant's people. Anyone else — including a person already signed in to another tenant — is stopped on loomcycle's page and gets no code. Config and every-tenant clients serve every tenant; the token is always confined to the user's own tenant.
- **The name is the `client_id`**, which travels in every authorize link, so it belongs to one tenant across the deployment: another tenant's create of a taken name (even a retired one) is refused.
- **No branding**: a `branding` block is refused at create and update (`client.branding: …`). A tenant operator must not be able to make loomcycle's password page look like another organisation's, so a runtime client shows its label only. It may still name the page's theme with [`ui_theme`](#app-page-theme).
- **After**: `update` writes a new version and voids the client's unused codes; `retire` also revokes every sign-in made through it and retires their access tokens at once, on every replica. Every create, change and retire is audited (`client_def_created|changed|retired`) with its author and redirect URIs.
- ClientDefs are not carried in snapshots: a restored one would send this deployment's sign-in codes to the source's apps.
