# scripts/

## `js-packages.sh` — npm tasks across every JavaScript package

The repo has several independent JavaScript packages (`web/`, `packages/*`,
`adapters/ts`, `cloud-deployment/landing`). `scripts/js-packages.sh` runs one
npm task in each of them and prints a summary table:

```sh
scripts/js-packages.sh install               # npm ci everywhere (do this first)
scripts/js-packages.sh typecheck --keep-going
scripts/js-packages.sh test -p packages/bridge
scripts/js-packages.sh audit --keep-going    # npm audit --omit=dev --audit-level=high
scripts/js-packages.sh list                  # which packages are covered
```

The same commands are available as `make js-install`, `make js-build`,
`make js-test`, `make js-typecheck` and `make js-audit`; pass options through
`JS_ARGS`, e.g. `make js-test JS_ARGS="--keep-going -p web"`. `lint` and
`outdated` are available from the script. Run `scripts/js-packages.sh --help`
for every option.

- A package that does not define the script (`build`, `test`, `typecheck`,
  `lint`) is reported as `skip`, not a failure.
- Without `--keep-going` the run stops at the first failing package; with it,
  every package runs and the exit status is non-zero if any failed.
- `web/` compiles `packages/{library,explorer,memory-view,def-fields,universe}` from
  source, so those need `install` before `web/` can be checked on its own.
- `build` on `web/` writes into `internal/webui/dist/` without clearing old
  assets; to build the binary's embedded UI, keep using `make build-ui`.

### Adding a package

There is no list to edit. The package set is derived from the tracked
lockfiles (`git ls-files '*package-lock.json'`), so a new package is covered as
soon as its `package-lock.json` is committed. Every run warns about a tracked
`package.json` with no tracked lockfile, since that package would otherwise be
left out silently. To leave a package out on purpose, add its path to
`EXCLUDE` in the script, with the reason.

### Why not an npm workspace

Each package keeps its own lockfile on purpose. A package that depends on a
sibling (`@loomcycle/client`, `@loomcycle/bridge-core`, ...) consumes it by its
published npm version, never its source. A workspace would symlink the
siblings together, so local runs and CI would test a dependency graph that npm
users never install.

## `ci/modules.sh` and `ci/in-modules.sh` — every in-tree Go module

Go commands run from the repository root see only the root module: `go list
./...`, `go test ./...` and `go vet ./...` stop at a directory holding its own
`go.mod`. RFC FE moves some packages into nested modules, so every Go tool here
visits each module instead.

The in-tree modules are the root module plus every module the root `go.mod`
replaces with a directory inside the tree (`replace <path> => ./<dir>`). They
are read from the root `go.mod` (`scripts/ci/gomodules`), so there is no list
to keep: the directive that puts a module into the binary is the one that
makes the tooling visit it. A module the root does not replace is not one of
them; `internal/archtest` lists such modules in `standaloneModules` (none
today).

```sh
scripts/ci/modules.sh                      # one directory per line, root (".") first
scripts/ci/modules.sh -group PKG...        # "DIR PKG..." per module owning an import path
scripts/ci/in-modules.sh go vet ./...      # run in every module
scripts/ci/in-modules.sh go test -race -- PKG...   # each module with its own packages
```

`in-modules.sh` runs every module even when one fails, and exits non-zero if
any did. A nested module's packages are run from that module's directory,
where its own `go.mod` and `go.sum` apply. `make test`, `make test-pg`,
`make vet`, `make tidy-all`, CI's Go checks (tidy, verify, vet, build) and its
test steps go through it; `gofmt -l .` walks files, so it already covers every module.

`internal/archtest` reads the import graph of every in-tree module and fails
on a `go.mod` anywhere in the tree that is neither the root's, an in-tree
module's, nor listed in its `standaloneModules`, so a module cannot be added
without being wired or declared. Each nested module is also listed in one
layer (`modules` in `internal/archtest/layers.go`), and its packages must sit
in that layer or below.

## `ci/select-packages.sh` and `ci/affected` — which Go tests a pull request runs

