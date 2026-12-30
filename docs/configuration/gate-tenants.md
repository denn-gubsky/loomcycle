# One gate for several tenants: `identity_map.tenants` and `rules` (RFC JK)

[All configuration pages](../CONFIGURATION.md)

One OIDC gate, and one button on the sign-in page, can bring each person into the right tenant: an organisation's staff by a claim the provider signs, an invited person by their invitation, and anybody else by the gate's last rule.

```yaml
auth:
  gates:
    google:
      kind: oidc
      preset: google
      client_id: 1234.apps.googleusercontent.com
      client_secret_env: LOOMCYCLE_GATE_GOOGLE_SECRET
      allow_any_account: true
      trusted: true                       # needed here for access_mode: tenant
      identity_map:
        tenants: [staff, customer-a, customer-b]
        rules:
          - claim: hd                     # the account's Workspace, as Google signs it
            equals: example.com
            tenant: staff
            provision: auto               # never | known (default) | auto
            new_user: { access_mode: tenant }
        invitations: true
        otherwise: refuse                 # the default; or { tenant: lobby }
```

At every sign-in the first of these that applies decides:

1. **A claim rule matches.** The account belongs to that rule's tenant and no other. It signs in to its linked user there, or an invitation into that tenant is redeemed, or the rule's `provision` decides. An account linked in another tenant is refused.
2. **The account is linked** to a user at this gate. It signs in as that user.
3. **An [invitation](gate-invitations.md)** names its verified address. It becomes the invited user, in the invitation's tenant.
4. **`otherwise`.** It is refused, or becomes a `pending` user in the named tenant.

- **`tenants`** lists every tenant the gate may land anybody in. A rule or an `otherwise` that names another one does not load. Adding a customer's tenant is a config change; no tenant's operator can do it.
- **`rules`** compare one claim with one value, exactly. If two rules match an account, the first in the list decides. On `preset: google` the only claim is `hd`. `email_domain` is refused on every preset: an address does not say who controls the account.
- **`provision` and `new_user`** go on each rule, not on the gate. `new_user` beyond `auth.lifecycle.new_user` needs `trusted: true` on the gate. A rule takes no `token_ttl`.
- **What does not combine.** `tenants` replaces `tenant`, `tenant_claim` and `allowed_tenants`, and does not load with `groups` (group sync). It applies to `kind: oidc` only. A gate without `tenants` works as before.

## Why the claim rule comes first

One open invitation holds an address at a gate in all tenants together. If invitations came first, an operator of any tenant on the gate could invite a staff address before that person's first sign-in and keep the account. So a rule's accounts are out of every other tenant's reach, and an invitation for an address in a rule's `hd` domain is refused in any other tenant (`400 email_domain_not_allowed`).

Addresses that no rule covers have no such protection. The first tenant to invite `ann@gmail.com` holds that address, and the person joins that tenant. An admin can end the invitation (`?tenant=`), and the account can be unlinked afterwards. Share a gate only between tenants whose operators you trust that far.

## When a way in ends

- **A link of an account a claim rule owns**, whatever made it, holds only while a claim rule still gives the account that tenant. Remove the rule, or move the account out of the organisation, and the person is refused at the next sign-in.
- **Any other link** (an invitation, `otherwise`, the account page in a tenant no rule names, an operator linking an unlinked account again) holds while its tenant is listed. Unlinking such an account and linking it again changes neither this nor the point above.
- **A link from before this version** does not say how it was made. It becomes the claim rule's at the next sign-in the rule matches. In a tenant that a rule names, an account the rule does not match is refused: unlink it, then link it again as an operator or invite it.
- **An account a person linked themselves** before a rule named their tenant is refused too when the rule does not match it.
- **A tenant taken out of `tenants`** ends sign-in for its people at this gate. A session that is open already lasts until it ends or is revoked.
- **An account that was unlinked** in any tenant is not a new person to `otherwise`. It may be invited into another tenant. A claim rule does not make a new user for an account unlinked in that rule's tenant.

One account is one user at a gate. A person who works in two tenants is a [guest](guests.md) in the second.

A signed-in user can link an account of this gate from the account page when their tenant is listed and no rule gives the account to another tenant. In a tenant a rule names, the rule must match the account: a personal account linked by a member of staff would keep working after they left. An operator can still invite one.

## What is recorded

`auth_login`, `auth_provisioned` and `auth_login_failed` carry `auth_landed_by`: `claim:<n>` (the rule's position in the list, from 1), `link`, `invitation` or `otherwise`. A refusal is written to the tenant it was decided for, where that tenant's operator can read it. A refusal of somebody no step knew names no tenant, so only an admin reads it. The person sees the same answer in every case, except that an unlinked account is told so.

`GET /v1/_authgate` (admin) lists a gate's `tenants`, `rules`, `otherwise` and `adopt_links`, and whether it is `hidden`.

## Moving from one gate per tenant

A link belongs to the gate it was made at, so people who signed in through an older gate are new to this one. `adopt_links` lets them keep their users:

```yaml
auth:
  gates:
    google:
      # ... as above
      identity_map:
        tenants: [staff, customer-a, customer-b]
        rules: [{ claim: hd, equals: example.com, tenant: staff, provision: auto }]
        adopt_links: [google-staff, google-customers]
    google-staff:
      kind: oidc
      hidden: true                        # no button on the sign-in page
      # ... unchanged
```

An account with no link at the new gate is looked up at the older ones, in the listed order. The first usable link signs it in as the same user and is copied to the new gate (`auth_identity_linked`). From then on the older gate is not asked.

- **The claim rule still comes first.** A link in another tenant than the rule's is not used, and the rule decides as for a new account.
- **A link is usable** only while the older gate itself would sign the account in, by its `allowed_domains` and its `identity_map`, and while its tenant is in `tenants`. The rules of "When a way in ends" apply to it too. Otherwise the next gate is asked, then an invitation, then `otherwise`.
- **An older gate that admits people by their domain** (`allowed_domains`, `tenant_claim: hd`, or its own `rules`) needs a `hd` rule here for each of those domains, or the config does not load. The rule keeps asking for the domain, so whoever leaves it is refused. An older gate with another `tenant_claim` cannot be named.
- **An account unlinked at an older gate** is unlinked for this one: in a claim rule's own tenant, and for `otherwise` in any tenant. An operator links it again at the older gate, or invites the person here after the unlink.
- **Set `adopt_links` before people use the new gate.** Whoever got a new user there keeps it.
- **After the copy there are two links.** To remove a person, disable the user, or unlink the account at both gates.
- **Google only.** Both gates must be `preset: google`, where an account has the same id at every client.
- **The older gate stays in `auth.gates`** for as long as its links are adopted. Taking it out before `adopt_links` stops naming it does not load.

`hidden: true` works on `kind: oidc`, `oauth` and `external`. It only takes the button off the sign-in page and off the account page's list of accounts to link. The gate still signs people in from its own address (`/v1/_auth/login/<gate>`) and from an app that names it, so it is no way to close a gate. A strict deployment needs at least one interactive gate that is not hidden.
