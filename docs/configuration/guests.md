# Guests — a user of another tenant works in yours: `auth.guests` (RFC IP)

[All configuration pages](../CONFIGURATION.md)

```yaml
auth:
  guests:
    sources: [engineers]   # home tenants guests may come from; empty (the default) turns guests off
    max_ttl: 0             # cap on a membership's life, e.g. 30d or 720h; 0 = no cap
```

A **guest** is a user of one tenant (the home tenant) whom an operator of another tenant (the admitting tenant) admits to work there. It is an ordinary user of the admitting tenant with the subject `guest:<home tenant>:<home subject>`: that tenant's access-control lists, groups, token budgets, usage report and audit stream apply to it, and nothing of the home tenant does. A guest reaches the admitting tenant only, and never holds more than a member's scopes: an operator or `auth:manage` token made for a guest's subject is refused.

With `sources` empty every route below answers `404`, and nothing else changes.

| Route | What it does |
|---|---|
| `GET /v1/_users/guests` | `{"guests": [...]}`, the tenant's memberships that were not ended. `live: false` marks one that has lapsed and is not ended yet. |
| `POST /v1/_users/guests` | Admits. Body: `home_tenant`, `home_subject`, `access_mode` (`tenant` or `isolated`) and, all optional, `groups`, `expires_at` (RFC 3339), `note` (one line, at most 500 characters). `201` with the guest. |
| `PATCH /v1/_users/guests/{subject}` | Changes `groups` (the whole list), `expires_at` (`null` removes it) or `note`; an absent field stays. |
| `DELETE /v1/_users/guests/{subject}` | Ends the membership. `204`, also when repeated: a repeat ends whatever a failed call left. |

```bash
curl -X POST "$LOOMCYCLE_BASE_URL/v1/_users/guests" \
  -H "Authorization: Bearer $OPERATOR_TOKEN" -H 'Content-Type: application/json' \
  -d '{"home_tenant":"engineers","home_subject":"alice","access_mode":"tenant","groups":["deployers"],"expires_at":"2027-03-01T00:00:00Z","note":"March release"}'
```

- **From the Web UI and the TypeScript client.** The Users page marks guests, shows where each comes from and until when, and admits, changes and removes them; its **+ Guest** button is there only while guests are on. `@loomcycle/client` has `listGuests`, `admitGuest`, `updateGuest` and `removeGuest`, and `listMyTenants` for an app's tenant picker.
- **What an agent is told.** A guest's run reads `identity.guest` (`home_tenant`, `home_subject`, `expires_at`) in `Context op=self`; the `Identity` tool shows the same for a person the caller may read.
- **Who may call.** A `substrate:tenant` operator for its own tenant, or an admin for any (`?tenant=`). Not a member, a guest or an `auth:manage` token. Setting `groups` asks the same access-control questions as the group member routes.
- **What an admission checks.** The home tenant is in `sources` (`403 guest_source_not_allowed`) and the home user exists, is active and is not itself a guest (one answer for all three, `404 home_user_not_found`). A user who is already a guest is `409 guest_exists`; a local user that holds the guest's subject is `409 user_exists`. While guests are on, `POST /v1/_users` refuses a subject that starts with `guest:`; a user made under such a name earlier stays an ordinary local user.
- **What listing a source means.** Every tenant's operator may then admit any active user of that tenant, without asking its operator, and by doing so learns that the user exists and their display name. List only tenants whose people you are ready to show to the others.
- **`access_mode` is a real choice.** `isolated` keeps the guest to its own documents, memory and runs, so it cannot see the tenant's work. `tenant` lets it work with the tenant's data as a member does; narrow that with a list bound to the tenant or to a group the guest is in.
- **Entering.** The person signs in at home as always; an app then asks for the admitting tenant with `tenant=<id>` on the authorize request and gets the guest's tokens there (see **Entering another tenant as a guest** under App sign-in). An operator can also give the guest a token with `POST /v1/_users/{subject}/tokens`. A guest has no login of its own in the admitting tenant.
- **In the built-in Web UI** a person with at least one membership gets a tenant list in the top bar (`GET /v1/_me/tenants`); picking one loads the UI there, as the guest, with no second sign-in, and picking their own goes back. It is `POST /v1/_me/tenant` `{"tenant_id": "<id>"}` (their own tenant, or an empty id, goes home), for a Web UI session only; `403 guest_entry_refused` is the one answer for a tenant that is unknown or did not admit the person, and for a gate its policy does not take.
  - The choice is a cookie of that browser, bound to the session. The home session, the membership and the gate policy are checked on every request, so ending any of them stops the guest at once. Such a request is `403 guest_access_ended` and is never served from the home tenant instead; the page says so and offers the way back.
  - All tabs share the choice. A tab still showing another tenant is refused (`409 tenant_switched`) and asks for a reload.
  - The account itself (password, passkeys, linked sign-ins, approving a device) is managed at home: `403 home_tenant_required` elsewhere. An app's authorize request without `tenant=` signs in the home user whichever tenant the browser is in.
- **Expiry.** The membership stops at `expires_at` on every replica, with no sweep needed. `max_ttl` is counted from the admission: with no `expires_at` the membership gets the cap, and a later one is `400 expires_at_beyond_max_ttl`. Changing `max_ttl` affects new admissions and changes only.
- **How it ends.** By the delete, the expiry, a disable or delete of the guest's own user, or a disable, delete or erasure of the home user. Tokens and app sign-ins stop at once; live runs are cancelled (`owner removed: guest membership ended`). Runs of an expired guest are cancelled by the hourly lifecycle sweep; new ones are refused from the instant it expires. The user row stays, disabled. To bring the person back, admit them again: the same user returns with the groups you name, and its old tokens do not. Enabling the user with `PATCH /v1/_users/{subject}` is `409 guest_membership_ended`, and re-enabling a home user restores none of its memberships.
- **Taking a tenant out of `sources` suspends its guests:** their tokens are refused while it is missing and work again when it is back. End a membership to make it final.
- **Audit.** `guest_admitted`, `guest_changed`, `guest_removed` and `guest_expired` in the admitting tenant's stream, with the actor and `guest_home_tenant`, `guest_home_subject`, `guest_note`, `guest_expires_at`. The first two are refused when they cannot be recorded. `guest_entered` is one token issued to a guest's app sign-in (a code exchanged, a refresh), with the app and the home gate, or one entry from the Web UI (`auth_reason: web_ui`, no app); it is written to the admitting tenant's stream and to the home tenant's, and `guest_tenant` names the tenant entered. It never carries a token.
- **A snapshot does not carry memberships.** After a restore a guest's user is an ordinary row with no membership, no expiry and no token. Delete the row (`DELETE /v1/_users/{subject}`), then admit the person again.
