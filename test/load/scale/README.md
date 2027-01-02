# scale: what loomcycle adds under load

Drives one or more replicas with the load RFC JM names and reports the time loomcycle adds to the model's own. The model is the mock provider's streaming one, so a run costs nothing.

Each user has one turn in progress at a time: 80% chat continuations, 10% turns that start three sub-agents, 10% turns that write a document. Each turn goes to any of the replicas, so a chat moves between them, and after 20 turns a user starts a new chat. Beside them it can hold idle interactive chats open, and clients that stop reading their answer.

## Run it

It needs two empty Postgres databases it may fill: the store, and one for SQL Memory (its role needs `CREATEROLE`, see `docs/SQL_MEMORY.md`).

```sh
export LOOMCYCLE_PG_DSN=postgres://…/scale_main
export LOOMCYCLE_SQLMEM_PG_DSN=postgres://…/scale_aux

# A check that takes a minute.
LOOMCYCLE_MOCK_STREAM_TOKENS=60 ./test/load/scale/run.sh -- --runs 50 --duration 30s --idle 20 --stalled 2

# The RFC's first load, on hardware sized for it.
./test/load/scale/run.sh --replicas 2 --max-runs 400 -- --runs 500 --duration 2h --idle 3000 --stalled 25
```

`run.sh` builds this checkout, starts the replicas on ports 18901 and up, runs the harness and stops them. Flags before `--` are its own (`--replicas`, `--port`, `--pool`, `--max-runs`), those after go to the harness. To test replicas that already run, call the harness itself with `--base-url` (comma-separated); they need `loomcycle.scale.yaml`'s agents and the mock provider.

Useful flags of the harness:

- `--steps 100,200,350,500` raises the users step by step, each for `--duration`, prints a line for each, and stops at the first step that fails. This is how to find what a machine carries.
- `--sign-in` works as the seeder's users, each with a one-day token of its own in its own tenant, and reports how long the tenants' turns waited for a slot. It needs an admin's bearer, which `run.sh` has.
- `--replicas-may-die 1` allows that many replica losses, for a run in which you kill or replace one. Turns that end with their replica are counted apart, and the chat goes on at another one.

`--max-runs` is each replica's `max_concurrent_runs` (default 200). The pool is 1.5 times that, as `docs/MULTI-REPLICA.md` asks, so Postgres needs `max_connections` for every replica's pool. With `--pool` below the number of continuations a replica computes at once, a cluster freezes for good: each of them pins a connection for its session lock and none is left to write with. The harness then reports turns that did not end (`--turn-timeout`, 3 minutes).

Results go to `results/<time>/`: `report.json` with every number and sample, and each replica's log. The exit code is 1 when a pass criterion fails.

## Seed the database

An empty database flatters every query. `seed` fills the store with what months of use leave behind, by default what RFC JM names: 10,000 users in 20 tenants of very different sizes, 200,000 chats, 1M finished runs, 50M events and 1M usage rows, spread over 180 days.

```sh
LOOMCYCLE_PG_DSN=… ./loomcycle migrate up     # the build whose schema you want
go run ./test/load/scale seed                 # reads LOOMCYCLE_PG_DSN
```

It drops the indexes and foreign keys of the four tables it fills and builds them again, so it takes only a database with no chats, and one made for this test: if it stops halfway, drop the database. The role must own the tables. It works on the schema of v1.197.0 and later; seed the old one to measure a migration. 1M events take about 0.4 GB, so the default needs about 20 GB and some room for the indexes' build. Try `--chats 4000` first.

Seeded chats read and continue like any other. Copy the database's directory once it is full: a copy restores faster than a seed.

Documents are not rows in the store: each user's are a schema and a role in SQL Memory's database, which only the runtime makes. So they are written over the API, by a server that already runs:

```sh
./test/load/scale/run.sh -- --seed-documents 2000
```

Two are written at a time, which suits the few admin connections a replica keeps to SQL Memory.

## What it measures

The mock numbers its tokens and stamps each with the model's own clock. The harness subtracts that from what it saw, so the two machines' clocks need not agree.

| Measure | Notes |
|---|---|
| Time added to a chat's first token | from sending the request, the queue wait included; also given without it |
| Time added to the first token after a document write | the write itself is in it |
| Time added between tokens | every turn |
| Queue wait | of the turns that queued; with `--sign-in`, the median of each tenant over all its turns |
| Turns and idle chats lost with a replica | and the time until such a chat answers again |
| Refused tools | a document write or a sub-agent that fails makes its turn a failed request |
| Missing or repeated tokens | from the numbering, in the live stream |
| Idle chats parked, runs whose client stopped reading | whether they get there, and finish |
| Goroutines, heap, active, queued and lent runs | summed over the replicas, from `/metrics` |
| Connections, commits, WAL, dead rows | of the whole Postgres server, so give it one of its own |

Pass criteria: `--max-ttft-p95` (250 ms), `--max-gap-p99` (100 ms), no broken answer, no failed request, every idle chat parked, every unread run finished, no replica lost beyond `--replicas-may-die`. With `--sign-in` and no steps, the smallest tenant's median wait is at most twice that of all turns; that says something only when more users work than there are slots. For 2,000 runs the RFC allows 500 ms and 250 ms.

## What it does not do

- **Disturb the run.** Killing a replica, restarting Postgres, a retention pass and an upgrade are done by hand. What fails while Postgres restarts counts as failed requests.
- **Check the stored transcript** against the stream.
- **Fill the connection of a client that stops reading** with a short answer: 500 tokens are about 30 KB, which the kernel's buffers can hold. Raise `LOOMCYCLE_MOCK_STREAM_TOKENS` to make the server's writes block.

A number from a laptop, with the database, the replicas and the harness on one machine, says little about a deployment.