A pull request runs only the Go tests that can see its change. The nightly
run on `main` runs everything, so a test the selection misses still fails
there.

```sh
scripts/ci/select-packages.sh ./...                 # what CI would run (all, outside a PR)
scripts/ci/select-packages.sh ./... "./internal/api/http/"   # less what a pattern names
GITHUB_EVENT_NAME=pull_request scripts/ci/select-packages.sh ./...
go run ./scripts/ci/affected -base "$(git merge-base origin/main HEAD)" -explain  # your commits, with reasons
go run ./scripts/ci/affected -base "$(git merge-base origin/main HEAD)" -direct    # the part that runs under -race
```

`affected` selects a package with tests when a changed file is in the package
itself, in a package its test binary imports (test-only imports included), or
under a path its tests open with a relative literal such as
`"../../adapters/ts/src/types.ts"` or `filepath.Join("..", "..", "bundles")`.
Those paths are read from the test files, so there is no list to keep up to
date. A change confined to `_test.go` files selects only its own package.
Any in-tree module's `go.mod` or `go.sum`, `.github/workflows/ci.yml` and the
selector itself (with `scripts/ci/gomodules`) select every package.

`-direct` (and `CI_SELECT_DIRECT=1` for `select-packages.sh`) keeps only the
packages the change is in and those whose tests read a changed path, leaving
out importers and the repository walkers. The race shards run `-race` on
that part and the rest of the selection without it; the nightly run tests
every package under `-race`.

The graph spans every in-tree module, each listed from its own directory; a
change to a nested module selects its own tests and the root packages that
import it. The `WITHIN` and `EXCLUDE` patterns are matched as `go list`
matches them, but over every module's packages, so `./...` names a nested
module's packages too. Outside a pull request, `select-packages.sh` prints
everything the patterns name (`affected -all`). Run its output with
`in-modules.sh`, as CI does.

The blind spot is a test that builds a path to another directory at run time
from something other than literals: write such paths as literals, or accept
that a pull request will not catch that test failing and `main` will.

## `ci/census-tests.sh` — census and drift tests on every pull request

The *Census and drift* CI job runs these whatever a pull request changed,
without `-race`: every Go test whose name contains `Census`, `Drift`, `Twin`,
`Parity`, `Every`, `Complete` or `Listed`, and the TypeScript and Python
adapter tests that open a file outside their adapter. Name a test that checks
"every X has a Y" with one of those words and it runs on every pull request.

```sh
scripts/ci/census-tests.sh go       # ~2 min locally
scripts/ci/census-tests.sh ts       # after npm ci in adapters/ts
scripts/ci/census-tests.sh python   # after pip install -e ".[dev]" in adapters/python
```

## `ci/split-tests.sh` — one package's tests across several runners

`internal/api/http` and `internal/tools/builtin` each hold ~2,100 tests that
run one after another, so each sets the race job's length on its own. CI runs
each in parts on separate runners (`api/http` in thirds, `builtin` in halves),
and `cmd/loomcycle`, whose tests are fewer and slower, in thirds:

```sh
scripts/ci/split-tests.sh ./internal/api/http/ 1/2 -race   # prints a -run regexp
```

The package may be an import path (what `select-packages.sh` prints), listed
from the directory of the module that owns it, or a relative path.

The names come from `go test -list` with the run's own build flags, sorted and
dealt round-robin, so every test lands in exactly one half and a new test needs
no list. To split another package, add its parts to the `go-race` matrix in
`.github/workflows/ci.yml` and its path to the `rest` shard's `without`.

## `ci/test-procs.sh` — one package's tests in several processes at once

The tests of a package run one after another and mostly wait, so one process
leaves most of a machine idle. This builds the package's test binary once and
deals its tests among several processes. CI uses it for every shard that splits
a package; use it locally for the big ones:

```sh
scripts/ci/test-procs.sh 6 ./internal/tools/builtin 1/1          # all of it, 6 processes
scripts/ci/test-procs.sh 3 ./internal/api/http 1/3 -race         # a third of it, 3 processes
```

