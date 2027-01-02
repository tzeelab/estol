<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="site/brand/estol-horizontal-dark.svg">
    <img src="site/brand/estol-horizontal-light.svg" alt="estol" width="300">
  </picture>
</h1>

<p align="center"><strong>One bottle per agent.</strong> Isolated Postgres, MySQL and Redis for every AI coding agent.</p>

<p align="center">
  <a href="https://tzeelab.github.io/estol/">Website</a> ·
  <a href="#quickstart">Quickstart</a> ·
  <a href="#use-it-in-your-project">Use it in your project</a> ·
  <a href="docs/benchmarks.md">Benchmarks</a> ·
  <a href="#documentation">Docs</a>
</p>

Run several coding agents in parallel on one repository without them breaking each other's tests. A git worktree gives each agent its own files, but not its own database. Put `estol run --` in front of your test command, and that run gets its own throw-away databases:

```sh
estol run -- go test ./...
```

- **Isolated.** Every run gets its own containers on free `127.0.0.1` ports.
- **Ready in about half a second.** Postgres and MySQL start with your migrations already applied.
- **Gone afterwards.** The containers are removed when the command ends, fails or is interrupted.
- **Works from outside your tests.** Any language, any command. Addresses arrive as environment variables.
- **Can be waiting for you.** Keep a few [warm leases](#want-them-ready-before-you-ask) and slow services such as Elasticsearch are there in under half a second.
- **Runs your compose file too.** Every run gets [its own copy of the stack](#already-have-a-compose-file), without changes to the file.

It is one Go binary that uses your existing Docker. There is no daemon and no account.

## Why

Agents that share a test database drop each other's tables and fight over the same ports. A test then fails for a reason that has nothing to do with the change, and the agent starts fixing code that was never broken.

We ran five test groups of one Go service at the same moment, set up five ways:

| Setup | All five done in | Same results as running alone? |
|---|---|---|
| One shared compose stack | not a valid time | **No**, 24 of 25 runs differed |
| Shared stack, runs wait behind a lock | 17.70 s | Yes |
| Template database per run | 9.13 s | Yes here. In a heavier test 8 of 12 runs differed, until the tests were patched |
| Containers per run, hand-written harness | 7.58 s | Yes |
| **estol** | **7.59 s** | **Yes** |

So estol is not faster than a good harness of your own. It is that harness, already written: ports, readiness checks, a limit on how many run at once, and clean-up after a crash.

**Already using testcontainers?** It is a library inside your test code. estol works from outside, so the tests only have to read their settings from the environment. We have not measured the testcontainers library.

<sub>Medians, n=5, on one machine with one private service (59 migrations). Method, memory figures and limits: <a href="docs/benchmarks.md">docs/benchmarks.md</a>.</sub>

### Is it for you?

| Use it when | Skip it when |
|---|---|
| Several agents or test runs use one repository's databases at the same time, on one machine | You run one test run at a time. A shared stack is then faster, by about 0.55 s per run |
| You make test runs queue today | Memory is tight. Five runs at once took +554 MiB, against +124 MiB with a template database |
| You don't want databases running between test runs | You are on Windows, or your Docker daemon is on another machine |

## Quickstart

You need a `docker` CLI, a Docker daemon on the same machine, and Go 1.27 or newer.

```sh
# 1. pull the images (estol never pulls them for you)
docker pull postgres:16-alpine
docker pull redis:7-alpine

# 2. build estol
git clone https://github.com/tzeelab/estol && cd estol && go build -o estol .

# 3. look at the example profile (needs no Docker)
cd examples/quickstart
../../estol check

# 4. run a command with its own Postgres and Redis
../../estol run -- sh -c 'echo $DATABASE_URL; echo $REDIS_ADDR; echo $HTTP_PORT'
```

The first run builds the database image, then runs your command:

```
estol: building golden image(s) 5cc75d419c05 (first use of this migration set)
estol: golden image(s) built in 2.4s
estol: lease cb120b27 ready in 2.87s (cache :35005, db :35006) on docker host unix:///<home>/.colima/agentbed/docker.sock
postgres://admin:admin@127.0.0.1:35006/app?sslmode=disable
127.0.0.1:35005
41467
```

Your ports and the end of the `lease` line will differ. A second run took about 0.6 s in total and left 0 leases and 0 containers behind.

<details>
<summary><b>Other ways to install</b></summary>

- **With Go:** `go install github.com/tzeelab/estol@latest` puts `estol` in `$(go env GOPATH)/bin`.
- **Release tarball:** download `estol_<version>_<os>_<arch>.tar.gz` and `checksums.txt` from the [Releases page](https://github.com/tzeelab/estol/releases). Check it with `grep darwin_arm64 checksums.txt | shasum -a 256 -c -`. The binaries are not notarised, so macOS may refuse to run a downloaded one: `xattr -d com.apple.quarantine estol`.

</details>

## How it works

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/img/how-dark.svg">
    <img src="docs/img/how-light.svg" alt="Your profile and migrations are built once into a golden image. Each agent's run starts from its own copy of that image, on its own ports." width="860">
  </picture>
</p>

1. **Describe.** A small `.estol.json` file, the *profile*, lists the services you need and the environment variables your tests read.
2. **Build once.** estol runs your migrations against a fresh database and keeps the result as a Docker image, the *golden image*. It is rebuilt only when the migrations or the settings change.
3. **Run.** Each `estol run` starts its own containers from that image, called a *lease*, with the data in memory. When your command ends, the lease is removed.

If an agent is killed, a later `estol run` removes what it left behind, once that lease is two minutes old.

estol starts only as many leases as fit in Docker's memory, and 12 at most unless you set `ESTOL_MAX`. It counts the memory limits of the services, the data in the image, and the most memory that earlier runs of the same profile used. The details are in [docs/design.md](docs/design.md).

## Use it in your project

**1. Add a `.estol.json`** at the root of your repository. This one starts Postgres and Redis, and applies your migrations with the [`migrate`](https://github.com/golang-migrate/migrate) CLI:

```json
{
  "name": "myapp",
  "ports": 1,
  "services": {
    "db":    {"kind": "postgres", "database": "app"},
    "cache": {"kind": "redis"}
  },
  "migrate": [["sh", "-c", "migrate -path migrations -database \"$DATABASE_URL\" up"]],
  "key_paths": ["migrations"],
  "env": {
    "DATABASE_URL": "{db_dsn}",
    "REDIS_ADDR": "{cache_addr}",
    "HTTP_PORT": "{port0}"
  }
}
```

| Field | What to put there |
|---|---|
| `services` | What to start: `postgres`, `mysql`, `redis`, or `generic` for any other image |
| `migrate` | The commands that create your schema. For plain SQL files, use `init_sql_files` in the service instead |
| `key_paths` | The files your migrations read. When they change, the image is rebuilt |
| `env` | The variable names your tests already read, filled in with the addresses of this run |
| `ports` | How many free ports to keep for servers your tests start themselves |

**2. Check it** with `estol check`. It lists every placeholder you can use in `env`.

**3. Run your tests** with `estol run -- <your test command>`. Tests that hard-code a host or a port have to read it from the environment instead.

Every field and placeholder is in [docs/profile.md](docs/profile.md). More profiles, including MySQL and Kafka, are in [`examples/`](examples).

### Already have a compose file?

Point the profile at it instead of listing the services. This is [`examples/compose/`](examples/compose):

```json
{
  "name": "compose-example",
  "compose": {
    "files": ["docker-compose.test.yml"],
    "services": {
      "db": {},
      "cache": {"memory": "128m"},
      "seed": {"service": "seed-cache", "memory": "64m", "once": true}
    }
  },
  "env": {
    "DATABASE_URL": "postgres://shop:shop@{db_addr}/shop?sslmode=disable",
    "REDIS_ADDR": "{cache_addr}"
  }
}
```

Each run gets its own containers, network, volumes and ports. The file is not changed, so `docker compose up` still works. Two things to know:

- Every service needs a memory limit, in the compose file or in the profile.
- These services start from nothing in every run. Only services listed in the profile itself get a golden image.

What estol changes, what it refuses and what was tested is in [docs/compose.md](docs/compose.md).

### Need more than a schema?

| You want | Use |
|---|---|
| MongoDB, Elasticsearch, Kafka or Redis to start with data in it | [`snapshot`](docs/services.md#generic-services-with-a-snapshot): load the data once, and every run starts from a copy |
| Clean databases again, without a new lease | `estol reset ID`: same ports, data back to the golden image |
| Set-up steps in every run, such as creating buckets | [`after_ready`](docs/compose.md#after_ready): if a step fails, your command does not start |

A snapshot removes the loading time, so it saves more the more data you have:

| Time until the data is there | Load it in every run | With a snapshot |
|---|---|---|
| MongoDB, 2 million documents | 10.32 s | **1.16 s** |
| MongoDB, 400,000 documents | 2.96 s | **0.97 s** |
| Elasticsearch, 2 million documents | 33.83 s | **8.04 s** |
| Elasticsearch, 500,000 documents | 14.45 s | **6.64 s** |
| Elasticsearch, 25,000 documents | 8.58 s | **7.67 s** |

What stays is the start of the service itself: under a second for MongoDB, 6 to 8 s for Elasticsearch. With little data there is little to save, and if a service starts empty anyway, estol is no faster than plain `docker run`: 0.75 s against 0.67 s for MongoDB.

<sub>Medians on one machine, with data made up for the test. The image is built once, in 7 to 41 s. Elasticsearch was loaded by one client. The 10.32 s was measured a day before the 1.16 s. Method: <a href="docs/services.md#loading-in-every-run-against-a-snapshot-2026-12-24-v020">docs/services.md</a>.</sub>

### Want them ready before you ask?

estol can start leases ahead of time and pause them. The next `estol up` or `estol run` takes one instead of starting from scratch:

```sh
estol pool fill -n 2
estol run --pool 2 -- go test ./...
```

`pool fill` makes the warm leases, and `--pool` (or `ESTOL_POOL=2`) brings their number back up after each run, in a short process of its own. When none is left, the run starts the normal way.

| Time until the first write | Normal start | Warm lease |
|---|---|---|
| Elasticsearch 8.17 | 6.722 s | **0.443 s** |
| Kafka 3.9 | 2.494 s | **1.344 s** |
| MySQL 8.4 | 0.714 s | **0.235 s** |
| Postgres 16 | 0.393 s | **0.313 s** |

Your schema and snapshot data are in a warm lease as well. With 500,000 Elasticsearch documents, a lease took 0.23 s from the pool, 6.17 s from a snapshot, and 12.27 s when every run loaded them.

- A warm lease holds its memory while it waits: 65 MiB for Postgres, about 680 MiB for Elasticsearch. When a new lease needs the room, the waiting ones are removed first.
- Profiles with `compose` or `after_ready` cannot use the pool.
- Use the same estol version everywhere on one Docker daemon.

The guide is [docs/pool.md](docs/pool.md).

<sub>Medians, n=5, on one machine. Kafka and Elasticsearch start empty in the table, Postgres and MySQL with a small schema. The start of a warm lease is paid earlier, during the fill. Method: <a href="docs/benchmarks.md#warm-leases">docs/benchmarks.md</a>.</sub>

### Chasing a race condition?

Many races can be tried only once per database: when two customers have used the last coupon, it is gone. In a lease every try starts from the same data, so you can repeat it, several at a time. This is [`examples/race/`](examples/race):

```console
$ seq 40 | xargs -P 8 -I{} estol run --wait 2m -- ./try.sh 2>/dev/null | sort | uniq -c
  36 one coupon, 2 redemptions
```

Over three rounds of `bench/race.sh` with this deliberately easy race, it showed in 238 of 240 tries without the lock and in 0 of 240 with it. Forty tries took 8.0 s with eight at once, 24.3 s one after another.

The profile can also make life harder for your code, for example with few connections, a short lock timeout or little memory (`args` and `memory` in [docs/profile.md](docs/profile.md)).

**Don't use a lease to measure throughput.** Its data is in memory, `fsync` is off, and leases share the CPU. The same pgbench test gave 31,990 transactions per second in one lease, 16,605 in a plain container, and 6,047 to 6,906 in each of four leases at once. [Details](docs/benchmarks.md#repeating-a-race-and-why-a-lease-is-not-a-load-test).

## Tell your agents

Paste this into the `CLAUDE.md` or `AGENTS.md` of your repository:

```
Run integration and e2e tests through estol, never against fixed ports or a shared database:
  estol run [--profile FILE] -- <the test command>
Do not start a compose file or `docker run` a database for tests, and do not hard-code database or cache ports.
Read host, port and credentials from the environment variables the profile defines (`estol check` lists them).
If estol says "no capacity", retry with --wait 2m; `estol ls` shows who holds the slots.
Do not edit .estol.json unless the task is about the profile.
```

## Commands

| Command | What it does |
|---|---|
| `estol run -- CMD` | Start a lease, run the command in it, remove the lease |
| `estol check` | Read the profile and show what a run would get. Needs no Docker (for a compose file: the docker CLI, no daemon) |
| `estol ls` | Show the running leases and the limit |
| `estol up` / `estol down ID` | Start a lease and keep it / remove it |
| `estol reset ID` | Put a lease's databases back to the golden image, on the same ports |
| `estol pool fill` / `estol pool drain` | Keep warm leases ready / remove the ones nobody has taken |
| `estol gc` | Remove dead leases and old golden images |
| `estol doctor` | Check Docker, the lease limit, missing images and the golden images (built or not, the size of their data) |

`estol run` returns your command's own exit code. **125** means estol itself failed, not your tests. Flags, variables and the other exit codes are in [docs/usage.md](docs/usage.md).

## Security

- **A profile is code.** Its `migrate` and `after_ready` commands run on your machine with your rights, like a Makefile. Read `.estol.json` before you run estol in a repository you did not write.
- **An agent that can edit `.estol.json` can run commands on your machine.**
- Services are published on `127.0.0.1` only, with throw-away passwords. Other users of the same machine can still reach those ports.

More in [docs/usage.md](docs/usage.md#security). To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Platforms

| Platform | State |
|---|---|
| macOS on Apple Silicon with colima | Developed and measured here |
| Linux with native Docker | The Docker tests run in CI every night and pass, except those for Kafka, RabbitMQ, MongoDB and Elasticsearch, which are skipped there |
| Docker Desktop, OrbStack, Intel Macs, rootless Docker, WSL2 | Untested |
| Windows | Not supported |

Tested database versions: Postgres 16 and MySQL 8.4 were benchmarked, and through a compose file Postgres 16 and MySQL 8.0. A smaller check (golden build, `up`, `reset`, a warm lease; five tables of 1000 rows) also passed with Postgres 18, MySQL 8.0 and 9, and MariaDB 10.11 and 11 ([docs/services.md](docs/services.md#limits)).

## Documentation

- [Profile reference](docs/profile.md): every field, placeholder and example
- [Compose](docs/compose.md): run an existing compose file, once per agent
- [Usage](docs/usage.md): commands, exit codes, choosing a Docker daemon, a dedicated VM, limits
- [Services](docs/services.md): how each kind of service is built and started
- [Warm leases](docs/pool.md): when a pool pays off, what it costs, and its limits
- [Design](docs/design.md): how it works inside, and why
- [Benchmarks](docs/benchmarks.md): every number, how it was measured, and what it does not show

## Status

Pre-1.0. The profile format may change. Issues and pull requests are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md).

## Name

estol is Catalan for a fleet, said es-TOL. Each agent is a ship, and each ship gets its own bottle. It was called `agentbed` until 2026-12-23, so you will still see that name [on containers and images](docs/usage.md#names-you-will-see-in-docker).

## Licence

[MIT](LICENSE)
