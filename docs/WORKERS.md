# Conversion workers

loomcycle converts files: it extracts a document's text, cuts and renders PDF pages for OCR, turns a recording into a WAV for speech-to-text, encodes synthesized speech, and re-encodes images a vision model must have scaled. These are the jobs whose memory is set by what someone put in a file. One Office document at every extraction cap can take about 700 MiB, and a hostile one is written to take more.

Inside the runtime's own process, a file that exhausts memory takes every run on the replica with it. **Conversion workers** move the conversions out (RFC GO): a worker is the same binary, run as `loomcycle worker`, that receives a file's bytes, converts them and sends the result back. A worker that dies fails that one tool call and nothing else.

## Choosing a mode

`conversion.mode` in the runtime's config:

| Mode | Where conversions run | Use it when |
|---|---|---|
| `inprocess` | in the runtime, the helper programs included | only by your explicit choice: a single-user install, or you accept the risk |
| `local` (the default on every OS) | children of the runtime, started and restarted by it | one host or one container; nothing else to deploy |
| `remote` | workers you run as their own containers | you want hard memory limits, no shared filesystem, and workers on other hosts |
| `local+remote` | both, in one pool | moving from `local` to `remote`, or keeping a floor of local capacity |

`local` is described in [CONFIGURATION.md §9n](configuration/conversion-workers.md#9n-conversion-workers-conversion). This guide is about `remote`.

## What a worker can and cannot reach

A worker is handed bytes and returns bytes. It is never handed a path, a tenant, a run or a credential. It holds no provider key, opens no store and mounts no volume; the runtime keeps every grant check, every fence, the inbox and every model call. So a worker container needs:

- the worker endpoint of each runtime it serves, and nothing else on the network;
- a writable scratch directory (`/scratch` in the image, a tmpfs) for the input and the helper programs' output;
- a memory limit. A file that exceeds it kills the worker, the runtime answers that one call with "this file crashed the converter", and the same file is refused for `quarantine_ttl_s` instead of being sent to the next worker.

## Running remote workers

1. Pick a token: `openssl rand -hex 32`. Put it in the runtime's environment as `LOOMCYCLE_WORKER_TOKEN` (with the runtime's other secrets) and give the workers the same value. The runtime refuses to start a network endpoint with no token or one under 32 characters. A worker with a wrong token stops. After 20 wrong tokens in 15 minutes from one address, new workers from that address are told to try again for up to 15 minutes, the right token included; workers already attached keep working. So when you change the token, stop the workers that hold the old one first.
2. Turn the endpoint on in the runtime's config:

   ```yaml
   conversion:
     mode: remote
   worker_endpoint:
     listen: 0.0.0.0:7788   # never the API port; reachable from the workers only
     tls:
       cert_file: /config/worker-endpoint.crt
       key_file: /config/worker-endpoint.key
   ```

   See [Encryption](#encryption) for the choice between TLS and a private network. A config written before `worker_endpoint` existed sets the same keys as `conversion.listen`, `conversion.tls` and `conversion.insecure`; they still work, and a value set in both places must be the same.

3. Start workers from `denngubsky/loomcycle-worker` (or `ghcr.io/denn-gubsky/loomcycle-worker`), the same release as the runtime:

   ```sh
   docker run -d --name lc-worker-1 \
     --memory 1g --read-only --tmpfs /scratch:size=1g,mode=0700,uid=65532,gid=65532 \
     --cap-drop ALL --security-opt no-new-privileges \
     -e LOOMCYCLE_WORKER_DISPATCHER=loomcycle:7788 \
     -e LOOMCYCLE_WORKER_TOKEN \
     -e LOOMCYCLE_WORKER_TLS_CA=/certs/ca.crt -v ./certs:/certs:ro \
     denngubsky/loomcycle-worker:<release>
   ```

[`deploy/workers/docker-compose.yaml`](../deploy/workers/docker-compose.yaml) is a complete example: the runtime and two workers, the workers on an internal network that reaches the runtime's endpoint and nothing else.

Capacity is the number of workers. A worker runs one job at a time by default (`LOOMCYCLE_WORKER_SLOTS`), so a worker that dies takes exactly the job that killed it. Start more workers for more capacity; a new one takes work the moment it attaches. The runtime never dials a worker and needs no list of them.

## Several runtime replicas

A worker attaches to every runtime it is given and holds an idle stream to each, but runs only its own slots' worth of jobs in all: a runtime whose job arrives while the worker is full is told so, and its job waits for the next free worker. Give the worker either a list or one name:

- `LOOMCYCLE_WORKER_DISPATCHER=core-a:7788,core-b:7788`
- `LOOMCYCLE_WORKER_DISPATCHER=dns:///loomcycle-workers.internal:7788` — every address the name resolves to is one runtime, looked up again every 30 seconds. This is the shape of a Kubernetes headless service in front of the runtime replicas.

Each runtime replica keeps its own quarantine: a file that killed a worker is refused by the replica that sent it, and could kill one more worker through another replica.

## Helper programs

The worker image ships ffmpeg, poppler, Typst (with the Noto Sans, Noto Sans Mono and Noto Serif fonts, and Inter, Carlito and Liberation Sans and Serif for a house style that names them — Carlito and Liberation have the letter widths of Calibri, Arial and Times New Roman) and merman (`merman-cli`, which draws Mermaid diagrams without a browser), and sets these commands:

| Variable | Default in the image | The runtime setting it stands for |
|---|---|---|
| `LOOMCYCLE_WORKER_MEDIA_COMMAND` | `ffmpeg -nostdin -i {in} -ac 1 -ar 16000 -f wav {out}` | `transcription.stt.media.command` |
| `LOOMCYCLE_WORKER_RASTERIZE_COMMAND` | `pdftoppm -r 150 -png {in} {out_prefix}` | `transcription.ocr.rasterize.command` |
| `LOOMCYCLE_WORKER_ENCODE_COMMAND` | `ffmpeg -nostdin -i {in} -c:a libopus -b:a 32k {out}` | `speech.encode.command` |
| `LOOMCYCLE_WORKER_WRITE_COMMAND` | `typst compile --root {dir} {in} {out}` | none: a Document rendered as a PDF (`File op=render format: pdf`) |
| `LOOMCYCLE_WORKER_MERMAID_COMMAND` | unset: `merman-cli render -q -s 2 -o {out} {in}` | none: a Mermaid diagram drawn as a picture in a rendered file |

A worker reads its commands from its own environment, never from the runtime: a job says what to convert, not what to run. The runtime's own setting still decides whether a conversion is wanted at all (an OCR pass renders pages only when `transcription.ocr.rasterize` is set, a recording is converted only when `transcription.stt.media` is), so set both. A worker offers a helper's jobs only when the program resolves on its `PATH`; when no attached worker has it, the call is refused as if the setting were unset. In `local` mode the runtime hands its own commands to its children, so there is one place to set them.

The PDF typesetter is the exception to "set both": a PDF render has no runtime setting, and a worker takes PDF renders whenever `typst` is on its `PATH` (or `LOOMCYCLE_WORKER_WRITE_COMMAND` names another program). It is handed `{in}`, the Typst source the runtime wrote (`main.typ`, which reads its pictures from `images/` beside it and imports nothing), `{out}`, the PDF to write, and `{dir}`, the job's folder. The runtime checks what comes back: a PDF that opens, of at most 2000 pages and 64 MiB. A worker built before PDF rendering never receives a PDF job. In `local` mode, and in process, the runtime runs `typst` from its own `PATH`; where it is missing, a PDF render answers that the server cannot write PDF.

Diagrams work the same way. A worker draws them whenever `merman-cli` is on its `PATH`, with `merman-cli render -q -s 2 -o {out} {in}`: a PNG at twice the diagram's size, which every format shows at half its pixel size so it stays sharp. `LOOMCYCLE_WORKER_MERMAID_COMMAND` replaces that command with your own: `{in}` is the diagram's source and `{out}` the PNG to write. The runtime checks what comes back: a PNG that decodes whole, at most 8 MiB and 4096 px a side. A diagram that does not draw, or whose picture fails the check, stays code in the file and the render goes on; with no worker carrying a renderer, every diagram stays code. One render draws at most 200 diagrams, each within 10 seconds and all within 2 minutes; after two diagrams run out of time the rest stay code. In `local` mode, and in process, the runtime runs `merman-cli` from its own `PATH`.

The helpers run as they do in the runtime: no shell, a scrubbed environment, a timeout, in the worker's scratch directory. `LOOMCYCLE_HELPER_WRAPPER` confines them further, as it does in the runtime.

## Encryption

Everything a worker converts crosses the worker endpoint, and so does the token. The runtime refuses a `listen` address off its own loopback unless one of these is set:

- **`worker_endpoint.tls`**: the endpoint's certificate and key. Workers set `LOOMCYCLE_WORKER_TLS_CA` to the CA that signed it (or `system`). Add `client_ca_file` to make every worker also present a client certificate (`LOOMCYCLE_WORKER_TLS_CERT`, `LOOMCYCLE_WORKER_TLS_KEY`), so a leaked token alone does not attach. For `dns:///` targets the certificate is checked against the name, so issue it for the service name. The link is **TLS 1.3 only**, with the post-quantum hybrid key exchange (X25519MLKEM768), so traffic recorded today cannot be opened with a quantum computer later. A proxy that ends TLS between a worker and the endpoint must therefore speak TLS 1.3.
- **`worker_endpoint.insecure: true`**: plain gRPC. Use it only where no one else can read the traffic: a Docker network marked `internal`, a Kubernetes namespace with a NetworkPolicy, a WireGuard or Tailscale link. Workers then need `LOOMCYCLE_WORKER_INSECURE=1`, because a worker on its own refuses to send its token in the clear to another host.

In both cases, never publish the endpoint's port.

## Watching the pool

`/metrics` reports `loomcycle_conversion_workers`, `_slots`, `_idle_slots`, `_inflight`, `_waiting`, `_quarantined_files`, `loomcycle_conversion_jobs_total{kind,outcome}`, `loomcycle_conversion_worker_deaths_total`, `loomcycle_conversion_worker_respawns_total` and `loomcycle_conversion_streams_refused_total{stream,reason}`. A rising `outcome="crashed"` count is files killing workers; `outcome="busy"` is callers turned away after `queue_wait_s` with every worker occupied; `outcome="no_worker"` is calls made while no worker was attached. A rising `loomcycle_conversion_streams_refused_total` is a worker opening more streams than its slots plus 8 (`reason="over_limit"`), more than 256 streams waiting for their first frame (`reason="pending"`), a stream that sent none within 10 seconds (`reason="no_first_frame"`), an attach past a burst of 20 and then one a second (`reason="paced"`), or an attach with 128 workers already attached (`reason="over_workers"`): a misbehaving worker, or a leaked worker token. A remote pool of more than 20 workers that starts at once fills at one worker a second past the first 20; the runtime's own `local` children are not paced.

## Workspace workers

The same endpoint serves a second kind of worker (RFC GW): one that holds workspaces, directories where an agent runs commands and works on files, away from the runtime. Agents use them through the `Workspace` tool ([TOOLS.md](TOOLS.md)); a workspace belongs to the run that opened it and is removed from the worker's disk when that run ends. Set `LOOMCYCLE_WORKSPACE_COMMANDS` on the worker to limit which programs a command may start with. [WORKSPACES.md](WORKSPACES.md) is the guide: what a workspace is and is not, the agent grant, the tool, limits and troubleshooting.

On a single trusted machine, `workspace: {mode: local}` has the runtime start one workspace worker as its own child instead, on a private Unix socket with a per-boot token, serving one tenant (`workspace.local.tenant`; unset, the tenant a run of this install carries when it names none, the empty tenant in open mode); no endpoint and no minted token are needed. It runs commands as the runtime's own user, so a command can read the runtime's data, secrets files and environment. Where more than one principal can sign in (a sign-in gate, or more than one credential, stored operator tokens included) it is refused, at boot and at the token mint that would make the second principal, unless `workspace.local_shared: true` accepts that every principal shares that reach. For one person who wants commands, a worker on the `container` engine behind the Docker filter is the safer way: [`examples/profiles/personal/docker-compose.workspace.yaml`](../examples/profiles/personal/docker-compose.workspace.yaml) runs the runtime with one. A `host`-engine worker bound to one tenant isolates nothing between that tenant's members either. See [WORKSPACES.md](WORKSPACES.md#local-mode).

Turn it on in the runtime's yaml with `workspace: {mode: remote}` and a `worker_endpoint` (see [CONFIGURATION.md](configuration/workspace-workers.md#workspace-workers-workspace)). Mint the worker a token whose only scope is `workers:attach`, bound to the tenant it serves. A worker that serves every tenant is minted by an admin with `worker_shared: true`, and it must run an isolating engine: a shared worker on the `host` engine is refused at attach and exits, because there one tenant's commands could reach every other tenant's workspaces on its disk. A shared worker therefore runs the `container` engine (below). Then run, on the worker's machine:

```sh
LOOMCYCLE_WORKER_DISPATCHER=runtime.internal:7788 \
LOOMCYCLE_WORKER_TOKEN=<the workers:attach token> \
LOOMCYCLE_WORKSPACE_ROOT=/var/lib/loomcycle/workspaces \
loomcycle worker --role workspace
```

The worker reports the toolchains `LOOMCYCLE_WORKSPACE_TOOLCHAINS` names (`python,node` by default) that it finds on its `PATH` ([WORKSPACES.md](WORKSPACES.md#toolchains)). A token that may not attach a worker (an admin token, the runtime's legacy secret, a token with other scopes) is refused, and the worker exits saying why. A token the runtime cannot verify, such as an unknown or revoked one, or one checked while the store is down, is refused for now: the worker logs it and retries with backoff, and is served only once the token verifies. The conversion workers' `LOOMCYCLE_WORKER_TOKEN` is not an operator token and never verifies. The runtime checks the token again every minute and detaches a worker whose token no longer holds.

A worker is known by its token's grant and its own name (`--id`, by default the host name): `tenant:<tenant>/<name>` or `shared/<name>`. The name must stay the same across restarts, so that the worker keeps its workspaces; a worker that came back under another name would have the runtime remove every workspace on its disk as unknown. Two workers on one host each need an `--id` of their own.

**A workspace's way out.** A workspace reaches the network only through named egress routes (RFC GW §6.3), and only through the runtime: the worker carries each request a session sends to `http://egress/<route>/<path>` to the runtime on an `Egress` stream over its own connection, and the runtime decides from the workspace's record which routes it holds, builds the upstream request, adds any credential and streams the answer back. The worker holds no route's URL and never a credential. The runtime accepts such a stream only from the token that attached the worker, for a workspace that is ready on that worker. [WORKSPACES.md](WORKSPACES.md) describes the routes.

**A personal worker** (RFC GW P13) is a user's own machine as a workspace worker: `loomcycle worker --role workspace --personal --root code=~/code`, attached with a token a tenant operator mints for that user (`POST /v1/_users/{subject}/tokens` with `{"purpose": "personal_worker"}`). It serves that user's runs only, and only workspaces opened on one of its roots, which are the user's folders themselves, never copies. The runtime takes one only with `workspace.personal_workers: true` and its worker endpoint on loopback. Its id is `user:<tenant>/<hash of the user>/<name>`. [WORKSPACES.md](WORKSPACES.md#a-personal-workers-roots) is the guide.

**The `host` engine has no isolation.** A command runs as the worker's user and can read anything that user can, the worker's own token included. Run it only on a machine you trust with every agent that may use it; for anything else use the `container` engine. It refuses to start as root (uid 0), with no opt-in, as the `container` engine does.

### The container engine

`LOOMCYCLE_WORKSPACE_ENGINE=container` runs each workspace's commands in a container of its own, its session (RFC GW P3). The worker drives a container daemon through its command line (`docker`, or `podman` with `LOOMCYCLE_WORKSPACE_CONTAINER_CLI=podman`); nothing in a session can reach the worker.

| A session has | Why |
|---|---|
| its workspace mounted at `/workspace`, and nothing else of the worker's disk | it cannot see another workspace; one fixed path keeps a Python environment correct after a fork or a template |
| a read-only root; a private `/tmp` (tmpfs, `LOOMCYCLE_WORKSPACE_CONTAINER_TMP_MB`) | nothing it writes outside `/workspace` survives the session |
| no network (`--network none`) | no address and no name is reachable; a lookup or a connection fails at once. Package routes come with egress (RFC GW P4) |
| every capability dropped, `no-new-privileges`, the worker's own non-root uid | a command cannot gain privileges; files it writes have the worker's owner |
| a memory limit with no swap past it, a CPU and a process limit | one workspace cannot starve the others |
| an environment the engine writes (`HOME=/workspace`, caches under it, `TMPDIR=/tmp`) | nothing of the worker's environment, its token included, reaches a command |

A session is started at a workspace's first command and started again when it is gone; files and anything installed into `/workspace` (a virtual environment, `node_modules`) stay, a running server and `/tmp` do not. A command past its timeout, or one the runtime stopped waiting for, is killed inside the session with everything in its process group; when that cannot be done the session is removed. A process that leaves its group lives until the workspace is released, which removes the session. At start, and when it stops, the worker removes the sessions it left.

The worker refuses to start with this engine as root (its sessions would run as root). Whatever reaches the daemon can start containers, which on most hosts is as good as root on the host, so the worker should not hold the daemon's socket itself: put the Docker filter in front of the daemon and point the worker at it ([below](#the-worker-and-the-docker-socket)). A worker that holds a raw socket still works, and logs a warning at start. The sessions hold no such right either way. At start the worker runs one throwaway session to check the daemon, the runtime and the image, and reports the toolchains `LOOMCYCLE_WORKSPACE_TOOLCHAINS` names (`python,node` by default) that the image has ([WORKSPACES.md](WORKSPACES.md#toolchains)).

**The `loomcycle-ws-worker` image.** `denngubsky/loomcycle-ws-worker:<version>` (and `ghcr.io/denn-gubsky/loomcycle-ws-worker`), published with each minor release from v1.171.0, is the conversion worker image plus the docker client, for a worker that runs in a container itself and drives the host's daemon. It runs as uid 65532 and points `TMPDIR` and `DOCKER_CONFIG` at `/scratch`, so it runs with a read-only root. The same image runs the Docker filter. Two compose services for them, beside the runtime:

```yaml
  workspace-worker:
    image: denngubsky/loomcycle-ws-worker:<version>
    command: [--role, workspace, --id, ws1]      # keep the id across restarts
    env_file: [workspace.worker.env]             # LOOMCYCLE_WORKER_TOKEN: a minted workers:attach token
    environment: &ws-settings
      LOOMCYCLE_WORKER_DISPATCHER: loomcycle:7788
      LOOMCYCLE_WORKER_INSECURE: "1"             # the workers network is internal
      LOOMCYCLE_WORKSPACE_ROOT: /srv/loomcycle/workspaces
      LOOMCYCLE_WORKSPACE_ENGINE: container
      LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE: denngubsky/loomcycle-workspace:<version>
      LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_DIR: /srv/loomcycle/wse
      DOCKER_HOST: tcp://docker-filter:2375      # never the socket itself
    volumes:
      - /srv/loomcycle/workspaces:/srv/loomcycle/workspaces   # the same path inside and out
      - /srv/loomcycle/wse:/srv/loomcycle/wse
    tmpfs: ["/scratch:size=1g,mode=0700,uid=65532,gid=65532"]
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    networks: [workers, dockerapi]
    depends_on:
      loomcycle: {condition: service_healthy}
      docker-filter: {condition: service_started}

  docker-filter:                                 # the only holder of the socket (RFC HJ)
    image: denngubsky/loomcycle-ws-worker:<version>
    command: [--role, docker-filter, --id, ws1]  # the workspace worker's own id
    environment: *ws-settings                    # the same settings: the filter enforces them
    group_add: ["<gid of /var/run/docker.sock>"]
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - /srv/loomcycle/workspaces:/srv/loomcycle/workspaces:ro   # read-only, the same path
      - /srv/loomcycle/wse:/srv/loomcycle/wse:ro
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    mem_limit: 256m
    networks: [dockerapi]                        # no other network, no published port

networks:
  dockerapi:
    internal: true                               # the worker and the filter, nothing else
```

- **The same paths inside and out.** The workspace root and the egress directory are mounted at their host paths, so the daemon finds what the worker names and neither `…_CONTAINER_HOST_ROOT` nor `…_EGRESS_HOST_DIR` is needed.
- **The two directories.** Make both before the first start, owned by `65532:65532`, mode 0700. A directory the worker cannot write refuses every `open` with `making the workspace: … permission denied`.
- **The token.** It is minted with the single scope `workers:attach`, with `--worker-shared` for one worker serving every tenant. The conversion workers' `LOOMCYCLE_WORKER_TOKEN` is a different value that never verifies as a workspace worker's token, so keep the two in separate env files.
- **Patch releases.** A patch release does not publish this image. Run the minor's image with a patch runtime: a worker of another build is logged, not refused.

#### The worker and the Docker socket

`loomcycle worker --role docker-filter --id <id>` (RFC HJ) is a Docker Engine API proxy that holds the daemon's socket in place of the workspace worker. The worker reaches the daemon only through it (`DOCKER_HOST=tcp://docker-filter:2375`), and it forwards only the requests the worker's container engine makes, in the shape the engine makes them:

- container create only of the session (or egress gateway) image, as the session user, with every capability dropped, `no-new-privileges`, a read-only root, memory and process limits, no devices, ports or extra mounts, the worker's label and a `loomws-<key>-` name;
- binds only below the workspace root and the egress directory, each resolving to itself: a symlink anywhere in its path is refused, at create and again at start;
- networks only `none` or an internal `loomws-` network the worker made;
- start, exec, kill, logs, inspect and remove only on the worker's own containers, networks and execs.

Everything else is refused: `--privileged`, `-v /:/host`, another user, exec into or inspect of any other container (the runtime's included), volumes, builds, `docker cp`, events. Each refusal is logged as a warning with its reason (never the request body); a working worker causes none. Requests must use the API version the engine pins (`1.44`), so Docker 25 or later.

It takes the workspace worker's `--id` and the same `LOOMCYCLE_WORKSPACE_ROOT` and `LOOMCYCLE_WORKSPACE_CONTAINER_*` settings (in the compose above, through one YAML anchor), and derives what it allows from them, so the two cannot disagree. It needs the workspace root and the egress directory mounted read-only at the same paths as on the host, and refuses to start without them.

| Variable | Default | |
|---|---|---|
| `LOOMCYCLE_DOCKER_FILTER_LISTEN` | `:2375` | Where it listens: `host:port`, or `unix:///path` for a socket made 0600. |
| `LOOMCYCLE_DOCKER_FILTER_DAEMON_SOCKET` | `/var/run/docker.sock` | The daemon's socket. |
| `LOOMCYCLE_DOCKER_FILTER_SESSION_USER` | `65532:65532` | The uid:gid the worker runs sessions as (the `loomcycle-ws-worker` image's user). |

- **Plain HTTP, no authentication.** Whoever reaches the port acts as the worker. Put it on an `internal` network that only the worker and the filter join, with no published port.
- **One filter per worker, each on a network of its own.** A filter serves the one worker whose id it is given; a second worker on the same network could drive the first one's filter and act as that worker.
- **Both from v1.175.0.** The filter refuses what an older worker sends (its start checks carry no label), so run the worker and the filter on the same release.
- **What remains.** A worker that swaps a link into its own workspace directory between the filter's check and the daemon's mount can still win that race; the window is small, and the worker itself refuses a linked bind right before `docker run`. Closing it would take a worker that does not own the parent of what it binds.
- **A shared worker** (`--worker-shared`) carries every tenant's commands, and the filter does not change that a session is the only wall between them: on such a host run sessions under gVisor (`LOOMCYCLE_WORKSPACE_CONTAINER_RUNTIME=runsc`) or Kata.
- **Docker only.** The filter fronts a Docker daemon. With `LOOMCYCLE_WORKSPACE_CONTAINER_CLI=podman`, run a rootless podman owned by a dedicated user instead.

| Variable | Default | |
|---|---|---|
| `LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE` | — (required) | The session image: `denngubsky/loomcycle-workspace:<version>` (or `ghcr.io/denn-gubsky/loomcycle-workspace:<version>`), the workspace session image, published with each minor release after v1.165.0; use the runtime's own version (below). Any image with `/bin/sh` works. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_RUNTIME` | the daemon's | The OCI runtime: `runc`, `runsc` (gVisor), a Kata runtime, or any name the daemon knows. gVisor or Kata put a kernel boundary under each session. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_CLI` | `docker` | The container command. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_MEMORY_MB` | 2048 | A session's memory, 64–1048576 MiB; no swap beyond it. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_CPUS` | 2 | A session's CPUs, 0.01–1024. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_PIDS` | 512 | A session's processes, 16 and up. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_TMP_MB` | 256 | The size of a session's `/tmp`, counted in its memory. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_HOST_ROOT` | the root | `LOOMCYCLE_WORKSPACE_ROOT` as the daemon sees it, when the worker itself runs in a container and drives the host's daemon through its socket. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_DIR` | unset | Gives each session a way out through the worker (RFC GW P4): a short absolute directory where the worker keeps one Unix socket per workspace. Unset, a session has no network. Each session then joins a Docker network of its own (`--internal`, no host address on its bridge) shared only with a gateway container that answers as `egress` and forwards to that workspace's socket; no other name resolves. Needs a Linux daemon: Docker Desktop on macOS cannot connect a container to a host socket. Until the core's egress link lands, every request is answered 503. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_HOST_DIR` | the directory | The egress directory as the daemon sees it, for a worker that runs in a container itself. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_IMAGE` | the session image | The gateway's image; it needs `python3`. |

On the `host` engine:

| Variable | Default | |
|---|---|---|
| `LOOMCYCLE_WORKSPACE_HOST_EGRESS` | unset | `1` gives each workspace of a host-engine worker a loopback port through which its commands reach the egress routes the workspace holds (RFC GW P4): `LOOMCYCLE_EGRESS=http://127.0.0.1:<port>/<secret>/`, with pip and npm pointed at it, as a container session's are at `http://egress/`. The port answers only a request whose `Host` is its own `127.0.0.1:<port>` and whose path starts with the secret, a random value made each time the port opens and given to the workspace's commands only in their environment; anything else gets a bare 403. That keeps out a web page reaching the port through DNS rebinding and other users' processes. **It is not a boundary:** the host engine's commands have the host's own network anyway, and every process of the worker's own user can read a command's environment, the other workspaces on that worker included, and so send requests as the workspace, through its routes, including one that sends a credential. Turn it on only on a machine where the agents are trusted. Ignored by a container worker. A local worker (`workspace.mode: local`) takes it from the runtime's environment. |

**Git mirrors** (RFC GW P11, on either engine). A git workspace is a working tree over a bare mirror the worker keeps per (tenant, repository) under `LOOMCYCLE_WORKSPACE_ROOT/.loomcycle-mirrors`, which a container session sees read-only at `/mirror/objects`. Each workspace pins the commits it names in the mirror; its pins go with it. `LOOMCYCLE_WORKSPACE_MIRROR_IDLE_S` (default 3600, 1 to 2592000) is how long a mirror no workspace pins is kept after its last use; the worker sweeps them. A local worker gets `workspace.git.mirror_idle_s`. A mirror's size cap is the runtime's (`workspace.git.mirror_max_mb`), sent with each fetch.

The disk quota (`workspace.disk_quota_mb`) is kept as on `host`: the worker measures a workspace while a command runs in it and after it, stops the commands, cells and servers of one that is over and ends its session, and refuses further writes and commands until it is under again. A container gives no cheap hard limit on a mounted directory (`--storage-opt size` limits a container's own layer, and only on xfs with project quotas), so a command can still pass the quota by what it writes between two measurements, and an agent that means to fill the disk can (see "What this does not stop" in [WORKSPACES.md](WORKSPACES.md#the-disk-quota)). For a hard limit on all of a worker's workspaces together, put its root on a file system of its own. A workspace's files are still converted by the worker's conversion child (D34), not in the session; the session image carries the same helpers for an agent to run itself.

When a worker attaches it lists the workspaces on its disk, and the runtime tells it which to delete: those released while it was away, those the runtime does not know, and those marked lost whose run has ended. A lost workspace whose run is still going is put back in service. `/metrics` reports `loomcycle_workspace_workers`, `loomcycle_workspace_ops_total{op,outcome}`, `loomcycle_workspace_worker_deaths_total` and `loomcycle_workspace_streams_refused_total{stream,reason}`. A rising `loomcycle_workspace_streams_refused_total` is a worker holding more idle `op` streams than it declared and was asked for, plus 8, or more `egress` requests or `link` calls than its bound (`reason="over_limit"`), attaching more than 20 times at once and then once a second (`reason="paced"`), more than 256 streams of one token waiting for their first frame (`reason="pending"`), or a stream that sent none within 10 seconds (`reason="no_first_frame"`): a misbehaving worker, or a leaked worker token.

### What a workspace worker converts

A file in a workspace is converted on its workspace's worker, never in the runtime (RFC GW D34): `File op=extract` (its text layer and pictures) and the HTML read of `File op=render`. The worker does not parse the file itself. At start it runs one conversion worker as its own child, exactly as the runtime does in conversion `local` mode: this binary run as `loomcycle worker`, on a private Unix socket with a token made at each start, with a memory limit (`LOOMCYCLE_WORKSPACE_CONVERT_MEMORY_LIMIT_MB`, default 1024; the runtime's local workspace worker gets `workspace.convert.memory_limit_mb`), restarted with backoff and ending when the worker does. A file that kills the child fails that one call; the worker and its workspaces go on, and the runtime refuses that file (by its sha256) in that workspace for `conversion.quarantine_ttl_s`. The worker checks the file still hashes to what the runtime checked before it converts it, and never follows a link.

The child reads every format loomcycle reads in pure Go. Helper programs are used when they are on the worker's `PATH`, with the `LOOMCYCLE_WORKER_*_COMMAND` settings above read from the worker's own environment (the local workspace worker gets the runtime's own helper settings): DjVuLibre (`djvutxt`, `djvused`, `ddjvu`) for DjVu, poppler, ffmpeg, Typst and merman-cli for what they do in a conversion worker. The worker reports what its child has as labels when it attaches, and a conversion that needs a helper it lacks is refused with `conversion_helper_missing`, naming the program to install. With a result written into a workspace on the same worker, nothing of the file or the result crosses to the runtime; into the inbox, or a workspace on another worker, only the result does.

OCR and speech-to-text of a workspace's file are split between the worker and the runtime, because they call a model with a provider key and a key never reaches a worker. The worker does the byte work in its child and sends back only what the model reads; the runtime calls the model, under the run's page and minute caps, and records the usage. No op the runtime sends a worker names the provider or the model in its arguments, and no provider key or credential ever reaches a worker. The provenance line of Markdown written into a workspace names the engine, the provider and the model, as a result in the inbox does: a model's name is not a secret.

- **OCR** (`File op=extract` with OCR): the worker cuts the pages that need OCR out of the PDF (in pure Go, no helper) for a model that reads PDFs, or renders each to a PNG for a model that reads images, which needs poppler's `pdftoppm` (`LOOMCYCLE_WORKER_RASTERIZE_COMMAND`). With the Markdown in a workspace on the same worker, the runtime sends back only the OCR text and the worker writes it into the Markdown in place of its pages. OCR of a DjVu book in a workspace is not done yet: its thin pages are reported.
- **Speech-to-text** (`File op=transcribe`): the worker converts the recording with ffmpeg (`LOOMCYCLE_WORKER_MEDIA_COMMAND`) into the WAV the runtime cuts and sends; the runtime holds that WAV in a file of its conversion spool directory for the length of the call, never in memory.

So a workspace worker that should OCR scans and transcribe recordings needs poppler and ffmpeg on its `PATH` (and DjVuLibre to read DjVu at all); the loomcycle-worker image carries them. Without one, the call is refused with `conversion_helper_missing`, naming it.

### The workspace session image

`denngubsky/loomcycle-workspace` (and `ghcr.io/denn-gubsky/loomcycle-workspace`), built from `Dockerfile.workspace`, is the image a workspace's commands run in when the worker runs the `container` engine (`LOOMCYCLE_WORKSPACE_ENGINE=container`, RFC GW P3): one container of it per workspace, with a read-only root, no capabilities, no network and the workspace at `/workspace`. It is not the worker's own image: it holds no loomcycle binary, and the worker's conversions still run in the worker's conversion child above, not in it. It is published at each minor release after v1.165.0, for amd64 and arm64, tagged with the release's version and `latest`; set `LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE` to the tag of the runtime's own version, so a session has what that release's guides promise.

It carries what a general workspace needs without a download (RFC GW §4.4):

- Python 3 with `pip` and `venv`; Node.js with `npm`; `git`.
- poppler-utils, ffmpeg, DjVuLibre and Typst (with Noto Sans, Noto Sans Mono and Noto Serif), for a script that works on documents and media.
- The fixed library set. Python: numpy, pandas, matplotlib (drawing without a display, `MPLBACKEND=Agg`), openpyxl, python-docx, pypdf, Pillow, lxml, PyYAML. Node: express (a web server) and esbuild (a bundler).
- loomcycle's own clients, for a program that calls loomcycle as its run (RFC IO; [WORKSPACES.md](WORKSPACES.md#a-workspace-program-calls-loomcycle)): the TS client `@loomcycle/client` under `/opt/loomcycle/node` (on `NODE_PATH`) and the Python client under `/opt/loomcycle/python` (on `PYTHONPATH`, so it is found before a copy installed with `pip`).

Every package comes from Debian's archive (trixie), so building the image downloads nothing from PyPI or npm. Anything else an agent needs it installs into its workspace (a virtual environment, `node_modules`), never into the image. The image is about 1.3 GB unpacked; an operator who needs less builds a slimmer one and names it in the worker's settings.

Its `browser` target (`scripts/release/ts-workspace-bundle.sh && docker build -f Dockerfile.workspace --target browser .`) is the same image plus Chromium, for `Workspace op=screenshot` ([WORKSPACES.md](WORKSPACES.md#looking-at-a-picture)). A container-engine worker whose session image has `chromium` finds it at its start and reports the `browser` label; only such a worker takes screenshots. It is a second image, so a general workspace stays the size it is.

For Go, C and C++ builds, [`deploy/workspace-images/Dockerfile.dev`](../deploy/workspace-images/Dockerfile.dev) is an example image built `FROM` this one with Go, gcc and g++, make, cmake and pkg-config. It is not published: build it yourself and run a second worker on it that probes for those toolchains ([WORKSPACES.md](WORKSPACES.md#toolchains)).

## Versions

A runtime refuses a worker that speaks another worker protocol (the workspace worker protocol is at version 2 since the egress stream) and logs a warning for a worker of another build. Upgrade the runtime and the workers together; a worker that is refused exits with a message naming both versions.
