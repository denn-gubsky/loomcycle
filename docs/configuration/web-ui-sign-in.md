# Web UI sign-in

[All configuration pages](../CONFIGURATION.md)

## Web UI sign-in — sessions, `auth.mode` and gates (RFC FA)

**Browser security headers.** Every response carries `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin`, plus `Strict-Transport-Security: max-age=31536000` when `LOOMCYCLE_PUBLIC_URL` is `https` (no `includeSubDomains`). The Web UI (`/ui`, its assets, and the sign-in, invite, reset and pending pages) is served under `Content-Security-Policy: default-src 'self'; script-src 'self' <hash of each inline script in the shell>; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; font-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'` (the hashes are taken from the `index.html` being served, so a UI bundle loaded from disk gets its own). Images from other origins are refused, so a rendered document cannot make the browser call out. `/v1/docs` has its own policy of the same shape; every other route answers with `default-src 'none'; frame-ancestors 'none'`. Nothing may frame loomcycle: a console that signs people in hands the token to a window it opened (`auth.login_origins`), not to a frame.

**Why sessions, not the token in a cookie.** The Web UI used to keep the pasted bearer in its cookie: the browser held the API credential itself, nothing proved who pasted it, and logging out ended nothing on the server. Now a sign-in creates a **server-side session**. The browser holds an opaque, HttpOnly session cookie and never the token; the server stores only the SHA-256 of the session id, so a database read yields no cookie that works. Signing out ends the session on every replica.

```yaml
auth:
  mode: token                     # token (default) | strict; the stricter of this and LOOMCYCLE_AUTH_MODE holds
  session: { idle: 8h, absolute: 168h, reauth_window: 15m }
  gates:                          # the sign-in options the login page offers
    paste: { kind: token, label: "Access token" }
```