`TEST_RUN='TestA|TestB'` keeps only the tests whose name matches.

## `ci/with-pg-servers.sh` — a Postgres server for each of those processes

Starts N throwaway Postgres servers (pgvector, data in memory), runs a command
and removes them. Process P of `test-procs.sh` gets the address of server P in
the variables you name. It needs Docker. CI's Postgres jobs use it:

```sh
scripts/ci/with-pg-servers.sh 4 LOOMCYCLE_TEST_PG_DSN \
  scripts/ci/test-procs.sh 4 ./internal/store/postgres 1/1       # the store contract
scripts/ci/with-pg-servers.sh 4 LOOMCYCLE_TEST_PG_DSN,LOOMCYCLE_TEST_SQLMEM_PG_DSN \
  scripts/ci/test-procs.sh 4 ./internal/sqlmem 1/1 -race         # SQL Memory
```

The script's header says what each variable turns on.

## `ci/changes.sh` — which CI jobs a pull request needs

The `changes` job runs this first and every other job is skipped when its part
of the tree is untouched: `web` for the Web UI and the packages it compiles
from source, `ts` and `python` for the adapters, `bridges` for the bridge
packages and their image, `landing` for the cloud landing server and the
site it serves, `proto` for the proto and its generated stubs,
`runtime` for the code-js runtime suites, and three heavy suites a pull
request runs only for a change in their own area: `kb` (the SQL Memory and
knowledge-base Postgres tier), `workspace` (the container engine job) and
`render` (the LibreOffice job). `go` is true when
`scripts/ci/affected` finds any Go test that can see the change, which
includes non-Go files that Go tests read (the TS adapter, the proto, `web/`).
A docs-only pull request runs nothing but this job. The nightly run sets every
key; a failed nightly run opens or updates a `nightly-ci` issue
(`.github/workflows/nightly-report.yml`).

```sh
GITHUB_EVENT_NAME=pull_request CI_DIFF_BASE=abc123^ CI_DIFF_HEAD=abc123 scripts/ci/changes.sh
```

## `release/third-party-licenses.sh` — the license bundle in release archives

Every release archive carries `THIRD_PARTY_LICENSES`: the module and version of
every third-party Go module linked into the binary, their license and notice
files, then the name, version and license of every npm package bundled into the
embedded Web UI. It writes into `bin/release/` (gitignored): `release.yml` runs
it in its `release-inputs` job, which has no publish credentials, and
`.goreleaser.yaml` runs it as a `before` hook in a local build. The CI `go` job runs its Go half on every Go change.

```sh
make build-ui                                                     # the Web UI half reads its npm installs
scripts/release/third-party-licenses.sh bin/release/THIRD_PARTY_LICENSES
scripts/release/third-party-licenses.sh --go-only /tmp/THIRD_PARTY_LICENSES
```

The Go half runs `go-licenses save` (pinned in the script; dependabot does not
see it) for each platform the release builds and fails when a dependency's
license cannot be classified: such a dependency needs a decision before it
ships, and CI says so on its pull request. `go-licenses report` is not used
because it looks up every license's URL online; `save` reads only the module
cache. The Web UI half runs the Vite build once more into a scratch directory
with Vite's `build.license` notice turned on, so `internal/webui/dist` stays
exactly what the binary embeds.

## `testaudit` — what a package's tests are worth

Run by hand when consolidating or speeding up Go tests, never in CI: it builds
and runs the package's tests once per mutant.

```sh
go run ./scripts/testaudit clones internal/resolve
go run ./scripts/testaudit audit -sample 200 internal/resolve
go run ./scripts/testaudit compare -before "$(git merge-base origin/main HEAD)" internal/resolve
```

- `clones` lists groups of tests that are near copies, with file and line:
  candidates for the rows of one table. `-min` (0.7) is how alike they must be.
- `audit` lists each test with its time, slowest first, and how many mutants it
  catches; the tests that catch none; and the mutants no test catches.
- `compare` tries the same mutants against the tests of another tree and
  against the current ones, uncommitted edits included, and exits non-zero if
  any mutant was caught before and is not now. `-before` is a checkout or a git
  ref (checked out in a temporary worktree, removed at the end and on Ctrl-C).
  It refuses when the package's product code differs between the two.

