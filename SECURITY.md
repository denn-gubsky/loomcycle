# Security policy

## Supported versions

Security fixes land on `main` and ship in the next release of the **latest minor line** only. Older lines get no backports: upgrade to the latest release.

| Version | Supported |
| ------- | --------- |
| 1.193.x (latest minor) | Yes |
| Anything older | No |

The table moves with each minor release; the [releases page](https://github.com/denn-gubsky/loomcycle/releases) is authoritative. The same rule covers the adapters and packages published from this repo (`@loomcycle/client`, the `loomcycle` Python package, the `@loomcycle/*` npm packages, the Docker images): the latest published version is the supported one.

## Reporting a vulnerability

**Do not open a public issue, discussion or pull request for a vulnerability.**

Report it privately through GitHub Security Advisories: the **Report a vulnerability** button on the repository's Security tab, or directly at

<https://github.com/denn-gubsky/loomcycle/security/advisories/new>

The report and the discussion stay private between you and the maintainers until a fix is published.

If the **Report a vulnerability** button is not available, contact the maintainer privately through the email address on their GitHub profile. Never through a public issue.

Please include:

- the affected version (`loomcycle --version`) or commit, and how it was installed (Homebrew, Docker, binary, source);
- the relevant configuration: auth mode (open, shared token, per-principal tokens), enabled tools, volumes, storage backend. Redact every secret;
- the surface involved: HTTP/SSE, gRPC, MCP, Web UI, an adapter, a tool, a provider driver;
- steps to reproduce, ideally a minimal config plus the requests or prompt that trigger it;
- the impact as you see it: what an attacker controls, and what they gain.

## What to expect

These are targets, not guarantees:

- **Acknowledgement** within 3 business days.
- **Triage** (confirmed or not, severity, affected versions) within 10 business days.
- **Fix:** critical and high severity in the next patch release, as soon as a fix is verified; medium within about 30 days; low in a regular release.

We keep you informed while we work on it, credit you in the advisory unless you ask us not to, and publish a GitHub Security Advisory (with a CVE where one applies) when the fixed release is out.

## Coordinated disclosure

Please give us the time to ship a fix before you disclose publicly. We will agree a disclosure date with you; the default is the release of the fix, and at most 90 days after the report. If a vulnerability is already public or being exploited, tell us and we will move faster.

## Scope and threat model

In scope: the `loomcycle` binary and its Web UI (embedded or loaded at runtime), the wire surfaces (HTTP/SSE, gRPC, the MCP server), the adapters and packages in this repo (the chat bridges included), the deployment files under `deploy/` and `cloud-deployment/`, and the Docker images and release artifacts built from it.

This model describes v1.193.0 (2026-12-25). The 2026-11-04 re-assessment (RFC FZ) was mostly shipped by v1.142.0 (2026-11-06): the store-backed audit trail, each SQLite scope's documents in a file of their own, bounded table extraction and the extraction limit, fact provenance for runs and `sync`, the required `issued_token` ceiling on an external gate, the response headers, `cidr_only`, the redactor bound, the helper wrapper, the SQL result byte cap, and signed releases with SBOMs and provenance. v1.141.0 brought SQLite defensive mode and the Memory SQL name guard, and v1.140.0 the member-plane confinement (RFC FY). The bridge changes ship in the bridge packages' own 0.4.0 releases.

### Who is trusted

- **The operator** (the config files, the environment, the host) is trusted completely. The operator's static lists (allowed hosts, tools, scopes, gates) are the floor no caller and no model can widen.
- **A caller** is whoever holds a bearer or a session. It is trusted with exactly the `(tenant, subject, scopes)` its credential resolves to; the wire `tenant_id` / `user_id` never decide. The shared `LOOMCYCLE_AUTH_TOKEN`, an admin-scoped minted token and open mode are the operator.
- **A model is never trusted.** Nothing a model writes becomes an authorization decision, an allowlist entry or a capability; a run holds only what its agent's grants and its caller's rules allow, whatever token started it.
- **Content is never trusted**: files, web pages, tool results, MCP responses, peer documents and chat messages are data that may carry prompt injection.

### What is in scope, what is not

A way around one of these documented boundaries — a tenant reaching another tenant's data, a member reaching another member's user scope without a browse grant, a run exercising operator authority, a model widening an operator's allowlist, a workspace command on the container engine escaping its workspace, a database writer without the key editing the audit chain unnoticed — is in scope. So is anything that leaks a secret, a credential or a bearer token.

Out of scope: vulnerabilities in model providers, third-party MCP servers or other upstream services (report those to their owners), findings that need an operator to have disabled a documented protection, and the residuals these pages list as not defended.

The [security highlights](README.md#security-highlights) in the README summarize the default-deny model.

The rest of the threat model is one page per area in [`docs/security/`](docs/security/). Describe a change on the page it belongs to, not here.

### The model by area

| Page | What it covers |
|---|---|
| <a id="documented-properties-of-a-posture"></a>[Documented properties of a posture](docs/security/posture.md) | What each deployment posture does and does not protect. |
| <a id="sign-in-gates-and-sessions"></a>[Sign-in gates and sessions](docs/security/sign-in.md) | How people sign in, and what ends a session. |
| <a id="access-control"></a><a id="tenant-members"></a>[Access control and tenant members](docs/security/access-control.md) | Rule lists, and what a member of a tenant may reach. |
| <a id="the-audit-trail"></a><a id="subject-erasure"></a><a id="recoverable-deletes"></a>[Audit trail, erasure and deletes](docs/security/audit-and-erasure.md) | What is recorded, what an erasure removes, and what can be restored. |
| <a id="credentials-the-crypto-tool-and-kms"></a>[Credentials, the Crypto tool and KMS](docs/security/credentials.md) | How stored secrets are kept and used. |
| <a id="documents-and-the-knowledge-base"></a>[Documents and the knowledge base](docs/security/documents.md) | Untrusted files, provenance and document access. |
| <a id="workspace-workers"></a><a id="workspace-programs-calling-loomcycle"></a><a id="transcription-speech-and-helper-programs"></a>[Workspaces and helper programs](docs/security/workspaces.md) | Workers, workspace programs, transcription and speech helpers, generated media. |
| <a id="fluidui-surfaces"></a>[FluidUI surfaces](docs/security/fluidui.md) | Surfaces, shared surfaces, custom components, and what is not defended. |
| <a id="the-chat-bridges"></a><a id="the-loomcyclecloud-deployment"></a><a id="the-web-ui-bundle-and-response-headers"></a>[Chat bridges, the hosted service and the Web UI](docs/security/bridges-and-web.md) | The bridges, loomcycle.cloud, the UI bundle and response headers. |
| <a id="supply-chain-and-releases"></a>[Supply chain and releases](docs/security/supply-chain.md) | How releases are built, signed and checked. |
