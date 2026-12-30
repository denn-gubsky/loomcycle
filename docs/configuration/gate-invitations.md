# Gate invitations — invite a person to an OIDC gate by address: `identity_map.invitations` (RFC IV)

[All configuration pages](../CONFIGURATION.md)

An operator can let one named person in through an OIDC gate before that person has ever signed in. The invitation says "whoever proves they hold this address at their first sign-in is this user". That sign-in binds the provider's own id to the user. The address is then never asked again: if it later goes to another person, that person is a stranger to the gate.

```yaml
auth:
  gates:
    google:
      kind: oidc
      preset: google
      client_id: 1234.apps.googleusercontent.com
      client_secret_env: LOOMCYCLE_GATE_GOOGLE_SECRET
      allow_any_account: true
      identity_map:
        tenant: customers
        provision: known        # a person nobody invited is refused
        invitations: true       # default false
```

On any other preset, list the e-mail domains the provider is trusted to verify addresses in:

```yaml
    corp:
      kind: oidc
      preset: keycloak
      issuer: https://sso.example.com/realms/corp
      client_id: loomcycle
      client_secret_env: LOOMCYCLE_GATE_CORP_SECRET
      identity_map:
        tenant: customers
        invitations: true
        invitation_domains: [example.com, example.org]   # exact domains; a subdomain is another domain
```

`invitations: true` loads only on `kind: oidc`, with the subject claim left at `sub`, and not with `provision: never`. It does not load on `preset: entra`, whose tokens do not say an address is verified, nor on any preset but `google` without `invitation_domains`. The list does not apply to `google`. With `provision: auto` an invited person becomes the invited user and anyone else gets a new one.

| Route | What |
|---|---|
| `POST /v1/_users/invitations` | Invites. Body: `gate`, `email`, and either `subject` (a user of the tenant) or `create: {subject, access_mode, groups}`, all optional, to make the user in the same call (`inv-<random>`, `isolated`, no groups). Also optional: `expires_at` (RFC 3339, 7 days when left out, 30 at most) and `note` (one line, at most 500 characters). `201` with the invitation. |
| `GET /v1/_users/invitations` | `{"invitations": [...]}`, those neither used nor ended. `live: false` marks one that has expired and is not ended yet. `?all=1` adds the used and the ended ones, for 30 days after that. An `auth:manage` token sees only those it could end itself. |
| `DELETE /v1/_users/invitations/{id}` | Ends one. `204`, also when repeated; `409 invite_used` when the person signed in with it. |

```bash
curl -X POST "$LOOMCYCLE_BASE_URL/v1/_users/invitations" \
  -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" -H "Content-Type: application/json" \
  -d '{"gate":"google","email":"ann@example.com","create":{"groups":["customers"]},"note":"order 1207"}'
```

`GET /v1/_users/{subject}` carries `invitations`, the count of the user's live ones, when there are any. In `@loomcycle/client` the calls are `createGateInvitation`, `listGateInvitations` and `endGateInvitation`.

- **loomcycle sends no mail.** Tell the person yourself, and send them to the gate's sign-in page. There is no secret in the invitation, so a forwarded message lets nobody in.
- **Who may call.** A `substrate:tenant` operator for its own tenant, or an admin for any (`?tenant=`). An `auth:manage` token too, naming the tenant: it makes only `isolated` users in no group, and invites, lists and ends only for users at the provisioning floor. Raising such a user's authority ends the invitations it made. `groups` asks the same access-control questions as adding the member on the group route. One operator makes at most 60 an hour (`429 too_many_invitations`).
- **A rule about one user holds here too.** Inviting and ending ask `manage` on `principal:user:<subject>`, as the `/v1/_users/{subject}` routes do; listing asks what listing users asks.
- **Approval.** A user made by the call is `active`: an operator's invitation is the approval. Made by an `auth:manage` token on a gate whose new users are `pending` (on a gate with several tenants: those of the invited tenant, by any rule or by `otherwise`), it is `pending` too. An invited user that is `pending` stays so after the sign-in.
- **The user exists before the person arrives.** So it can be given groups, a budget and guest memberships first. It must not be disabled, erased or a guest, nor be named `<gate>:<id>`, and it must have no identity at the gate (`409 identity_exists`; `DELETE /v1/_users/{subject}/identities/{gate}` removes one, and is how you move a person to another account).
- **The address.** Compared after trimming and lower-casing A–Z; dots and `+tags` count. One open invitation per gate and address, in all tenants together (`409 invite_exists`). A user may be invited under several addresses; the first one used ends the others at that gate.
- **What the sign-in needs.** The provider says the address is verified (`email_verified` is the JSON boolean `true`; the string `"true"`, which some providers send, does not count here) and it is the provider's to vouch for. With Google: `@gmail.com`, `@googlemail.com`, or a Workspace account whose `hd` claim is the address's domain. With any other provider: the address's domain is in `invitation_domains` (an invitation for another domain is refused with `400 email_domain_not_allowed`). At a [gate for several tenants](gate-tenants.md), an address in a claim rule's domain is invited only into that rule's tenant (the same answer). An address in a secondary domain of a Workspace does not match, because `hd` names the primary one. The identity map must land the account in the invitation's tenant. An account linked to a user already keeps that user and leaves the invitation alone.
- **One provider.** An invitation holds for the provider the gate used when it was made. Point the gate at another `issuer` and its open invitations stop matching. Each still holds its address until it expires or is ended, so end it before inviting the person again.
- **An account that was unlinked** comes back only with an invitation made after the unlink, and, when an operator unlinked it, only with an operator's (not one made with an `auth:manage` token). Unlinking ends the user's open invitations at the gate, so unlink first and invite afterwards. See [an unlinked account stays out](web-ui-sign-in.md#oidc-gate--kind-oidc-rfc-fa-p1).
- **When it does not match** the gate's ordinary rule decides, and the person sees its ordinary answer. The audit stream says why: `auth_login_failed` with `invite_wrong_issuer`, `invite_address_not_authoritative`, `invite_wrong_tenant`, `invite_user_unavailable`, `invite_user_above_floor` or `invite_does_not_lift_unlink`.
- **Expiry.** An expired invitation matches nothing from that instant. The hourly sweep ends it, or the next invitation for the address does. A disabled user's invitation is refused while the user is disabled.
- **Turning the option off** stops invitations at the next sign-in. The rows stay, and can still be listed and ended.
- **Audit.** `auth_invite_created`, `auth_invite_ended`, `auth_invite_expired` and `auth_invite_redeemed`, with the gate, the user and the address's SHA-256 (`auth_email_sha256`), never the address. Creating and ending are refused with `503` when they cannot be recorded.
- **What removes them.** The hourly sweep deletes an invitation 30 days after it was used or ended; the user and the link to their account stay. Deleting or erasing the user removes its invitations, used ones included. A snapshot does not carry them: invite the person again on the new deployment.
- **A user whose subject is exactly `invitations`** can no longer be read with `GET /v1/_users/{subject}`: the path is the list.
