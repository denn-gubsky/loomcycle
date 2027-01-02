# Workspace workers (`workspace:`)

[All configuration pages](../CONFIGURATION.md)

A workspace worker (RFC GW) holds an agent's workspaces, directories in which it runs commands and works on files, out of the runtime's process. It attaches to the same `worker_endpoint` as conversion workers, on a service of its own. Agents use it through the `Workspace` tool ([TOOLS.md](../TOOLS.md)), with a per-agent `workspace:` grant. A workspace belongs to the run that opened it and is removed when that run ends; a sweeper every 60 seconds removes what runs that ended without the release left (a runtime killed mid-run, a deleted run tree), and marks `lost` the workspaces of a worker no replica has seen for `lost_after_s` (at least 180 seconds: an attached worker's workspaces are marked as seen every 60). The `host` engine is **not a sandbox**: a command runs as the worker's OS user, with no isolation. [WORKERS.md](../WORKERS.md#workspace-workers) has the short guide.

```yaml
worker_endpoint:
  listen: 127.0.0.1:7788
workspace:
  mode: remote             # off (default) | local | remote | local+remote
  # local:                 # mode local / local+remote only
  #   tenant: ""           # the one tenant the local worker serves; unset = worked out at boot
  #   root: ""             # default <LOOMCYCLE_DATA_DIR>/workspaces
  max_per_run: 4           # workspaces one run holds at once
  max_per_tenant: 0        # a tenant's workspaces across its runs; 0 = unlimited
  exec:
    default_timeout_s: 120 # a command that names no timeout
    max_timeout_s: 900     # the longest a command may ask for
  lost_after_s: 300        # a worker away this long has its workspaces marked lost
  disk_quota_mb: 2048      # what one workspace may hold on its worker's disk; 1 to 16777216 (16 TiB)
  copy:
    max_files: 2000        # the files a folder copy may move
    max_bytes: 1073741824  # the bytes a folder copy may move (1 GiB)
  checkout:
    max_documents: 500     # the documents one File op=checkout writes; 1 to 100000
    max_bytes: 268435456   # the bytes one checkout writes (256 MiB); 1 byte to 16 TiB
  convert:
    memory_limit_mb: 1024  # the local worker's conversion child; 64 to 1048576
  kernel:
    interrupt_grace_seconds: 5 # a cell interrupted at its timeout, then its interpreter killed; 1 to 300
  checkpoint:
    max_per_workspace: 8   # the checkpoints one workspace may hold; 1 to 100
  push:                    # RFC GW §6.2: what a git workspace's push may do (P11)
    ref_prefixes: [refs/heads/] # where a workspace's own branch may be named; add refs/tags/ to allow pushing new tags
    max_bytes: 67108864    # one push's body (64 MiB); 1 byte to 1 GiB
    adopt_existing: false  # may a workspace be opened on a branch that already exists on the forge
  git:                     # RFC GW P11: a worker's mirror of each repository
    mirror_max_mb: 4096    # one mirror's cap; a fetch that would pass it is refused; 1 to 1048576
    mirror_idle_s: 3600    # a mirror no workspace pins is removed this long after its last use (the local worker; a remote one reads LOOMCYCLE_WORKSPACE_MIRROR_IDLE_S); 1 to 2592000
  personal_workers: false  # RFC GW §4.5: let a user's own machine attach as a worker of that user's runs; local deployments only
  template:
    max_mb: 1024           # one template's archive, in MiB; 1 to 65536
    max_per_tenant: 20     # the templates a tenant holds, user and tenant ones together; 1 to 1000
    max_per_user: 5        # one user's user templates (runs and MCP sessions of the subject together); 1 to max_per_tenant
  egress:                  # RFC GW §6.3: the routes a workspace reaches the network through
    routes:
      pypi: { url: "https://pypi.org/" }   # GET and HEAD, no credential
      crm:
        url: "https://api.crm.example/v2/"
        methods: [GET, POST]               # default GET, HEAD
        credential: "$cred:crm_token"      # a stored credential; never a literal
        auth: bearer                       # bearer (default) | basic | header (with header: <Name>)
    tenant_routes: false   # may a tenant operator write routes of its own (EgressRouteDef)
    # tenant_hosts: [api.crm.example]      # the hosts a tenant's route may name; unset = any public host
    limits:
      rate_per_minute: 600 # requests a minute, per workspace and route
      max_bytes: 4294967296 # request and response body bytes, per workspace and route (4 GiB)
  mcp:                     # the `workspace` tool of loomcycle's MCP server (RFC GW D35)
    enabled: false         # off unless set
    ops: [read, write]     # what a session may do: read, write, exec (exec only when listed)
    idle_release_s: 3600   # released after this long without an op; 1 to 2592000
    max_lifetime_s: 86400  # released this long after it opened; 1 to 2592000
    egress: []             # operator routes a session's workspace may use; empty = none
  expose:                  # RFC GW §5.3: a workspace's server shown to its user as a page
    enabled: false         # off unless set; an agent also needs workspace.expose: true
    max_per_workspace: 2   # ports one workspace may expose at once; 1 to 16
    max_connections: 32    # requests open at once to one workspace's pages, per replica; 1 to 1024
    idle_timeout_s: 900    # a page no request used for this long closes; 1 to 86400
    requests_per_second: 20  # requests started per workspace, per replica (burst twice that); 1 to 10000
    bytes_per_second: 8388608 # answer bytes per workspace, per replica (a socket's, both ways); 1 to 1073741824
    max_message_bytes: 16777216 # one WebSocket message through a page, each way; 1 to 67108864
    socket_lifetime_s: 14400  # a page's WebSocket closes this long after it opened; 1 to 86400
```

**Pages from a workspace** (RFC GW §5.3, P9). With `workspace.expose.enabled`, an agent whose `workspace` grant holds `expose: true` may publish a port its server listens on (`Workspace op=expose`). The page is served at `/v1/workspaces/exposures/<id>/…` to the workspace's own user alone: the bearer in the `Authorization` header (no cookie, no token in the address) of a principal whose tenant and subject are the workspace's. Every other caller, an admin, the legacy token and open mode included, gets the answer an unknown id gets. Every answer carries `Content-Security-Policy: sandbox allow-scripts allow-forms; connect-src 'self'` and `X-Content-Type-Options: nosniff`; `Set-Cookie` is dropped, `Authorization` and `Cookie` never reach the application, and a redirect is rewritten under the prefix. WebSocket is not served yet. Turning the switch off closes every page at its next request. A page's WebSocket authenticates by the bearer as the subprotocol `bearer.<token>` (never a cookie; not read in strict sign-in mode), or by a one-time ticket from `POST /v1/workspaces/exposure-tickets/<id>` presented as `ticket.<t>` (every mode; needs `LOOMCYCLE_SECRET_KEY`), and closes after `idle_timeout_s` without a message, after `socket_lifetime_s`, and within 15 seconds of an `unexpose` or a release.

**Updates from a workspace's servers** (RFC GW P9, `Workspace op=await`). Nothing to configure: each server a workspace starts finds `LOOMCYCLE_UPDATE_URL` in its environment, an address it posts an update to, which the run reads with `await`. It is set by the worker for the workspace's servers only, never read from the runtime's environment. On a container worker it is reachable only inside the session, with a random path and a `Host` check; on a host worker it is a loopback address with a random path, a check and not a boundary. At most 64 pending updates of 64 KiB each per workspace.

**The application link** (RFC HL §2–§5, `workspace.link`). Lets an agent whose `workspace` grant holds `link: true` declare channels on a workspace it opens, the messaging between it and the programs it runs there; see the workspaces guide, "Talking to the programs: workspace channels". Listening to them, and being woken by them, also needs `channel_listen.enabled` ([§9q](channel-listening.md#9q-channel-listening-channel_listen)).

```yaml
workspace:
  link:
    enabled: true        # default false: a declaration is refused (link_off)
    max_channels: 8      # channels one workspace may declare, _runtime not counted; default 8, 1 to 32
    max_hold_s: 86400    # a parked interactive run is kept this long while its application runs; default 86400, 0 turns the hold off, at most 2592000
```

`max_hold_s` is counted from the first park after the operator's last turn: while a server the workspace started with `start` is still running and the workspace declares a `from: app` channel that wakes, the run does not end at its idle timeout until the hold runs out. Only an operator's message starts a new window; a turn a channel's wake started parks again on the same one. A run resumed after a restart or a snapshot restore also starts a new window. In a workspace that declares channels, each command, server and kernel the worker starts finds `LOOMCYCLE_LINK_URL` in its environment, the address its application publishes, reads and acks the workspace's channels at (`publish/<channel>`, `read/<channel>?wait_s=&limit=`, `ack/<channel>`, `channels`). It is set by the worker for a linked workspace's processes only, never read from the runtime's environment. The same processes find `loomlink` first on their `PATH`, the four calls as a command (`loomlink publish <channel> '<json>'`, `loomlink read <channel> --wait 30 --ack`, `loomlink ack <channel> <cursor>`, `loomlink channels`). On a host worker the address is a loopback address with a random path and a `Host` check, a check and not a boundary, and the worker writes `loomlink` into its root. On a container worker the address is a relay inside the session (`python3`), on the session's own loopback, with a random path and a `Host` check; the session image carries `loomlink` at `/opt/loomcycle/bin` (`Dockerfile.workspace`), and a container worker whose image lacks it opens no workspace with channels. In a workspace that declares a `from: app` channel named `update`, a post to `LOOMCYCLE_UPDATE_URL` is published on it (with that channel's checks) instead of being queued for `await`; on a container worker a refused post is answered `429`. A post the runtime does not take (the workspace is parked, or the runtime is unreachable or fails for a moment) is queued for `await` as before, and normally not also published (at-least-once: if the runtime's answer is lost after it published the post, the post is also queued). A workspace opened with `channels` is placed only on a worker that reports the link (`no_worker` when none is attached), and `op=channels` on a workspace whose worker lacks it is refused `no_link`.

**Git pushes** (RFC GW §6.2, P11). A git workspace's push moves only that workspace's own branch: never the forge's default branch, never a deletion, never another branch, and never with a push option (a forge that advertises `push-options`, as Gitea and Forgejo do, takes the push with none). A push the core refuses answers `push_refused` with the core's reason. The core reads the push's ref updates before anything reaches the forge, so a refused push sends nothing. `ref_prefixes` bounds what an own branch may be named (a prefix under `refs/heads/` ending in `/`). Listing `refs/tags/` also lets a push create a new tag; an existing tag is never moved. A forced update of the own branch is accepted, because the core cannot tell one from a fast-forward; protect branches at the forge to forbid rewrites. `max_bytes` bounds one push, which the worker holds whole in memory. With `adopt_existing` off (the default), a workspace cannot be opened on a branch that already exists on the forge, so an agent cannot rewrite someone else's branch. [WORKSPACES.md](../WORKSPACES.md) "Git workspaces" is the guide.

**Git mirrors** (RFC GW P11). A worker keeps one bare mirror per (tenant, repository), beside its workspaces, which every git workspace of that repository on that worker reads. `mirror_max_mb` caps one mirror: a fetch (an open, `git_fetch` or `git_pull`) that would take it past the cap is refused `mirror_too_large` and leaves it as it was. A mirror no workspace pins is removed `mirror_idle_s` after its last use; on a remote worker the setting is `LOOMCYCLE_WORKSPACE_MIRROR_IDLE_S` in the worker's environment ([WORKERS.md](../WORKERS.md)).

**Egress routes** (RFC GW P4). A workspace has no network of its own; it reaches only the routes its agent's `workspace.egress` names, each an upstream URL and optionally a credential the core adds on the way out. A route name is a lowercase letter then up to 62 lowercase letters, digits or `-`. Its `url` is `https`, with no user, query, fragment, percent-encoding, backslash or `.`/`..` segment, written in canonical form (lowercase host, no `:443`, no doubled slash) and ending in `/`. `methods` come from `GET HEAD POST PUT PATCH DELETE OPTIONS`, each once. `credential` is a `"$cred:<name>"` reference, resolved for the run; `auth` needs one, and `header` names the header with `auth: header` (not a hop-by-hop header, `Host`, `Cookie`, `Forwarded`, `X-Forwarded-*`, `Proxy-*` or `Content-Length`). The credential must carry `allowed_urls` covering the route's URL; credentials live in the store, so that is checked when the route is used, not at load. `tenant_hosts` lists bare host names and needs `tenant_routes: true`. The embedded `workspace` preset (`LOOMCYCLE_PRESETS=…,workspace`) declares `pypi`, `pypi-files` and `npm`, read-only and without a credential, and turns nothing else on. An agent naming a route that is no operator route while `tenant_routes` is off is warned about at startup.

**Routes for workspaces opened over the MCP server** (RFC GW D35, P4). `workspace.mcp.egress` lists the operator routes such a workspace may use. Empty (the default), it has none. Each name must be in `workspace.egress.routes`, once, or the load fails. A tenant's routes are not offered there, because a session has no run. `open` may name a subset of the list, never a route off it. The list is applied again at each request. A route's credential resolves for the session's tenant and subject (user scope, then tenant scope), never from an agent scope.

**Tenant routes: `EgressRouteDef`** (RFC GW P4). With `tenant_routes: true` a tenant operator writes routes of its own tenant with the `EgressRouteDef` family: `POST /v1/_egressroutedef`, the gRPC `EgressRouteDef` RPC, the MCP tool `egressroutedef`, `egressRouteDef()` in `@loomcycle/client` and `egress_route_def()` in the Python client. Ops `create` (`name`, `url`, `methods`, `credential`, `auth`, `header`, the same fields and checks as a yaml route), `get`, `list` and `delete`; flat like `VolumeDef`, no versions, and a name the tenant holds is replaced by `delete` then `create`. `get` and `list` mark a route with a method other than `GET`, `HEAD` or `OPTIONS` `writes: true`. It needs `substrate:tenant` (a member token and every agent are refused: it is not an in-run tool, so no model can write its own way out) and access-control action `author`/`retire`/`read` on `def:egressroute/<name>`. `create` is refused while `tenant_routes` is off, for a URL with a port other than 443 (`tenant_hosts` names hosts, not ports; an explicit `:443` is stored without it), for a host not on `tenant_hosts` when that list is set, for the name of an operator route, and for a credential that is not the tenant's own credential of that name restricted (`allowed_urls`) to URLs covering the route's URL; that check reads the credential's metadata, never its value, and the proxy checks the credential the run resolves again at use. Snapshots do not carry tenant routes yet.

Policy and tuning, so yaml only; unknown keys are refused. `remote` needs `worker_endpoint.listen` and opens the endpoint whatever `conversion.mode` is, so the "nothing listens" warning for an unused endpoint is not given then. An agent granted `workspace:` while `workspace.mode` is off is warned about at startup: every `Workspace` call would be refused.

`disk_quota_mb` is sent to the worker when a workspace is opened, and the worker keeps it with the workspace (a workspace opened by an older runtime has the default). The worker counts a workspace's bytes by walking it the first time it is written in a session, bounded in time (past the bound the count is an estimate, and its refusals say so), and keeps the count as files are written. A write that would pass the quota (a `Workspace` `write` counts its content's size, an `edit` what it adds) is refused with `workspace_over_quota` before a byte is written. What a command writes is measured while it runs, about once a second, and the commands, cells and servers of a workspace found over its quota are stopped with `workspace_over_quota` (not every process: see "What this does not stop" in [WORKSPACES.md](../WORKSPACES.md#the-disk-quota)); after every command the worker measures the workspace again, and one found over its quota is marked full, so further writes (the `Workspace` tool's `write` and `edit`, and the `File` tool's files, folder commits and copies and `mkdir`) and the next command are refused with `workspace_over_quota`, while reading, listing and removing still work; the mark clears when a measurement finds the workspace under its quota again. A hard limit is the file system's to give: put the worker's root on one of its own (see [WORKSPACES.md](../WORKSPACES.md#the-disk-quota)). `copy.max_files` and `copy.max_bytes` bound one folder copy (1 to 1000000 files, 1 byte to 16 TiB); a copy over either is refused before anything is written, naming the bound. `checkout.max_documents` and `checkout.max_bytes` bound one `File op=checkout` of Documents into a workspace (RFC GW P7): what passes either is not written and is listed in the answer's `left_out`, naming the bound. `checkpoint.max_per_workspace` bounds the checkpoints of one workspace (RFC GW P6; `Workspace op=checkpoint`); a checkpoint also counts its full size against its workspace's `disk_quota_mb`, beside the workspace's files, whatever mechanism the worker records it with. `template.max_mb` and `template.max_per_tenant` bound workspace templates (RFC GW P6; `Workspace op=save_template`): one archive, kept under `<LOOMCYCLE_DATA_DIR>/workspace-templates/`, and how many a tenant holds; `template.max_per_user` bounds one user's user templates, so one member cannot fill the tenant's bound (default 5, or `max_per_tenant` when that is lower). `personal_workers` (RFC GW §4.5, D29) lets a user's own machine attach as a worker that serves only that user's runs; it is for a local deployment only, so a configuration that sets it is refused unless `workspace.mode` is `remote` or `local+remote` and `worker_endpoint.listen` is a loopback address (127.0.0.1, ::1 or localhost, D32). The personal worker itself and its token arrive in later P13 changes; until then the switch only holds the deployment to that rule.

`local` starts one workspace worker as the runtime's own child (`loomcycle worker --role workspace`), on a Unix socket in a private 0700 directory, with a random token made at each boot that the runtime accepts on that socket only (never on `worker_endpoint`). It needs no endpoint and no minted token. It serves one tenant, `workspace.local.tenant`; unset, the tenant a run on this install carries when its request names none: the empty tenant in open mode (no legacy token, no config principals; only the local worker ever serves the empty tenant, a network worker never does), `default` under the legacy `LOOMCYCLE_AUTH_TOKEN`, and the config principals' tenant when they share one. Tokens minted into the store are not seen at boot, so write it when runs carry a minted token's tenant. It keeps its workspaces in `workspace.local.root` (default `<LOOMCYCLE_DATA_DIR>/workspaces`), so the next start reconciles what a crash left. The child is restarted with backoff, exits when the runtime does, and takes `LOOMCYCLE_WORKSPACE_CAPACITY`, `LOOMCYCLE_WORKSPACE_IDLE_STREAMS`, `LOOMCYCLE_WORKSPACE_COMMANDS`, `LOOMCYCLE_WORKSPACE_HOST_EGRESS` and `LOOMCYCLE_WORKSPACE_TOOLCHAINS` from the runtime's environment when they are set, and no other variable of it; its conversion child (RFC GW D34) gets `workspace.convert.memory_limit_mb` and this runtime's own conversion helper settings, so a workspace's file converts with the helpers an inbox file does. **It runs every command as the runtime's own user**: a command sees only `PATH`, but can read the runtime's data directory, its config and secrets files and (on Linux, through `/proc`) its environment with the provider keys. The boot log warns of it once. `local+remote` runs the local worker and opens `worker_endpoint` for workers of their own. A `local:` block with a mode that starts no local worker is refused. [WORKSPACES.md](../WORKSPACES.md) is the guide.

A workspace worker does not use the conversion worker's shared secret. It presents an operator token whose only scope is `workers:attach` (mint one with `OperatorTokenDef`); the runtime refuses the legacy `LOOMCYCLE_AUTH_TOKEN`, any `substrate:admin` token, a token with other scopes and a person's sign-in credential. A token bound to a tenant serves that tenant only; a token an admin minted with `worker_shared: true` serves every tenant, and must run an isolating engine: a shared worker on the `host` engine is refused at attach (PermissionDenied: "a shared worker must use an isolating engine; the host engine can serve one tenant only"), and the worker exits, since on the host engine every tenant's commands would reach every other tenant's workspaces on its disk. A worker is known by what its token grants and the name it gives itself (`tenant:<tenant>/<name>`, or `shared/<name>`), so a worker restarted on a rotated token keeps its workspaces, and a second worker of the same grant and name is refused while the first is attached. The runtime decides the token again every 60 seconds while the worker stays attached: a token that no longer verifies, or that now serves other tenants, detaches its worker, and an op it is running fails with `worker_revoked`. A token the runtime cannot verify (unknown, revoked, or a store it could not read) is never final: the worker retries with backoff and is served only once the token verifies again. A token that verifies but may not attach a worker is refused for good, and the worker exits.

The workspace worker reads these variables, beside `LOOMCYCLE_WORKER_DISPATCHER`, `LOOMCYCLE_WORKER_TOKEN` (here the `workers:attach` token) and the `LOOMCYCLE_WORKER_TLS_*` and `LOOMCYCLE_WORKER_INSECURE` settings above:

| Variable | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_WORKSPACE_ROOT` | — (required) | The directory the worker makes its workspaces in, one directory per workspace, named by its id. Made with mode 0700 when missing. |
| `LOOMCYCLE_WORKSPACE_ENGINE` | `host` | How commands run. `host`: as the worker's own user, with no isolation, so only on a trusted machine. `container`: in a container per workspace with no network, a read-only root, no capabilities and the workspace at `/workspace` (RFC GW P3); a shared worker must use it. [WORKERS.md](../WORKERS.md#the-container-engine) has what it confines. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE` | — | The session image; required with the `container` engine. The published one is `denngubsky/loomcycle-workspace:<version>` (each minor release after v1.165.0; [WORKERS.md](../WORKERS.md#the-workspace-session-image) lists what it carries). |
| `LOOMCYCLE_WORKSPACE_CONTAINER_RUNTIME` | the daemon's | The OCI runtime of a session (`runc`, `runsc`, a Kata runtime). |
| `LOOMCYCLE_WORKSPACE_CONTAINER_CLI` | `docker` | The container command (`docker` or `podman`). |
| `LOOMCYCLE_WORKSPACE_CONTAINER_MEMORY_MB` | 2048 | A session's memory, 64–1048576 MiB, with no swap beyond it. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_CPUS` | 2 | A session's CPUs, 0.01–1024. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_PIDS` | 512 | A session's processes, at least 16. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_TMP_MB` | 256 | A session's `/tmp`, a tmpfs counted in its memory. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_HOST_ROOT` | the root | `LOOMCYCLE_WORKSPACE_ROOT` as the container daemon sees it, for a worker that runs in a container itself. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_DIR` | unset | A short absolute directory for the worker's per-workspace egress sockets; set, each session gets a network of its own whose only other member is a gateway answering as `egress` (RFC GW P4). Unset, sessions have no network. Linux daemons only. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_HOST_DIR` | the directory | The egress directory as the container daemon sees it. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_IMAGE` | the session image | The egress gateway's image (needs `python3`). |
| `LOOMCYCLE_WORKSPACE_CAPACITY` | 8 | The workspaces in use this worker holds at most, 1–10000; a parked durable workspace takes no place. An open past it is refused, and the runtime places the workspace on another worker. Once the workspaces held, parked ones counted, reach it, a new one also needs free disk for its quota and the quotas of those in use. It holds at most 10000, parked ones counted. |
| `LOOMCYCLE_WORKSPACE_IDLE_STREAMS` | 16 | The idle op streams the worker keeps open for the runtime, 1–32. The runtime asks for more when it runs low. |
| `LOOMCYCLE_WORKSPACE_CONVERT_MEMORY_LIMIT_MB` | 1024 | The memory limit (GOMEMLIMIT, MiB, 64–1048576) of the conversion child the worker starts to convert its workspaces' files (RFC GW D34). The runtime's local worker gets `workspace.convert.memory_limit_mb`. The child is this binary run as a conversion worker, with the `LOOMCYCLE_WORKER_*_COMMAND` helper settings and `LOOMCYCLE_HELPER_WRAPPER` of the worker's environment (the local worker gets the runtime's own helper settings); [WORKERS.md](../WORKERS.md) has what it converts. |
| `LOOMCYCLE_WORKSPACE_HOST_EGRESS` | unset | `1` gives each workspace of a host-engine worker a loopback port through which its commands reach the egress routes the workspace holds (RFC GW P4): `LOOMCYCLE_EGRESS=http://127.0.0.1:<port>/<secret>/`, with pip and npm pointed at it, as a container session's are at `http://egress/`. The port answers only a request whose `Host` is its own `127.0.0.1:<port>` and whose path starts with the secret, a random value made each time the port opens and given to the workspace's commands only in their environment; anything else gets a bare 403. That keeps out a web page reaching the port through DNS rebinding and other users' processes. **It is not a boundary:** the host engine's commands have the host's own network anyway, and every process of the worker's own user can read a command's environment, the other workspaces on that worker included, and so send requests as the workspace, through its routes, including one that sends a credential. Turn it on only on a machine where the agents are trusted. Ignored by a container worker. A local worker (`workspace.mode: local`) takes it from the runtime's environment. |
| `LOOMCYCLE_WORKSPACE_TOOLCHAINS` | `python,node` | Comma-separated toolchains the worker probes for and, when found, reports to the core, so a workspace asking for them is placed on it (RFC HH). Each entry is a catalog name (`python`, `node`, `go`, `c`, `cpp`, `cmake`, `make`, `rust`, `java`, `dotnet`, `ruby`, `php`) or `name=binary[\|binary…]`, e.g. `python,node,go,cpp,cmake`. Names and binaries are `a-z 0-9 . + _ -` starting with a letter, at most 32 entries; a malformed entry stops the worker at start. A declared toolchain the probe does not find is not reported, and the worker logs a warning naming it. A local worker (`workspace.mode: local`) takes it from the runtime's environment. [WORKSPACES.md](../WORKSPACES.md#toolchains) is the guide. |
| `LOOMCYCLE_WORKSPACE_COMMANDS` | — (any) | Comma-separated program names a workspace command may start with, e.g. `python3,node,npm`. Set, a command must be one simple command whose first word is listed: shell control characters (`; & \| < > $ ( )`, backquote, newline) are refused, so `python3 x; rm -rf ~` does not run `rm`. It names programs, not what they do: a listed interpreter runs any code it is given. **Not a sandbox** — the host engine runs every command as the worker's user with no isolation; this only narrows which programs are started. |

The docker filter (`loomcycle worker --role docker-filter --id <the workspace worker's --id>`, RFC HJ) holds the Docker daemon's socket for a workspace worker on the `container` engine, whose `DOCKER_HOST` then points at it. It reads `LOOMCYCLE_WORKSPACE_ROOT` and the `LOOMCYCLE_WORKSPACE_CONTAINER_*` variables above with the worker's own values, and its bind roots (the root or `_HOST_ROOT`, and the egress directory) must be mounted into it read-only at the same path. It speaks plain HTTP with no authentication: give it a network only it and the worker share. Its own variables:

| Variable | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_DOCKER_FILTER_LISTEN` | `:2375` | Where the filter listens: `host:port`, or `unix:///path` for a socket made 0600. |
| `LOOMCYCLE_DOCKER_FILTER_DAEMON_SOCKET` | `/var/run/docker.sock` | The daemon's socket, which only the filter holds. |
| `LOOMCYCLE_DOCKER_FILTER_SESSION_USER` | `65532:65532` | The uid:gid the worker runs its sessions as (its own; the default is the `loomcycle-ws-worker` image's user). A create naming another user is refused. |

`/metrics` adds `loomcycle_workspace_workers`, `loomcycle_workspace_ops_total{op,outcome}` (outcome `ok`, `cancelled` or an error class such as `worker_lost`), `loomcycle_workspace_worker_deaths_total` and `loomcycle_workspace_streams_refused_total{stream,reason}`. The last counts worker streams refused at a bound: an idle `op` stream past those the worker declared and the core asked for, plus 8 (`over_limit`); an `egress` request past the worker's bound of 16 for each workspace it may hold, within 64 and 512 (`over_limit`); an `attach` past 20 at once, then one a second, per worker token (`paced`); more than 256 `attach`, `op`, `egress` and `link` streams of one worker token that sent no first frame (`pending`), each for at most 10 seconds (`no_first_frame`, ended with `DeadlineExceeded`). A stream refused at a bound ends with `ResourceExhausted`, and a worker retries it after its backoff. A rising count is a misbehaving worker, or a leaked worker token.

## A local worker on a shared install (`workspace.local_shared`)

A local worker (`workspace.mode: local` or `local+remote`) runs every principal's commands as the runtime's own user, so on an install where more than one principal can sign in it hands each of them the runtime's keys, config and store. Config load refuses it there, naming the reason, and the boot checks again after opening the store:

- a sign-in gate is configured (any number of users sign in through it), or
- there is more than one credential: the legacy `LOOMCYCLE_AUTH_TOKEN`, each config principal whose token is set, and the live operator tokens in the store, which only the boot can count.

`workspace.local_shared: true` accepts it: every principal then shares the runtime user's reach, and `loomcycle doctor` says so and names the reason. `local_shared` with a mode that starts no local worker is refused. On a shared install run commands on `container`-engine workers instead (`mode: remote`). A token mint at run time that would make a second principal is refused too, on every mint path (`409 workspace_local_shared` on `POST /v1/_users/{subject}/tokens`), with the same reason.

```yaml
workspace:
  mode: local
  local_shared: true       # accept a local worker where more than one principal can sign in
```

## Pages a client keeps and frames (RFC HI)

Two `workspace.expose` keys bound what a page's agent and its user's client may ask for:

```yaml
workspace:
  expose:
    max_idle_timeout_s: 900  # the longest idle timeout an agent may ask for one page; default idle_timeout_s; idle_timeout_s to 86400
    max_lease_s: 28800       # the longest lease a client may take on a page; 0 turns leases off; 0 to 86400
```

- **`max_idle_timeout_s`.** An agent may give one page its own idle timeout, `Workspace op=expose {idle_timeout_s}`, from 60 seconds up to this bound; outside it, `expose` is refused `invalid_argument` naming the bound. It defaults to `idle_timeout_s`, so nothing changes until the operator raises it, and a value below `idle_timeout_s` or above 86400 is refused at load.
- **`max_lease_s`.** The user's client may lease a page, `POST /v1/workspaces/exposure-leases/<id>` `{ttl_s}` (and `DELETE` to end it), for at most this many seconds per renewal. While the lease is live the page does not close idle and the parked interactive run that owns it does not end at `LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT`, so a lease can hold a run past that timeout by up to `max_lease_s` per renewal. Unset means 28800 (8 hours); an explicit `0` turns leases off (every lease is `403 leases_off`); above 86400 is refused at load.
- **Frames.** `POST /v1/workspaces/exposure-frames/<id>` mints a path, `/v1/workspaces/exposures/<id>/~f/<cap>/`, that serves the page in an `<iframe>` with no header: the one exception to the route's "no token in the address" rule. It needs `LOOMCYCLE_SECRET_KEY`. The capability is valid for 10 minutes on its own, then only while a lease is live, never past its mint plus `max_lease_s`; with leases off, a frame lasts 10 minutes. Answers on a frame path carry `Access-Control-Allow-Origin: *` (never `Allow-Credentials`) and the route answers CORS preflights there itself; the header form sends no CORS header. Every answer of the route carries `Referrer-Policy: no-referrer`.
- **State.** `GET /v1/workspaces/exposures/<id>` and `GET /v1/workspaces/exposures` tell the page's own user whether a page is open, and why it closed; a closed page's row is kept 24 hours, then purged.

The workspace guide's "Showing a page to the user" has the full behaviour.

## Workspace programs calling loomcycle (`workspace.app`, RFC IO)

A program running in a workspace can call loomcycle as the run that owns the workspace (RFC IO): the Document, Path, Memory (with SQL Memory), File and a few more tools, and model calls, through an address the worker puts in its environment as `LOOMCYCLE_API_URL`. The runtime never reads that variable; the worker sets it for a process only when the owning run's agent holds an app grant and the operator has turned the feature on. The workspaces guide's "A workspace program calls loomcycle" has the calls, the refusals and the client libraries.

```yaml
workspace:
  app:
    enabled: true                         # default false: no workspace gets the app address
    allow_host_engine: false              # also on host-engine workers; single-person installs only (default false)
    allow_shared: false                   # let a grant's shared: true take effect (default false); read at every call
    max_model_tokens_per_binding: 5000000 # the most a grant's model_budget.tokens may be; 0 for the default 5,000,000, at most 1,000,000,000
```

- **`enabled`.** Turning it on takes a restart: the runtime wires the app address only at boot, so a reload that turns it on while it was off at the start changes nothing. Off, no workspace process gets the address; turning it off at a reload applies at each binding's next call (`binding_ended`), and turning it back on does not revive one. `allow_host_engine` and `allow_shared` without it are refused at load. An agent granted `workspace.app` while it is off draws a load warning.
- **`allow_host_engine`.** On the `host` engine every program of the worker's user can read a session's environment and reach its loopback port, so the address there is a bearer any program on the machine can use while the run lives. It is for an install where one person can sign in: config load refuses it beside more than one sign-in principal (the legacy `LOOMCYCLE_AUTH_TOKEN`, config `principals:`), the boot counts the live operator tokens the store holds too, and a token mint that would add a second person is refused while it is on. It takes effect only when it was on at boot and is on in the config in force: a reload can turn it off but not on (a reload that sets it warns that it waits for a restart).
- **`allow_shared`.** A program is refused (`app_surface_shared`) while a FluidUI surface on its workspace is shared with other people (RFC IH), because their gestures would drive a program that acts with the run's authority. An agent's grant may set `shared: true` to accept that; it takes effect only while this switch is on.
- **`max_model_tokens_per_binding`.** A grant's `model_budget.tokens` above it is refused when the agent is loaded or written (`app_budget_above_ceiling`).

**The agent grant, `workspace.app`.** Beside the rest of the agent's `workspace` grant:

```yaml
agents:
  report-builder:
    tools: [Workspace, Document, Path, Memory, File, Decision]
    memory_scopes: [user, tenant]
    sql_scopes: [user]
    workspace:
      ops: [read, write, exec]
      open: true
      app:
        tools:                   # each tool the agent holds, with the exact names a program may call
          Document: [get_document, search, create_document, update_chunk]
          Memory: [get, sql_query, sql_exec]
          Decision: [call]       # Read, Grep, Glob, Calc, Recall and Decision have no ops: call
          Llm: [chat]            # a chat completion on the run's own model; no tool to hold
        scopes: [user]           # each in both memory_scopes and sql_scopes
        rate_per_s: 10           # 0 for the default 20; 1 to 100
        model_budget:            # required when a name calls a model
          tokens: 2000000        # 1 to workspace.app.max_model_tokens_per_binding
          usd: 2.00              # optional; 0 is no cost bound
        shared: false            # needs workspace.app.allow_shared too
```

- **Names.** Exact only: a pattern is refused (`app_op_wildcard`), and so is a name the tables do not hold (`app_op_unknown`), one no program may call (`app_op_forbidden`) and one not offered (`app_tool_unsupported`). Each name is a read, a write that only adds, a name that removes or overwrites (named one by one, with qualified names such as `keep:overwrite`, `import:reimport`, `create_document:path` and `define` for SQL DDL), or a model call (Decision `call`, File `extract:ocr` and `transcribe`, Document `classify`, Memory `add:infer`, `Llm` `chat`). At most 32 tools and 128 names a tool; a tool with no names, or a name listed twice, is refused. The tools guide lists them.
- **Held to the agent.** Each tool must be one the agent holds (`app_tool_not_granted`); each scope must be in both its `memory_scopes` and `sql_scopes` as they resolve (`app_scope_not_granted`); Recall needs `agent`, `user` and `tenant`. A grant naming a model call without `model_budget` is refused (`app_budget_required`).
- **Authority, not content.** Not part of `content_sha256`, not per-run overridable. A sub-agent holds only the tools, names and scopes both it and its parent list, the lower rate and budget, and `shared` only when both set it. An `AgentDef` author may grant only within its own app grant.
- **What a binding spends.** The budget is per binding: one workspace held by one run, from the program's first call to the run's end, the workspace's release or park, or a change of the grant. A new binding starts again. The tenant's and user's token limits (`/v1/_limits`, RFC AW) still apply to every model call a program makes, and the run gets a `limit` event, scope `app_binding`, at 80% of the budget.