A mutant is a copy of one product file with one small change: a condition that
always or never holds, a shifted comparison, a call or assignment switched off. It is given to `go test`
as an overlay, so the tree is not written to. A mutant that hangs or panics
counts as caught, by the tests that do so in a process of their own. Tests that
fail, skip or are flaky on unchanged code are named and left out. Nested modules
work the same way as the root one.

`-sample N` limits the covered mutants tried (`compare` tries all by default),
`-run REGEX` the tests, `-parallel N` (4) the builds and runs at once.

The mutants model few kinds of mistake (the package comment lists what is
missing). So a test that catches none is not proven useless, and two tests with
equal coverage may assert different things: read a test before deleting it.

## `webui-bundle` — releasing a Web UI bundle

The Web UI can ship without a new binary (RFC FE). A server keeps the UI it was
built with and serves a newer **bundle** when the operator points it at one; if
the bundle is missing, fails verification or does not fit the server, it
serves its built-in UI and `/healthz` reports why (`ui_bundle`).

A bundle is the built SPA plus a `manifest.json` that lists every file with
its SHA-256 and declares the range of server UI API levels it works with
(`api_level_min`, `api_level_max`). A server serves it only when its own level
(`ui_api_level` in `/healthz`, `webui.APILevel` in the code) is inside that
range. The tool defaults the range to this tree's `webui.APILevel`; `-api-min`
and `-api-max` widen it, and a range that leaves this tree's level out is
refused.

### Cutting a release

```sh
git tag -a webui-v1.2.3 -m "Web UI 1.2.3"
git push origin webui-v1.2.3
```

`.github/workflows/publish-webui.yml` checks that the tagged commit is on
`main`, runs `make webui-bundle VERSION=1.2.3`, and then waits: the job that
creates the release runs in the protected `release` environment, so the owner
approves it on the run's page (**Review deployments**). The environment's allowed
deployment tags must include `webui-v*`. Once approved, the job checks that the
archive's manifest names the tag's version, computes the digest itself and
creates the GitHub release `webui-v1.2.3` (not marked as the latest release)
with two assets:

- `loomcycle-webui-1.2.3.tar.gz` — the bundle. Its top level is the bundle
  itself (`manifest.json`, `index.html`, `assets/`, ...), with no leading
  directory.
- `loomcycle-webui-1.2.3.tar.gz.sha256` — `<hex>  <archive name>`, for
  `shasum -a 256 -c`.

The release notes give the digest, the API level range and the settings below.
A version is 1-64 characters of letters, digits and `. _ -`. An existing
release is never overwritten: to fix a published bundle, cut a new version.
Running the workflow by hand (workflow_dispatch, with a version) is a dry run
that uploads the bundle as an artifact and creates no release.

To build one locally exactly as the workflow does:

```sh
make webui-bundle VERSION=0.0.0-test   # writes bin/webui/ (WEBUI_OUT=... to change)
```

The archive is deterministic: entries in sorted order after `manifest.json`,
regular files and directories only, a fixed mtime, owner and mode, and an
empty gzip header, so the same build gives byte-identical archives with the
same Go toolchain. Before writing anything the tool unpacks its own archive and
loads it with the server's loader (`webui.LoadDir`), so it never writes a bundle
a server would refuse. A symlink in the build output is refused.

### Pointing a server at a bundle

Either let the server fetch it (it verifies the digest before use):

```sh
LOOMCYCLE_WEBUI_BUNDLE_URL=https://github.com/denn-gubsky/loomcycle/releases/download/webui-v1.2.3/loomcycle-webui-1.2.3.tar.gz
LOOMCYCLE_WEBUI_BUNDLE_SHA256=<the digest from the release notes>
```

or unpack the archive into a directory only the operator can write and set
`LOOMCYCLE_WEBUI_DIR` to it. Both are read at startup; restart the server to
change the UI. See `docs/CONFIGURATION.md` for the full rules.
