# Auth guard — spotting guessing spread over many addresses: `auth.guard` (RFC JB)

[All configuration pages](../CONFIGURATION.md)

One address that sends 20 wrong credentials in 15 minutes is paused for 15 minutes, on every interface. That limit is always on, in every mode below, and so is the one on [failed webhook deliveries](../../internal/help/builtin/input-webhooks.md). Someone with thousands of addresses stays under it on each of them, so the server also looks at all addresses together and raises an alarm.

```yaml
auth:
  guard:
    mode: observe      # the default; `limits` turns the search off
```

| Mode | What it does |
|---|---|
| `limits` | Only the limit on one address. |
| `observe` | Also finds attacks and catches addresses, and records them. **It refuses nothing more than `limits` does.** |

`block` (refuse what was found) and `decoy` are planned. The server does not start with either of them.

## What counts

- **An attack** is at least 100 different wrong credentials from at least 10 addresses within 15 minutes, or at least 1,000 from at least 50 addresses within 24 hours. It is counted per target. Every interface that takes a bearer (HTTP, MCP, gRPC, A2A, the Web UI's token sign-in, the worker endpoints) is one target, `bearer`. Each password gate is one target, `password:<gate>`. Each inbound webhook whose sender presents a bearer is one target, `webhook:<webhook>`. Only its wrong bearers are looked at: a webhook that checks signatures is not searched, because a wrong signature differs with every body, and an accepted delivery is not a sign-in. What an address sends to a webhook while it is paused there is not looked at.
- **An attack ends** 30 minutes after the guessing last held at least 20 different wrong credentials from at least 5 addresses within 30 minutes, so up to an hour after it stops.
- **An address is caught** for 24 hours when it sends 10 different wrong credentials within 15 minutes, or 3 at one target while that target is under attack. IPv6 addresses are taken by /64.
- **An address somebody signed in from** in the last 7 days is never caught.
- **Not counted:** the same credential sent again (a client with one expired token is broken, not attacking), and a wrong token of a minted form (nobody finds one by guessing).

These numbers are first guesses and are fixed in the code. The data `observe` collects is there to correct them.

Behind a reverse proxy, set `auth.trusted_proxies` ([the client address behind a proxy](password-gate.md)). Without it everyone has the proxy's address and no attack from many addresses can be seen.

## Seeing it

All of it is for an admin (`substrate:admin`). An attack crosses tenants, so a tenant operator gets `403`.

In the Web UI every page shows an admin a banner until an alarm is marked as seen. The page **compliance → sign-in attacks** (`/ui/sign-in-attacks`) lists the alarms, the attacks and the caught addresses, releases an address, shows the email settings and sends a test email. The settings are changed in the config file.

| Request | What it does |
|---|---|
| `GET /v1/_authguard` | The mode, the attacks (running first), the caught addresses and the alarms, at most 200 of each. |
| `POST /v1/_authguard/release` | Ends the catch of one address, `{"address": "203.0.113.7"}` or `{"id": "…"}`, and keeps it from being caught for 7 days. |
| `POST /v1/_authguard/email/test` | Sends a test email ([below](#alarms-by-email)). |
| `POST /v1/_authguard/alarms/{id}/seen` | Marks an alarm as seen, for every admin. The first one to do it is recorded. |

An attack shows `would_refuse`, the attempts `block` would have refused without checking them, and `would_refuse_right`, how many of those held the right secret. The second number is people who would have been locked out. During an attack `block` lets through 300 guesses per 15 minutes from all unknown addresses together. Each replica counts that alone, so with several replicas both numbers are estimates.

There are three alarms about sign-in: an attack started, an attack ended, and `caught_source_real_credential`. **The last one means that a right password or hand-set secret came from a caught address. Unless you know that its owner mistyped it a few times first, assume it has leaked and change it.** It is raised once for each password account in a catch. A minted token does not raise it.

One alarm here is not about sign-in: `team_walk_stopped`, a subscribed team's message that was acknowledged without a result after three walks of 24 hours ([Armed subscriptions](teams.md#armed-subscriptions--a-promoted-team-that-runs-itself)). Its `target` names the team and the channel. It is raised in every mode, `limits` too.

**Audit** ([audit trail](audit-trail.md)): `auth_attack_started`, `auth_attack_ended`, `auth_source_caught`, `auth_caught_source_real_credential`, `auth_source_released`. Each is also a warning in the log, except the release.

**Metrics:** `loomcycle_auth_attempts_total{surface,outcome}`, `loomcycle_auth_guard_events_total{event}` and `loomcycle_auth_guard_dropped_total`. No label holds an address.

## Alarms by email

```yaml
auth:
  guard:
    alarm:
      email:
        host: smtp.example.com
        username: loomcycle
        password_env: LOOMCYCLE_SMTP_PASSWORD   # the variable's name, never the password
        from: loomcycle@example.com
        to: [ops@example.com]
```

| Setting | Meaning |
|---|---|
| `host`, `port` | The mail server. The port is 587, or 465 with `tls: implicit`. |
| `tls` | `starttls` (the default) or `implicit`. The server's certificate is checked. `none` works only for a mail server on this machine. |
| `username`, `password_env` | Sign-in to the mail server (`AUTH PLAIN`), both or neither. Name the variable `LOOMCYCLE_…`. |
| `from`, `to` | The sender and 1 to 10 recipients. |

- **One alarm is in one email, and there are at most 6 emails an hour** over all replicas. Alarms above that wait and go out together, attacks first. Two of the six are kept for the start or end of an attack, because anyone with an account can raise the third alarm on purpose; `team_walk_stopped` gets none of the two either. Any replica may send an alarm; only the one that saw an address can name it, and the audit trail has it otherwise. An alarm older than a day is not sent.
- An email holds times, counts, the names of interfaces, gates, webhooks, teams and channels, and at most 10 addresses. Nothing an attacker typed is in it.
- One try takes at most 10 seconds. There are three, over two and a half minutes. After that the alarm shows `email.state: failed` with the reason, and it is not tried again. The same goes, after one try, for a message the mail server took but did not confirm: it may have arrived. No sign-in waits for a mail server.
- `GET /v1/_authguard` shows these settings under `email`, whether the password variable is set (`password_set`), and how the last email went.
- `POST /v1/_authguard/email/test` sends a test email at once and answers with the number of recipients, or with `502` and the reason.
- Metric: `loomcycle_auth_guard_emails_total{result}`, `sent` or `failed`.

With `mode: limits` no attack is found and no address is caught. An attack that was running at the switch still sends its end.

## What is stored

- A wrong credential is stored only as a keyed hash, for 24 hours, at most 20 for one address at one target in 15 minutes and 20,000 for one target. It is often somebody's right password for something else, so the server never logs or stores the credential itself. With no `LOOMCYCLE_SECRET_KEY` and no `LOOMCYCLE_OPERATOR_TOKEN_PEPPER` the hash key is random and lasts as long as the process.
- An address is stored as a hash too, keyed with the same secret when there is one. `GET /v1/_authguard` shows the plain address only while the replica that answers remembers it. The audit record of the catch has it, for at most 100 catches a minute on each replica.
- Ended attacks and alarms are kept for 30 days. Snapshots carry none of this.

Sign-ins do not wait for any of it. What was seen is queued and looked at once a second. When the queue is full or the store fails, the search misses some attempts; the limit on one address still counts them.