- **`auth.login_origins`** is a list of the first-party origins the login page may take a bearer from over `postMessage` (a landing page that mints tokens: `login_origins: ["https://landing.example"]`). Empty, the default, leaves the receiver off, so no page can hand the login page a token. It is offered in token mode only. One origin per list item: an item holding a comma or a space stops the load. The yaml is the only source: `LOOMCYCLE_UI_LOGIN_ORIGINS` is no longer read, and stops the boot if it lists an origin while the yaml does not name `auth.login_origins`.
- **`auth.mode: token`** (the upgrade default) is today's behaviour: the login page offers the token paste box (and the `auth.login_origins` postMessage handoff) whether or not gates are listed; listing a gate never switches the mode. A browser still holding the old `loomcycle_session` bearer cookie keeps working **for this release only** (logged); signing in again moves it to a session.
- **`auth.mode: strict`** offers only the listed gates. The paste box exists only if a `kind: token` gate is listed, the handoff is off, the old bearer cookie and the WebSocket subprotocol bearer are not read, and Web UI sessions need HTTPS (see below). Strict mode with no interactive gate fails the load (nobody could sign in); strict mode with no credential at all refuses to boot. A config reload cannot lower the mode (audited `auth_downgrade_refused`); that takes a restart. API bearers are unaffected.
- **Gates.** `kind: token` (paste a loomcycle token), `kind: password` (a login and password loomcycle keeps — see [Password gate](password-gate.md#password-gate--kind-password-rfc-fa-p2)), `kind: oidc` (sign in with an identity provider — see [OIDC gate](#oidc-gate--kind-oidc-rfc-fa-p1)), `kind: oauth` (GitHub, GitLab, Gitea or a generic OAuth provider — see [OAuth gate](#oauth-gate--kind-oauth-rfc-fa-p5)), `kind: external` (a separate process, such as a chat bridge, that signs who it is talking to — see [External gate](external-gate.md#external-gate--kind-external-rfc-fa-p4)), `kind: header` (a signed assertion from a proxy in front: Cloudflare Access, an AWS ALB, a forward-auth proxy) `kind: awsiam` (AWS workloads, API tokens only) — see [Header and AWS IAM gates](#header-and-aws-iam-gates--kind-header-kind-awsiam-rfc-fa-p3), `kind: device` (device login for the CLI), `kind: passkey` (a password-less passkey sign-in — see [Passkeys](#passkeys--second-factor-and-kind-passkey-rfc-fa-p6)) and `kind: scim` (an identity provider's SCIM provisioning, never a sign-in — see [SCIM 2.0](#scim-20-provisioning--kind-scim-rfc-fa-p6)). A gate name is lowercase letters, digits, `-` and `_` (at most 32); at most one `kind: token` gate.
- **`auth.session`.** `idle` (default 8h) ends a session after that long without a request; `absolute` (default 7 days) caps it whatever the activity. Shortening either applies to sessions already issued. `reauth_window` (default 15m) is validated now and used once sensitive actions ask for a recent sign-in.
- **A session never outlives or out-reaches its token.** A session made from a pasted token re-checks that token on every request: retiring or expiring a minted token, changing a principal's secret, removing it, or changing `LOOMCYCLE_AUTH_TOKEN` ends the session on its next request, and the session always carries the token's **current** scopes. A changed token pepper (`LOOMCYCLE_OPERATOR_TOKEN_PEPPER` / `LOOMCYCLE_SECRET_KEY`) ends every session, also with `LOOMCYCLE_SECRET_KEY_PREVIOUS` set. A browser that presents the cookie with a different User-Agent ends it too.

**The cookie, and HTTPS behind a proxy.** Over HTTPS the cookie is `__Host-lc_session` (`Secure; HttpOnly; SameSite=Strict; Path=/`, no `Domain`, no expiry beyond the browser session). Behind a TLS terminator the server sees plain HTTP, so it relies on `LOOMCYCLE_PUBLIC_URL`: when that is an `https://` URL, a request whose `Host` is that URL's host, or that comes from a loopback peer (a terminator on the same machine), counts as HTTPS. No forwarded header is trusted. Over plain HTTP the cookie is `lc_session`, without `Secure`: issued with a warning in token mode, refused in strict mode unless `LOOMCYCLE_UI_INSECURE_COOKIES=1`.

| Deployment | Set |
|---|---|
| Cloudflare Tunnel (TLS at the edge, plain HTTP to loomcycle) | `LOOMCYCLE_PUBLIC_URL=https://<public host>`; the tunnel must forward the public `Host` (its default; do not set `httpHostHeader`). |
| `tailscale serve` (tailscaled terminates HTTPS, proxies to `localhost`) | `LOOMCYCLE_PUBLIC_URL=https://<machine>.<tailnet>.ts.net`; the proxied request comes from loopback. |
| A tailnet name or IP over plain HTTP (WireGuard encrypts the path) | Token mode: nothing. Strict mode: `LOOMCYCLE_UI_INSECURE_COOKIES=1`. |
| A LAN install on `http://host:8787` | Token mode: nothing (warned). |

**CSRF.** A request a session cookie authenticates that changes state must carry `X-Loomcycle-UI: 1` and come from the server's own origin (`Sec-Fetch-Site: same-origin`, or an `Origin` naming this host); a WebSocket upgrade it authenticates needs the same origin. The login route needs a same-origin request too. Requests with an `Authorization` header are not affected. **A UI bundle built for an older server (`LOOMCYCLE_WEBUI_DIR` / `LOOMCYCLE_WEBUI_BUNDLE_URL`) does not send the header**, so the server's UI API level is now 2 and such a bundle is refused in favour of the embedded UI.

**Routes.** `POST /ui/session` (the token gate; `Authorization: Bearer`; 204 + cookie, or an opaque `401 invalid_credentials`), `POST /v1/_auth/logout` (revokes the session, clears the cookies, sends `Clear-Site-Data`), `GET /ui/login-config.json` (the mode, the gates' names, kinds and labels, the handoff origins, and `session_refused` when this request cannot sign in), and `GET /v1/_me`'s `auth` block (`mode`; for a session also `gate`, `amr`, `auth_time`, `session_expires_at`). `GET /ui?token=…` no longer signs anyone in: it redirects to the login page. With `LOOMCYCLE_AUDIT_LOG_PATH` set, `auth_login`, `auth_login_failed`, `auth_logout`, `auth_session_expired` and `auth_session_revoked` are recorded with the gate, tenant, subject and source address, never a token or session id. Ended sessions are deleted hourly.

**Trying again after a refusal.** A provider that already knows the browser signs the same account in without asking, so a refused person could press the button for ever. From the page a refusal returned to (`login_failed`, `access_denied`, `account_unlinked`), and after signing out of the approval page, the redirect gates' buttons add `another_account=1` to `/v1/_auth/login/{gate}`: Google, Entra, Cognito (which passes it on) and the OAuth gates are sent `prompt=select_account`, other OIDC providers `prompt=login`. An app's own `prompt=login` stays. What the provider then shows is its decision. A refusal that goes straight back to an app (a gate hint, `&gate=`) does not pass this page: the app sends `prompt=select_account` itself on the next try.

## OIDC gate — `kind: oidc` (RFC FA P1)

Sign people in to the Web UI through Google Workspace, Microsoft Entra, Okta, Keycloak, Cognito, IAM Identity Center, Auth0 or any OpenID Connect provider. loomcycle is a confidential client: it redeems the code, verifies the ID token and keeps the provider's tokens to itself; the browser only gets loomcycle's session cookie.

```yaml
auth:
  lifecycle:
    new_user: { access_mode: isolated, groups: [everyone, new-users], status: active, token_ttl: 12h }
  gates:
    google:
      kind: oidc
      preset: google
      label: "Sign in with Google"
      client_id: 1234.apps.googleusercontent.com
      client_secret_env: LOOMCYCLE_GATE_GOOGLE_SECRET   # an env var NAME; a literal or $cred: secret is refused
      allowed_domains: [acme.com]                     # the hd claim; email_verified must be true too
      end_session: false                              # true: logout also visits the provider's end-session page
      identity_map:
        tenant: acme                                  # or tenant_claim: <claim> + allowed_tenants: {<value>: <tenant>}
        provision: auto                               # never | known (default) | auto
```

- **Redirect URI.** Register exactly `<LOOMCYCLE_PUBLIC_URL>/v1/_auth/complete/<gate>` at the provider. `LOOMCYCLE_PUBLIC_URL` is required.
- **Presets.** `google` (issuer fixed, `allowed_domains` required: the `hd` claim, never the e-mail's domain; or `allow_any_account: true`, see below), `entra` (`allowed_tids`: one GUID uses that tenant's issuer; several use the `organizations` endpoint and each token's own issuer), `cognito` (`issuer: https://cognito-idp.<region>.amazonaws.com/<pool>`; `token_use` must be `id`), `okta`, `keycloak`, `identity-center`, `auth0` (each needs `issuer`), `generic` (`issuer`, optional `discovery_url`). Other keys: `scopes` (default `openid email profile`), `token_auth: basic|post`, `allowed_return_to` (absolute URLs a login may return to, matched exactly; a `/ui` path is always allowed), `trusted`.
- **Personal Google accounts (`allow_any_account`).** A personal `@gmail.com` account has no `hd` claim, so `allowed_domains` never admits it. `allow_any_account: true` (preset `google` only, never together with `allowed_domains`) admits every Google account with a verified e-mail. Because anyone in the world can then reach the gate, it loads only when a stranger's first sign-in can at most wait for approval: `provision: known`, or `provision: auto` with new users `pending` (`identity_map.new_user.status: pending`, or the same in `auth.lifecycle.new_user`). Google through any other preset (an `issuer` or `discovery_url` on `accounts.google.com`) is refused, so the `google` preset's rule cannot be bypassed.

  ```yaml
  google:
    kind: oidc
    preset: google
    client_id: 1234.apps.googleusercontent.com
    client_secret_env: LOOMCYCLE_GATE_GOOGLE_SECRET
    allow_any_account: true
    trusted: true                                   # needed for new_user.access_mode: tenant
    identity_map:
      tenant: acme
      provision: auto
      new_user: { access_mode: tenant, status: pending }
  ```
- **Checks.** Code flow with PKCE S256 only; `state` bound to a ten-minute `__Host-lc_login` cookie (`lc_login` over plain HTTP) and a single-use server row; `nonce`; `iss`/`aud`/`azp`; `exp` and `iat` within 5 minutes; asymmetric signature algorithms only (RS, PS and ES at 256/384/512, EdDSA, and the post-quantum `ML-DSA-44/65/87`), and of those the ones the provider's discovery document lists for its ID tokens; the key by `kid`, refetched on rotation at most once a minute. Starting a login is throttled to 30 per client source per 10 minutes.
- **Identity map.** The subject is `<gate>:<value of the subject claim>`, and the subject claim is `sub` unless `identity_map.subject` names another. That claim must be one the provider never gives to another person: `sub` on every gate, also `oid` on the `entra` preset and `arn` on an `awsiam` gate. Any other claim (`email`, `preferred_username`, an employee id) fails to load unless the identity map also says `subject_claim_immutable: true`, the operator's word that their provider never reassigns it; check that at your identity provider first, because whoever the provider puts in that claim signs in as the user an operator made for that value. A subject that is an address — the claim is `email` or `upn`, or the value holds `@` (a `preferred_username`, `mail` or custom claim set to an address) — keys a sign-in only when the provider says that address is verified (`email_verified: true` on the assertion's own e-mail, the same address); otherwise the sign-in is refused, audited `auth_login_failed` with the reason `subject_unverified`, and nothing is linked. A declared claim holding a plain username (`alice`) signs in on the declaration alone. On Entra, key on `oid`, since Entra tokens do not say an address is verified. On a Cloudflare Access header gate the address is treated as verified because Access vouches for it, so key on `email` only when every identity provider configured in Access verifies addresses; otherwise key on `sub`. The OAuth gate's subject is always `sub` and the SCIM gate's is the SCIM id: neither takes the declaration. An identity lands in the configured tenant or, with `tenant_claim`, in the tenant `allowed_tenants` maps its claim to; anything else is refused, never the shared tenant. `provision: known` admits only users an operator created (subject `<gate>:<value>`); `auto` creates them at `auth.lifecycle.new_user` (the floor, which may not be tenant reach). A gate's `identity_map.new_user` may go beyond the floor (tenant reach, more groups, `active` over a `pending` floor) and its `groups` block may sync groups only with `trusted: true`.
- **Group sync.** `identity_map.groups: {claim: groups, provision: true, map: {hr-admins: admins}}` adds and removes the user's memberships, at every login, in the groups whose `external_id` is `<gate>:<provider name>` only; local groups and other gates' groups are never touched. Audited `auth_groups_synced`.
- **A budget for each new user.** `new_user.budget: { soft_limit: 500000, hard_limit: 1000000 }` (tokens per calendar month, UTC; set either tier or both) is written as the user-scope token limit (the `PUT /v1/_limits` row with `scope: user`; see [Strict token budgets](token-limits.md#strict-token-budgets)) of every user the gate creates, so a gate that admits strangers (an open chat bot, `allow_any_account`) does not make uncapped users. It is written only when the user is made: a limit an operator set for that subject first is kept, an existing user gets none, and `PUT /v1/_limits` changes it afterwards. Set in `auth.lifecycle.new_user` it is every new user's default — written for the users an identity gate (OIDC, external, SCIM, AWS IAM) creates, a password gate creates at invite redemption, and an operator creates with `POST /v1/_users` (a create that conflicts with an existing user writes none); a gate's `identity_map.new_user.budget` replaces it for that gate's users, and on a gate that is not `trusted` it may only be tighter: a tier the deployment sets cannot be left off or raised, so a gate that tightens only `hard_limit` under a deployment budget that also sets `soft_limit` is refused until it states `soft_limit` too. The limit reaches the replica that made the user at once and the others within a minute, as a `PUT /v1/_limits` does.
- **Approval queue.** `new_user.status: pending` (recommended for strict deployments) lets a new person sign in to an "awaiting approval" page and nothing else, until an operator approves them in the Users console (`POST /v1/_users/{subject}/approve`).
- **One gate for several tenants.** `identity_map.tenants` with `rules` sends each person to their tenant: staff by a signed claim, others by link or invitation. See [One gate for several tenants](gate-tenants.md).
- **Inviting one person.** `identity_map.invitations: true` lets an operator invite a person by address before their first sign-in; that sign-in binds the provider's own id to the invited user. See [Gate invitations](gate-invitations.md).
- **Linking.** A user links another gate's account from the account page, within `auth.session.reauth_window` of signing in, through a fresh provider sign-in; never inferred from an e-mail. Only a password or identity-gate session may link (not a pasted-token session). `DELETE /v1/_users/{subject}/identities/{gate}` unlinks; a user cannot unlink their own account at a [SCIM gate](#scim-20-provisioning--kind-scim-rfc-fa-p6) (`403 scim_account`), an operator can. Unlinking ends what was signed in through that account: Web UI sessions, app sign-ins with their access tokens (one approved from a session opened by pasting a token the gate issued included), device-login tokens, and the person's guest sign-ins through the same gate. Sign-ins through other gates, the user and its group memberships stay (groups the gate synced included; remove those by hand if they should go).
- **An unlinked account stays out.** loomcycle remembers an account that a person or an operator unlinked, by tenant, gate, issuer and the account's id. The gate neither links it again by itself nor makes a new user for it: the login page says the account was unlinked, and an app, a header, external or SCIM gate gets its ordinary refusal. An account unlinked before this was recorded is not remembered. Who unlinked it decides who may bring it back:
  - **the person**, who signs in another way and links it from the account page, when they unlinked it themselves. An account an operator unlinked cannot be linked by its user from any session, and no other user of the tenant can link an unlinked account to themselves;
  - **a tenant operator or an admin**, with `POST /v1/_users/{subject}/identities` and `{"gate": "<gate>"}` (audited `auth_identity_linked`, and refused with `503 audit_unavailable` when that cannot be written). It links the account that was unlinked from that user, never another one; `GET` on the same path lists it under `unlinked`. With several accounts of the gate unlinked from the user, which can happen after a takeover, it answers `409 several_unlinked_accounts` until the body names one: `{"gate": "<gate>", "external_subject": "<id>"}`. Under `unlinked`, `by_operator: true` marks an account an operator unlinked;
  - **a [gate invitation](gate-invitations.md)** made after the unlink, when the account's sign-in redeems it. After an operator's unlink it must be an operator's invitation: one made with an `auth:manage` token does not count. Unlinking also ends the user's open invitations at that gate.

  **A person who unlinks the only account they sign in with needs an operator to get back in.** The audit record of a link or an invitation that brings an account back says so (`auth_reason`), and the refused sign-in (`auth_login_failed`) names the user it was unlinked from. The memory is one gate's: a second gate for the same provider that the person linked before stays a way in, so unlink that one too. Deleting or erasing the user removes the memory. After a delete, under `provision: auto`, the account can sign in as a new user, with none of the old one's groups, bindings or other sign-ins. After an erasure it can do so only where the gate gives it another name than the erased user's, which is never given again. An external gate's own `on_revoke: unlink` is not remembered: the gate may assert the person again.
- **After a takeover, also check what was made from the session.** An unlink leaves a passkey enrolled in it, another account linked from it, personal tokens and worker tokens created in it, and a device login approved from a session that was opened by pasting a token the gate issued (it lasts until that token would have expired). Look through linked accounts, passkeys and tokens, and end what is not yours. If a second account of the same gate was linked and unlinked, check the `unlinked` list before an operator links one again.
- **Issued tokens.** Tokens a gate issues for non-browser clients are tagged `issued_by_gate`, live at most `new_user.token_ttl` (and `LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS`), and cannot be rotated.

## OAuth gate — `kind: oauth` (RFC FA P5)

**Why a separate kind, not OIDC.** GitHub, GitLab and Gitea sign people in with OAuth 2.0 but issue no signed ID token, so there is nothing to verify the way the OIDC gate does. The OAuth gate runs the same redirect login (code + PKCE, a `state` bound to the browser's login cookie, `GET /v1/_auth/login/{gate}` → the provider → `GET /v1/_auth/complete/{gate}`), then asks the provider's API who the person is. Everything after that — `identity_map`, provisioning, group sync, the Web UI session — is the OIDC gate's, unchanged.

```yaml
auth:
  gates:
    gh:
      kind: oauth
      preset: github                  # github | gitlab | gitea | generic
      label: "Sign in with GitHub"
      client_id: Iv1.0123abcd
      client_secret_env: LOOMCYCLE_GATE_GH_SECRET   # an env var NAME; a literal is refused
      # base_url: https://ghe.example # GitHub Enterprise / self-hosted GitLab; required for gitea
      allowed_orgs: [acme]            # only these orgs (and their teams, as acme/<team>) become groups
      require_org: true               # refuse a person in none of them
      trusted: true                   # needed for identity_map.groups
      identity_map: { tenant: acme, provision: auto, groups: { provision: true } }
    sso:
      kind: oauth
      preset: generic
      client_id: loomcycle
      client_secret_env: LOOMCYCLE_GATE_SSO_SECRET
      auth_url: https://sso.example/authorize
      token_url: https://sso.example/token
      userinfo_url: https://sso.example/userinfo
      claims: { subject: sub, email: email, email_verified: email_verified, name: name, groups: roles }
      allowed_orgs: [staff]           # generic: the group values admitted
      identity_map: { tenant: acme, provision: known }
```

- **The subject** is `<gate>:<the provider's numeric user id>` — never the login name, which its owner can rename and someone else can then take. An `identity_map` may use only `sub`, a verified e-mail's domain and the gate's own groups; one that names `login`, `name` or `username` fails to load.
- **E-mail** is recorded only when the provider says it is verified: on GitHub the primary *and* verified address from `/user/emails` (the public profile address is ignored); on GitLab the primary address only when `/api/v4/user/emails` lists it with its own `confirmed_at` (the account's `confirmed_at` is not enough); for `generic` only a JSON `true` in the `email_verified` claim. And only when `trust_email` is on: its default is on for github.com and gitlab.com and **off** for a self-managed instance (`base_url`) and for `generic`, whose address confirmation loomcycle cannot see. An `identity_map` that picks the tenant from the e-mail domain (`tenant_claim: email_domain`) is only as safe as the provider's confirmation: use it only with a provider that enforces it.
- **Who may sign in.** On public github.com or gitlab.com anyone has an account, so a `github` or `gitlab` gate without `base_url` refuses to load unless it sets `allowed_orgs` with `require_org: true`, or says `allow_any_account: true` to admit any account there on purpose (as the OIDC `google` preset requires `allowed_domains`). A self-managed instance (`base_url`) controls its own accounts and is not held to this.
- **Groups.** An organisation, team or group becomes a loomcycle group only when `allowed_orgs` lists it (GitHub/Gitea: the org and `org/team`; GitLab: a group path under a listed top-level group; generic: the listed values of `claims.groups`). With no `allowed_orgs` the gate asserts no groups and does not even read memberships. Syncing them into loomcycle groups needs `trusted: true` and `identity_map.groups`, as on the OIDC gate. GitLab asks for `read_api` only when `allowed_orgs` is set.
- **Needs** `LOOMCYCLE_PUBLIC_URL` (the redirect URI is `<public URL>/v1/_auth/complete/<gate>` — register exactly that with the provider) and an `identity_map`. `base_url`, `auth_url`, `token_url` and `userinfo_url` must be `https` (http only on loopback). `scopes` replaces the preset's; `token_auth: basic | post` picks how the client authenticates at the token endpoint.
- **Account linking** through an OAuth gate is refused: an OAuth provider cannot prove that the person signed in afresh, which linking requires. Link through an OIDC or password gate.

## Header and AWS IAM gates — `kind: header`, `kind: awsiam` (RFC FA P3)

**Why a signed assertion, never an identity header.** A proxy in front of loomcycle (Cloudflare Access, an AWS ALB, Traefik/nginx forward-auth, oauth2-proxy) has often already signed the person in. Trusting a plain `X-Forwarded-User` from it is how the 2026 ForwardAuth header-smuggling CVEs happened: the proxy strips `X-Forwarded-User`, the client sends `X_Forwarded_User`, and a backend that merges the two believes the client. So a header gate believes only a **signed** assertion, only from the proxy's own addresses, and strips every alias of its header (any spelling that differs only in case, `-`, `_`, `.` or other punctuation) from every request before any handler runs.

```yaml
auth:
  gates:
    cloudflare:
      kind: header
      preset: cloudflare-access          # Cf-Access-Jwt-Assertion, RS256, the team's JWKS
      team_domain: acme.cloudflareaccess.com
      audience: 9f3c…                    # the Access application's AUD tag
      trusted_proxy_cidrs: [172.18.0.0/16]   # the cloudflared container's network
      identity_map: { tenant: acme, provision: known }
    alb:
      kind: header
      preset: aws-alb                    # x-amzn-oidc-data, ES256, key per kid from AWS
      alb_arn: arn:aws:elasticloadbalancing:eu-west-1:123456789012:loadbalancer/app/web/50dc6c495c0c9188
      issuer: https://login.acme.com     # optional: the IdP the ALB is configured with
      client_id: loomcycle-web           # optional: the ALB's OIDC client id
      trusted_proxy_cidrs: [10.0.0.0/20] # the ALB's subnets
      identity_map: { tenant: acme, provision: auto }
    proxy:
      kind: header
      preset: forward-auth-hmac
      secret_env: LOOMCYCLE_GATE_PROXY_SECRET   # the operator's environment only
      trusted_proxy_cidrs: [127.0.0.1]
      identity_map: { tenant: acme, provision: auto }
    ci:
      kind: awsiam
      server_id: loomcycle.acme.internal        # default: LOOMCYCLE_PUBLIC_URL's host
      allowed_arns: ["arn:aws:iam::123456789012:role/ci-*"]
      sts_regions: [eu-west-1]                  # regional STS hosts accepted besides sts.amazonaws.com
      identity_map: { tenant: acme, subject: arn, provision: auto }
```

- **Every key is required where it guards something.** `trusted_proxy_cidrs` is required for every header preset (a header from any other peer is refused, and `0.0.0.0/0` is refused at load). `aws-alb` needs `alb_arn`: the regional key endpoint serves keys for **every** ALB in the region, so a valid signature from an ALB in someone else's account verifies unless its `signer` is checked (the "ALBeast" bypass). `awsiam` needs `allowed_arns` with a literal 12-digit account in each pattern, because STS answers for every AWS account in the world (`*` may appear only after the account). Both kinds need an `identity_map`: the gate says who someone is, never which tenant they belong to. An unknown preset, a key of another preset, and a literal secret are load errors (`loomcycle validate` reports them), and so are two header gates of one preset with different `trusted_proxy_cidrs`: they read the same headers, and a header one gate does not trust from a peer is removed before the other gate sees it.
- **forward-auth-hmac**, the format your proxy implements: on each request it sets `X-Loomcycle-Identity` to a JSON object (`sub` required; `email`, `email_verified`, `name`, `groups`, `tenant` optional) and `X-Loomcycle-Identity-Signature: t=<unix seconds>,n=<nonce>,v1=<hex>`, where `v1` is HMAC-SHA256 under the shared secret of `"loomcycle-identity-v1\n" + t + "\n" + n + "\n" + <the identity header, byte for byte>`, `n` is 16–128 random `[A-Za-z0-9_-]` characters, new per request, and `t` within five minutes of the server's clock. A nonce is accepted once. The secret is at least 32 bytes; `secret_env` must be a `LOOMCYCLE_*` (or allowlisted) name that is not one of loomcycle's own secrets. It is never a literal in the file and never a stored credential (`$cred:`): a secret that verifies identities must be the operator's, since a tenant able to set it could forge any identity the gate maps into that tenant.
- **How a browser signs in.** The login page shows "Continue as signed in by *label*" (the label defaults to "Cloudflare Access", "your AWS load balancer", or the gate's name). The button's same-origin `POST /v1/_auth/complete/<gate>` carries the proxy's assertion; a verified one is mapped through `identity_map` (provisioned per `provision`, with the `auth.lifecycle` defaults and group sync for a `trusted` gate) and becomes a session. The page never signs in by itself when it opens. **The session stays bound to the proxy:** every request it authenticates must carry a valid assertion of the same gate that maps to the same tenant and subject, or the session ends. Signing out of Cloudflare Access ends the loomcycle session on the next request, and a copied cookie does nothing without the person's edge session. When the gate itself cannot check an assertion (the JWKS or the ALB key endpoint unreachable, the replay record down) the request is refused but the session is kept, and a sign-in answers `503 gate_unavailable`: an outage does not sign everyone out. Cloudflare Access issues a token only after its identity provider (or its one-time PIN) authenticated the person, so the gate treats the token's e-mail as verified; with `tenant_claim: email_domain`, put an identity provider behind Access that verifies addresses.
- **How a machine gets a token (`kind: awsiam`).** The workload SigV4-signs an `sts:GetCallerIdentity` request (with `X-Loomcycle-AWS-Server-ID: <server_id>` among the signed headers) and posts it, unsent, to `POST /v1/_auth/assert` as `{"gate": "ci", "iam_http_request_method": "POST", "iam_request_url": b64, "iam_request_headers": b64(JSON), "iam_request_body": b64}` — Vault's AWS login field names, so its client helpers produce the body. loomcycle sends it only to `sts.amazonaws.com` or an `sts_regions` host (never to the URL the client names), accepts each signature once on every replica, and maps the answered ARN (an assumed role as its role ARN) through `allowed_arns` and `identity_map`. The answer is an issued token: the user's access_mode scopes, tagged with the gate, living at most an hour (GetCallerIdentity does not say when the caller's credentials expire, so it takes an assumed-role session's default), and never beyond `identity_map.new_user.token_ttl` or `LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS`. A refusal is the external gates' opaque `401 invalid_assertion`, whatever the reason, so the route does not say which gates are AWS IAM gates; refused attempts are throttled per client address (`429 throttled`) in the same count as the external gates' refusals. A throttled address is still verified, because workloads share egress addresses (a NAT gateway), and one failing must not lock the others out; it may hold only two STS checks at a time on each replica. A signed request whose signed headers include a hop-by-hop or encoding header (`Accept-Encoding`, `Connection`, `Transfer-Encoding`, …) is refused before STS is asked. If the replay record cannot be written, the login answers `503 gate_unavailable` and is not counted. STS puts no authorization in front of GetCallerIdentity, so MFA cannot be required here: this gate is for machines, and it never appears on the login page.
- **Restart, not reload.** Like the password gate, the edge gates are built at boot; a reload that adds one leaves it refusing until a restart.
- **`loomcycle doctor`** asks each endpoint an edge gate reaches at sign-in time (a `cloudflare-access` team's JWKS, which must answer 200; the ALB region's key host; STS, globally and in each `sts_regions` region) and warns about one it cannot reach.

## Passkeys — second factor and `kind: passkey` (RFC FA P6)

**Why passkeys, and why loomcycle keeps only public keys.** A passkey (a WebAuthn credential) is a key pair the person's device or security key holds; the private key never leaves it, and it signs only for this site's origin, so it cannot be phished onto a look-alike page. loomcycle stores the credential id and the **public** key (plus the authenticator's model, a signature counter and flags): a full read of the table signs nobody in. Every cryptographic check — attestation and assertion parsing, the COSE key, challenge, origin, RP ID, user verification and signature — is done by [go-webauthn](https://github.com/go-webauthn/webauthn) (BSD-3-Clause).

```yaml
auth:
  gates:
    local: { kind: password }             # passkeys are a second factor here
    keys:  { kind: passkey, label: "Sign in with a passkey" }   # password-less sign-in
```

- **The relying party is `LOOMCYCLE_PUBLIC_URL`.** Its host is the RP ID and its origin the only accepted origin; it must be `https://` with a domain name (`http://localhost` for development). A `kind: passkey` gate without a usable public URL fails the load; a password gate without one simply offers no passkeys. Changing the public URL's host orphans every passkey registered under the old one.
- **Registering.** From `/ui/account`, a person signed in through a password, identity or passkey gate adds a passkey (discoverable, with user verification — a PIN or biometrics). Never from a pasted token's session: a narrow token must not be able to mint a sign-in with the user's full reach. Adding or removing one is a step-up in the same request: a password account confirms its current password and the second factor a sign-in would ask for; a passkey-only account confirms with one of its passkeys; an identity-provider account must have signed in within `auth.session.reauth_window`. At most ten passkeys per account; the last way into an account, and the last second factor of a password a gate requires one for, cannot be removed. Neither can a password account's last usable passkey while flagged ones remain and it has no authenticator app (`409 flagged_passkeys_remain`): flagged passkeys still require a second factor at the password sign-in, so remove them, or add an authenticator, first. A way in is a password or an identity at a gate the login page offers — a SCIM, device or non-interactive gate's identity signs nobody in and does not count — and two removals at once cannot take the last usable passkey between them.
- **As a second factor.** At a password gate, an account with a passkey answers a right password with `401 second_factor_required` and a passkey offer; the login page prompts for the passkey. `require_mfa` is met by a passkey. An account that has a passkey **never signs in on its password alone**: if the server cannot use passkeys now (the public URL changed, or every passkey was refused) and the account has no authenticator app, the login is refused (`403 second_factor_unavailable`).
- **Password-less (`kind: passkey`).** The login page's button asks the browser for any passkey this site has; the challenge is bound to the browser that asked, single-use and five minutes long, and user verification is required. The session is bound to the passkey: removing it ends the session. The gate takes only a `label`, there is at most one, and it does not count as a strict deployment's interactive gate (a passkey is registered from another gate's session).
- **Cloned authenticators.** A signature counter that does not move forward refuses the sign-in and flags the passkey for good (`auth_passkey_flagged`); the person removes it.
- **Operators.** `DELETE /v1/_authgate/{gate}/credentials/{subject}` (a lost phone or key) removes the passkeys with the password and TOTP. Deleting a user removes its passkeys. Passkeys do not travel in snapshots.
- **Audit.** `auth_passkey_registered`, `auth_passkey_removed`, `auth_passkey_flagged`, and `auth_login_failed` with the reason; never a key or a challenge.

## SCIM 2.0 provisioning — `kind: scim` (RFC FA P6)

**Why SCIM goes through a gate.** An identity provider (Okta, Entra ID, OneLogin, JumpCloud) pushes who joins, moves and leaves. loomcycle treats that push exactly as an external gate's sync: the same identity map decides the user, the floor and the groups, and the same removal policy handles a leaver. SCIM never hard-deletes anyone.

```yaml
auth:
  gates:
    okta:
      kind: scim
      trusted: true                     # may assert accessMode and sync groups
      identity_map:
        tenant: acme                    # optional: serve only this tenant
        groups: { provision: true, map: { sales-emea: sales } }
        new_user: { access_mode: tenant, groups: [staff] }
        authoritative_for_users: true   # DELETE / active:false remove users
      max_sync_removals: "10%"          # removals per rolling 24 hours (default 10%, at least 5)
      max_sync_creates: 1000            # creates per rolling 24 hours (default 1000)
      on_removed: { unbind_after: 168h }
```

- **The credential.** Mint a token holding `scim:provision` **alone** for the tenant (`OperatorTokenDef create … scopes: [scim:provision]`) and give the provider `https://<public URL>/scim/v2` with it as the bearer. It reaches `/scim/v2/*` and nothing else, gRPC refuses it, and it acts in its own token's tenant only; no other token reaches `/scim/v2`. The routes ask their own ACL questions (`read|manage principal:scim:users`, `principal:scim:groups`), which the token's `builtin:scim-provisioner` baseline allows. At most one `kind: scim` gate; it is never offered as a sign-in and cannot be named in `auth.tenant_policies`.
- **Users.** `POST /Users` provisions `<gate>:<SCIM id>` (the server's id; never a userName, e-mail or externalId, which a provider can rename) at the identity map's `new_user` floor. `identity_map.provision` is always `auto`; `tenant_claim`, `subject`, `subject_claim_immutable` and `legacy_subject_prefix` do not apply. A user created `pending` (an approval queue) reads `active: false` and stays pending whatever SCIM sends — approval is an operator's. The loomcycle extension's `accessMode` needs `trusted: true`; on an untrusted gate it is refused (403), not ignored. An update of an active user whose account was unlinked from the gate answers 403 until the account is linked again: the resource's own attributes are stored, `accessMode: isolated` and `active: false` take effect, `accessMode: tenant` does not, and group memberships change only as below. `active: true` does not re-enable such a user, and that refusal stores nothing; any other update of one who is disabled is stored and answers 200.
- **Only an operator unlinks a SCIM account.** A user who tries it on their own gets `403 scim_account`, the account page shows no Unlink button for it, and `GET /v1/_users/{subject}/identities` marks it `operator_only_unlink: true`. Otherwise a member could stop receiving the restrictions the provider sends.
- **Groups of an unlinked user.** A group push takes an unlinked user out of a group as it does any user. When an operator unlinked the account, the push adds them to no group. The push answers as usual and syncs the other members: the provider is not told, and the join held back is audited as `auth_gate_sync_refused` with the groups' names. **This holds for a group that only restricts, too: a user who can still sign in another way does not receive restrictions the provider adds later.** Link the account again, after which the provider's next update of the user adds the groups, or disable the user. An account its own user unlinked, before that was refused, holds nothing back: a push adds the user to groups as usual. To hold such a user's joins too: if `GET /v1/_users/{subject}/identities` lists the account under `unlinked`, an operator links it again (`POST` on the same path with `{"gate": "<gate>"}`, plus `external_subject` when several accounts of the gate were unlinked) and then unlinks it (`DELETE /v1/_users/{subject}/identities/{gate}`). An account whose unlink was not recorded is not listed, and the `POST` is refused (`403 link_needs_own_session`); the provider's next update of the user, who must not be disabled, links it again, and then the operator's `DELETE` is enough.
- **Leavers.** `DELETE /Users/{id}` and `active: false` need `authoritative_for_users`, and run the removal policy: the user is disabled at once (sessions end, delegated tokens retire) and kept, unbound after `unbind_after`, erased only per `erase_after`. At most `max_sync_removals` removals per gate and tenant in 24 hours — counted and recorded in one database transaction, so concurrent requests cannot pass it (`429` beyond). A percentage is of the gate's users in the tenant who existed, and were not disabled, when the 24 hours began: users the provider creates inside the window never raise its own ceiling, and its removals there do not shrink it (a count needs no base). A request whose status change is refused (403, 429) writes none of its other attributes. `active: true` re-enables only a user SCIM itself disabled, back to the status it had then, at the new-user floor; an operator's or another gate's disable stands (403). Re-enables count against the same ceiling per 24 hours (`429` beyond), and a user re-enabled inside the window is left out of the percentage base. While the removal runs a stage (the sweeper unbinding or erasing), or once the user was erased, a re-enable is `409`. An operator's removal takes SCIM's over, and an operator's plain disable (`PATCH /v1/_users/{subject}` with `status: disabled`) takes the user from SCIM in the same database write.
- **Joiners.** At most `max_sync_creates` users per gate and tenant in 24 hours (`429` beyond; default 1000 — raise it for a larger directory's first import), counted and recorded in one database transaction.
- **Groups.** Need `identity_map.groups` on a trusted gate (otherwise group writes are 403). A SCIM group's members are synced, added and removed, into the loomcycle group whose external id is `<gate>:<displayName as a slug>` ("Sales EMEA" is `sales-emea`, the key for `groups.map`), created when `groups.provision`. A local group and another gate's groups are never touched, and deleting a SCIM group leaves the loomcycle group (its bindings are yours) and re-syncs the former members. A group change or delete that fails part-way answers 500, and repeating it finishes it: each write of a group also syncs the members and former members whose place in the loomcycle group does not match. The exception is a user added to the loomcycle group by hand before SCIM named them: nothing looks for those, so their next sync moves them. A delete removes the SCIM group only once its members were re-synced. A user kept in a loomcycle group by a locked deny list stays there after the SCIM group is renamed or deleted, is recorded then (`auth_unbind_kept_locked`), and later group writes neither sync nor record them again for it, a new SCIM group of the same name included. Anyone else an older group of that name left behind is taken out when a SCIM group is created with, or renamed to, that name; if that fails the answer is 500, and a PUT of the group finishes it. Each group write also takes up to 200 users out of loomcycle groups of this gate that no SCIM group leads to any more; that never changes the write's answer, and later writes take the rest. So three things remove or restore memberships at the next group write: changing a loomcycle group's `external_id` so that it matches no SCIM group takes out the users the gate added; a snapshot restored into another instance carries the groups and their members but no SCIM groups, so users leave every group the provider has not pushed again (push all groups at once after a restore); and a SCIM member an operator took out by hand is put back by the next write of that SCIM group. One request names at most 10,000 member references across all of its operations.
- **Supported:** Users and Groups CRUD and PATCH, `eq` filters on `userName`, `externalId` and `displayName`, `startIndex`/`count` paging (at most 100), `excludedAttributes=members`, ServiceProviderConfig, ResourceTypes, Schemas. Not supported: bulk, sort, ETags, password changes.

## Strict mode: personal tokens only from a gate — `auth.strict.user_tokens` (RFC FA §4)

```yaml
auth:
  mode: strict
  strict:
    user_tokens: gate_only     # any (default) | gate_only
```

In strict mode a hand-minted **per-user** token (a minted token, frozen or inherit, no gate issued, with no operator-plane scope, whose subject is a registered user) is never a Web UI sign-in. With `user_tokens: gate_only` it is refused on every transport too (HTTP, gRPC, A2A, MCP), checked on each request, and `POST /v1/_users/{subject}/tokens` refuses to mint (`403 user_tokens_gate_only`): a person's API token comes only from a gate — `loomcycle login` (device login), an app sign-in, an external or AWS IAM gate. Operator and tenant tokens, service tokens (a subject that is no user), `auth:manage`, `scim:provision`, declared principals and `LOOMCYCLE_AUTH_TOKEN` are machine credentials and unaffected. A user created later for a service token's subject makes that token per-user. `gate_only` outside strict mode fails the load.
