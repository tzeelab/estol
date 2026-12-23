<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="site/brand/estol-horizontal-dark.svg">
    <img src="site/brand/estol-horizontal-light.svg" alt="estol" width="300">
  </picture>
</h1>

<p align="center"><strong>One bottle per agent.</strong> Isolated Postgres, MySQL and Redis for every AI coding agent.</p>


estol (Catalan for a fleet, said es-TOL) gives each AI coding agent or test run its own throw-away Docker containers (Postgres, MySQL, Redis, or any image) on free `127.0.0.1` ports. Each set of containers is a **lease**. The databases start from pre-migrated **golden images**, images that hold your schema after the migrations ran once, so once an image exists a lease is ready in about half a second. You describe the services in a `.estol.json` profile, and `estol run -- YOUR COMMAND` leases the containers, puts their addresses in environment variables, runs your command and removes everything when it ends.

Use it if several coding agents or several test runs touch the databases of one repository at the same time on one machine. Skip it if you run one test run at a time: a shared compose stack is then faster. It is one Go command that uses only the standard library. A profile can run commands on your machine, so read [Security](#security) before you run estol in a repository you did not write.

## Requirements and platforms

- A `docker` CLI on `PATH` and a Docker daemon on the same machine (ports are published on `127.0.0.1` of the daemon's machine). estol never pulls images: pull what the profile names first.
- **Tested:** macOS on Apple Silicon (Apple M4 Pro, 24 GB), with a dedicated colima VM (4 CPU, 6 GiB, 20 GiB disk, Ubuntu guest, Docker 29.x).
- **Checked once in CI, not otherwise used:** native Docker on Linux. The unit tests pass on Ubuntu and macOS runners, and the tests that need a daemon passed once on an Ubuntu runner of GitHub Actions (about 70 s; four tests for heavier services were skipped because their images were not pulled). They run nightly from then on, best effort, and may fail without failing the build.
- **Untested:** Docker Desktop, OrbStack, Intel Macs, and Linux with a remote or rootless daemon. CI cross-builds linux/amd64, linux/arm64, darwin/amd64 and darwin/arm64.
- **Windows is not supported** (estol uses file locks and process groups). Use WSL2, also untested.
- To build: Go 1.23 or newer (`go.mod` says 1.23; CI tests 1.23, 1.24 and the current stable release on Linux and macOS). Go 1.22 is not supported and not tested: on a current macOS runner a `go test -race` binary built with Go 1.22 was killed by `dyld` ("missing LC_UUID load command"); a plain build with it was not tried.

## Install

- `go install github.com/tzeelab/estol@latest` puts `estol` in `$(go env GOPATH)/bin`.
- From v0.1.0 on, release tarballs (`estol_<version>_<os>_<arch>.tar.gz` and `checksums.txt`) are on the [GitHub Releases page](https://github.com/tzeelab/estol/releases). Check one with `grep darwin_arm64 checksums.txt | shasum -a 256 -c -`. The binaries are not notarised, so macOS may refuse to run a downloaded one: `xattr -d com.apple.quarantine estol`.
- From source: `git clone https://github.com/tzeelab/estol && cd estol && go build -o estol .`

## Quickstart

This was run for real on the tested setup. Run the commands from a clone of this repository. `check` needs no Docker.

```sh
docker pull postgres:16-alpine
docker pull redis:7-alpine
git clone https://github.com/tzeelab/estol && cd estol && go build -o estol .
cd examples/quickstart
../../estol check
../../estol run -- sh -c 'echo $DATABASE_URL; echo $REDIS_ADDR; echo $HTTP_PORT'
```

The profile `examples/quickstart/.estol.json` (and `schema.sql` next to it) is part of the repository. `check` prints the services, the placeholders and a sample of the environment. The first `run` printed this (the first three lines on stderr, the last three on stdout; ports differ per run):

```
estol: building golden image(s) 5cc75d419c05 (first use of this migration set)
estol: golden image(s) built in 2.4s
estol: lease cb120b27 ready in 2.87s (cache :35005, db :35006) on docker host unix:///<home>/.colima/agentbed/docker.sock
postgres://admin:admin@127.0.0.1:35006/app?sslmode=disable
127.0.0.1:35005
41467
```

`<home>` stands for the home directory. That setup has a config file that points at a dedicated colima VM (see "Which docker daemon"). Without one, the line ends with "on the current docker context", or "on docker host X (from DOCKER_HOST)" when that variable is set. If a config file selects another daemon than the one `docker pull` used, pull against that daemon: `estol doctor` prints the exact command. A second run took about 0.6 s in total, and when the command ended nothing was left: 0 leases and 0 containers. The image build, the 2.87 s and the 0.6 s are single observations from the first run on the tested setup. If Docker is not reachable, `run` exits with 125 and says so.

## How it works

A lease is one container per service of the profile, with a random id of 8 hex digits, labels, and ports published on `127.0.0.1`. For each Postgres or MySQL service, estol builds a golden image once per set of migration files: it starts a build container, creates the databases, runs the init SQL files and your `migrate` commands (on the host, against that container), stops it and commits the data directory. The image tag is a hash of the service settings, the `migrate` commands, the profile `env`, the files in `key_paths` and `init_sql_files`, and the id of the base image, so a new migration builds a new image on first use and nobody else is affected. A lease starts a container from that image with the data directory copied onto a tmpfs (memory) and with fsync off, so nothing touches the disk. Redis and generic services start empty from their image.

Docker picks the host port of each service; extra ports for your own servers (`{port0}` and so on) are picked free from 41000-48999. The profile's `env` table is expanded with those addresses and passed to your command. When the command ends, fails or is interrupted, estol removes the containers and their volumes.

There is no background process: each lease keeps its expiry time (TTL) and the process id of its `estol run` (owner PID) in container labels, and the next `up`, `run` or `gc` removes leases that have expired, whose owner is gone, or whose containers died.

## Compared with the usual ways

- **docker compose with fixed ports.** One shared stack is the fastest way to run one test run at a time. Two runs at once meet in the same database and the same ports. In a measurement with five test groups at once, 24 of 25 runs gave a different result from a serial run. With a lock so that the runs queue, it was correct but took 17.70 s against 7.59 s.
- **testcontainers.** It is a library inside your test code, so you must be able to change the tests, and it covers the languages it has bindings for. estol works from outside: any command, any language, settings through environment variables. The testcontainers library was not run in the measurements. What was measured is a hand-written harness that does the same thing (a fresh Postgres and Redis per run, migrate, remove). It matched estol on wall time and memory. estol saves about 0.5 s per run because the migrations are already in the golden image, and adds ports, readiness checks, a cap on leases, and clean-up of crashed runs.
- **A template database in one shared Postgres.** `CREATE DATABASE ... TEMPLATE` per run is the cheapest isolation measured (+124 MiB [123..144] against +554 MiB [477..652], five groups at once). It isolates databases only. Redis, other services and ports stay yours to solve, and it breaks when the tests create databases of their own with fixed names: in three rounds of four heavy test groups at once (n=3), 8 of 12 runs differed from the reference.

The honest cost: **one run alone is slower than a shared compose stack.** Setting up a lease took 0.49 s [0.46..0.56] (n=5) against 0.03 s for a stack that is already up, and five test groups run one after another took 18.96 s [18.74..20.17] against 16.19 s [15.81..16.70] (n=5). That is about 0.55 s more per run (computed from those two medians). estol pays off when several runs overlap.

Five test groups of a private Go service (59 migrations) at once, one lease each, Postgres 16 and Redis 7, median [min..max], n=5, a dedicated colima VM of 4 CPU and 6 GiB on an Apple M4 Pro with 24 GB. Test binaries run on the host.

| way | five groups in a row | five groups at once | VM memory growth at once |
|---|---|---|---|
| shared compose, fixed ports | 16.19 s [15.81..16.70] | wrong: 24 of 25 runs differ | +33 MiB [17..59] |
| shared compose, runs queue behind a lock | not measured separately | 17.70 s [17.16..18.76] | +42 MiB [15..109] |
| template database + a Redis per run | 17.56 s [17.43..17.76] | 9.13 s [8.13..10.15] | +124 MiB [123..144] |
| hand-written per-run containers (not the testcontainers library) | 21.48 s [21.18..22.45] | 7.58 s [7.58..7.60] | +557 MiB [508..607] |
| **estol** | 18.96 s [18.74..20.17] | 7.59 s [7.07..8.08] | +554 MiB [477..652] |

Ten runs at once (three kinds of test group, 4 + 3 + 3), one lease each, same VM, n=3 rounds: 97.6 s, 99.7 s and 99.7 s per round, about 460 s when the same ten runs go one after another (computed from the single-run times of the three kinds). All 30 runs had the same PASS/FAIL set and exit code as their single-lease baseline. The VM memory peaked at 3102 to 3143 MiB, from 0.4 GiB before. All memory figures in this README were measured with Postgres at `shared_buffers=128MB`; the default is now 32MB and the figures were not repeated with it. Method, all arms, the heavy-group results and the limits of the comparison are in [docs/benchmarks.md](docs/benchmarks.md). These numbers come from one machine and one private repository.

## Writing a profile

A profile is a JSON file. `estol` looks for `.estol.json` (else `.agentbed.json`) from the current directory up to the git root (outside git: the current directory only), or you pass `--profile FILE`. Paths inside a found profile are relative to the directory that holds it. With `--profile FILE` they are relative to the git root of the current directory (or the current directory outside git). Unknown fields are an error, and a world-writable profile is refused. Run `estol check` after every edit.

**Top-level fields**

| field | type | default | required |
|---|---|---|---|
| `name` | string: lowercase letters and digits, single `_` or `-` between them, at most 40 | none | yes |
| `services` | object: service name to service (below). Names: a lowercase letter, then up to 11 lowercase letters or digits. At most 8 services | Postgres `pg` and Redis `redis` | no |
| `migrate` | list of commands, each a list of strings (no shell) | none | no; needs `key_paths` and a Postgres or MySQL service |
| `key_paths` | list of files or directories inside the repo (relative, no `..`) | none | yes if `migrate` is set |
| `env` | object: variable name to a value with `{placeholders}` | none | no |
| `ports` | integer 0 to 8: free host ports kept for your own servers (`{port0}` ...) | 0 | no |
| `pg_image`, `pg_user`, `pg_password`, `pg_database`, `databases`, `init_sql_files`, `pg_args`, `pg_memory` | the older form of one Postgres service `pg` (see below): string, string, string, string, list, list, list, string | as for a Postgres service | no; not together with `services` |
| `redis_image`, `redis_memory` | the older form of the service `redis`: strings; `redis_image` `"none"` means no Redis | as for Redis | no; not together with `services` |

**Service fields** (a field that does not apply to the kind is an error)

| field | kinds | type and default |
|---|---|---|
| `kind` | all | `postgres`, `mysql`, `redis` or `generic`. Required |
| `image` | all | `postgres:16-alpine`, `mysql:8.4`, `redis:7-alpine`. Required for `generic` |
| `memory` | all | like `512m` or `1g`. Default 768m, 512m, 128m, 256m (generic) |
| `user`, `password` | postgres, mysql | `[A-Za-z0-9_.-]{1,60}`. Default `admin`/`admin` (Postgres), `root`/`root` (MySQL) |
| `database` | postgres, mysql | same characters. Default `test-db` (Postgres), `test` (MySQL) |
| `databases` | postgres, mysql | list of more databases, created before the migrations |
| `init_sql_files` | postgres, mysql | list of SQL files (relative to the repo), run in `database` after that and before `migrate` |
| `args` | postgres, mysql | server arguments. Replaces all the defaults below |
| `ports` | generic | object: port name to container port, 1 to 4 entries. Port `0`: estol picks a free port and the container listens on it. Required |
| `env` | generic | object: container environment |
| `command` | generic | list: arguments for the image's entrypoint |
| `tmpfs` | generic | list of absolute paths kept in memory (paths the image declares as `VOLUME` always are) |
| `ready_port` | generic | name from `ports`. Default: the only or lowest port. Needed with several ports unless `ready_cmd` is set |
| `ready_cmd` | generic | command run in the container; ready when it exits 0 |
| `ready_timeout` | generic | seconds, 1 to 600. Default 60 |

Redis takes only `image` and `memory` (it starts with no persistence and `/data` on tmpfs). For MySQL a user other than `root` is created with all rights on `database` and `databases`; the `root` password is the profile's `password` (default `root`). Defaults of `args`: Postgres `fsync=off`, `synchronous_commit=off`, `full_page_writes=off`, `max_connections=200`, `max_wal_size=256MB`, `shared_buffers=32MB`, `listen_addresses=*`; MySQL no binary log, no performance schema, a 32 MiB buffer pool, doublewrite off, `innodb_flush_log_at_trx_commit=0`, 200 connections.

**Placeholders** (in the profile `env`; `{lease}` is the lease id):

- `{port0}` to `{port7}`, as many as `ports` says.
- Every service: `{NAME_host}` (always `127.0.0.1`), `{NAME_port}`, `{NAME_addr}` (`127.0.0.1:PORT`). With several ports, "port" is the lowest container port.
- Postgres and MySQL also: `{NAME_user}`, `{NAME_password}`, `{NAME_database}`, `{NAME_dsn}`, `{NAME_url}`. For Postgres, `dsn` and `url` are `postgres://user:password@127.0.0.1:PORT/database?sslmode=disable`. For MySQL, `dsn` is the Go form `user:password@tcp(127.0.0.1:PORT)/database` and `url` is `mysql://...`.
- Generic services also: `{NAME_PORTNAME_port}` and `{NAME_PORTNAME_addr}` for each entry of `ports`.
- Inside a generic service's own `env`, `command` and `ready_cmd`: `{self_host}` and `{self_PORTNAME_port}`. Use them with a port declared as `0` for software that must know its published address (see `kafka.json`).

Each `{name}` in an `env` value is replaced once. There is no nesting, no shell and no `$VAR`. An unknown name is an error when the profile loads. `migrate` commands get the same `env` table against the build container, where `{lease}` is `build`, the Postgres and MySQL values are set, and the other services and all `{portN}` are empty. A `migrate` command is an argument list run on the host in the repo directory, with your environment plus that table, once per golden build, with a 15 minute limit. estol prints each one before it runs it. `key_paths` (and the `init_sql_files`) decide when a golden image is rebuilt: list every file the migrations read.

**The older form.** Without `services`, the fields listed in the table (`pg_*`, `databases`, `init_sql_files`, `redis_*`) describe the services `pg` (Postgres) and `redis`. They cannot be mixed with `services`. A profile with only a `name` therefore means Postgres 16 plus Redis 7 with the defaults above.

**Examples in `examples/`**

- `quickstart/`: Postgres with a `schema.sql`, plus Redis. Used above.
- `postgres-redis.json`: the older `pg_*` form (one Postgres, one Redis) with two reserved ports. It needs only the `postgres:16-alpine` and `redis:7-alpine` images.
- `migrations.json`: a template for a service whose schema comes from migration files in a `migrations/` directory, applied on the host by the [`migrate`](https://github.com/golang-migrate/migrate) CLI (which must be installed). `estol check` accepts it; the migrate step itself was not run here.
- `generic-stack.json`: MySQL, Redis and memcached; it needs only the `mysql:8.4`, `redis:7-alpine` and `memcached:alpine` images. A Docker test runs MySQL, Postgres and a generic memcached service together; the file itself was not run as it is.
- `kafka.json`: one Kafka 3.9 node as a generic service on a port estol picks. It starts empty. A Kafka lease like this one came up in 3.26 s median [2.13..3.27] (n=3) on the tested setup.

## Commands and exit codes

All commands except `check`, `version` and `help` need a reachable daemon. `--profile`, `--context` and `--host` are accepted by all of them that talk to Docker; `check` takes only `--profile`.

| command | what it does |
|---|---|
| `estol run [--ttl D] [--wait D] -- CMD ARGS` | lease, run the command with the lease's environment, release. `--ttl` default 2h, above 0 and at most 720h: the lease expires after that, but a live owner PID keeps it up to 24 h longer. If this process dies, the next `up`, `run` or `gc` removes the lease once it is 2 min old. `--wait` default 0: how long to wait for a free slot |
| `estol up [--ttl D] [--wait D] [--json]` | lease with no command. Prints `export NAME='value'` lines (or JSON). It has no owner PID, so it lives until `down` or its TTL (default 2h) has passed and a later `up`, `run` or `gc` removes it |
| `estol down ID... \| --all` | remove leases. `--all` removes every lease on the daemon, also those of other runs |
| `estol ls` | leases, host ports, age, time to expiry, owner PID, state; and the lease limit |
| `estol gc [--keep-golden N]` | remove expired, orphaned and half-made leases and expired build containers; remove golden image sets beyond the newest N (default 5) per profile, never one built in the last 24 h |
| `estol golden` | build, or find, the golden images of the profile (`run` does it for you) |
| `estol doctor` | docker version and VM size, lease limit, and whether the profile's images are present |
| `estol check [--profile FILE]` | read the profile without Docker: services, placeholders, the environment a lease would get |
| `estol version` (`-v`, `--version`), `estol help` (`-h`, `--help`) | print the version, print the usage |

`run` also gives the command `ESTOL_LEASE`, `ESTOL_PORT<n>`, and for each service `ESTOL_<SERVICE>_PORT`, `_ADDR` (and `_DSN` for Postgres and MySQL; `_<PORTNAME>_PORT` and `_ADDR` for generic services). Every `ESTOL_*` name is also set as `AGENTBED_*`. `ESTOL_MAX` sets the lease limit and `ESTOL_STATE` the lock directory. A nested `estol run` with the same profile inside a run reuses its lease. Without a terminal on stdin, the command runs in its own process group, gets the signals estol receives, and whatever it leaves behind is stopped when it ends (TERM, then KILL after 2 s). At a terminal it stays in your group.

**Exit codes.** `run` exits with the command's own code. Other codes: **125** estol itself failed (bad profile, no capacity, daemon unreachable, missing image, and so on); **127** the command could not be started; **128+n** the command was killed by signal n, or estol was interrupted before the command started; **2** usage error (no command, unknown command or flag, bad `--ttl`); **1** from `down` when a lease does not exist or cannot be removed. A second signal during `up` or `golden` exits 130. A test command may itself exit 125, so read the `estol:` lines on stderr. If a lease is lost while the command runs and the command fails, estol prints `LEASE <id> LOST` and keeps the command's code.

## Which docker daemon

estol picks the daemon in this sequence, and the first match wins:

1. `--context NAME` or `--host unix://PATH` (or `tcp://127.0.0.1:PORT`). Giving both is an error.
2. Without a flag: `ESTOL_CONTEXT` or `ESTOL_DOCKER_HOST` (else `AGENTBED_CONTEXT` or `AGENTBED_DOCKER_HOST`; the pair is taken as a whole, and two of one pair set at once is an error).
3. `docker_host` in the config file.
4. Otherwise estol leaves the choice to the docker CLI: `DOCKER_HOST` if it is set (estol refuses it unless it is a `unix://` socket or a `tcp://` loopback address), else the current docker context.

The config file is the first that exists of `$ESTOL_CONFIG` (then `$AGENTBED_CONFIG`; this file must exist, and `{}` selects nothing), `$XDG_CONFIG_HOME/estol/config.json`, `$XDG_CONFIG_HOME/agentbed/config.json`, `~/.config/estol/config.json`, `~/.config/agentbed/config.json`. No file is the same as an empty one. Keys: `docker_host` and `start_hint` (other keys are an error). In `docker_host`, `$VAR` and `${VAR}` are expanded. A value that expands to nothing is an error, but an unset variable inside a longer value silently becomes empty, so check the path. `start_hint` is printed under the "cannot reach docker" error when the daemon in use is the one named in the file. A config `docker_host` outranks a `DOCKER_HOST` in your shell.

The daemon must be on the same machine because ports are published on its loopback. The chosen daemon applies to estol's own docker calls. The command that `run` starts keeps the plain docker CLI default. If it calls docker itself, use the variable `run` gives it: `docker --host "$ESTOL_DOCKER_HOST" ...` (or `docker --context "$ESTOL_CONTEXT"`). `run` sets `ESTOL_DOCKER_HOST` (and `AGENTBED_DOCKER_HOST`) or `ESTOL_CONTEXT` only when a daemon was selected in steps 1 to 3; the `lease ... ready` line and `doctor` name the daemon in use.

## Dedicated VM (optional)

A dedicated VM keeps agents' containers off the Docker VM you use every day, and its memory sets the lease limit. On macOS with [colima](https://github.com/abiosoft/colima) installed:

```sh
scripts/vm.sh start     # colima profile "agentbed": 4 CPU, 6 GiB, 20 GiB disk, vz, docker runtime
```

`CPUS`, `MEM` (GiB) and `DISK` (GiB) change the size on first start; `ESTOL_VM` changes the profile name. The script uses a throw-away `DOCKER_CONFIG` and `--activate=false`, so colima does not switch your docker context or touch `~/.docker`. Also `scripts/vm.sh stop|status|delete` (`delete` removes the VM with its containers and images). Pull the images against its socket, then point estol at it:

```sh
DOCKER_HOST=unix://$HOME/.colima/agentbed/docker.sock docker pull postgres:16-alpine
DOCKER_HOST=unix://$HOME/.colima/agentbed/docker.sock docker pull redis:7-alpine
mkdir -p ~/.config/estol && cat > ~/.config/estol/config.json <<'JSON'
{"docker_host": "unix://${HOME}/.colima/agentbed/docker.sock",
 "start_hint": "the dedicated docker VM is not running: start it with /path/to/estol/scripts/vm.sh start"}
JSON
```

## Using it with AI coding agents

Paste this into the `CLAUDE.md` or `AGENTS.md` of the repository, with the right profile name or none if `.estol.json` is at the repo root:

```
Run integration and e2e tests through estol, never against fixed ports or a shared database:
  estol run [--profile FILE] -- <the test command>
Do not start a compose file or `docker run` a database for tests, and do not hard-code database or cache ports.
Read host, port and credentials from the environment variables the profile defines (`estol check` lists them).
If estol says "no capacity", retry with --wait 2m; `estol ls` shows who holds the slots.
Do not edit .estol.json unless the task is about the profile.
```

In one trial, three coding agents were given a task that did not mention estol and were told to read the project's `CLAUDE.md`, which held a similar section; all three used estol for every test run. The runs were short, with at most three leases at once, only Postgres and Redis were involved, and the usual database ports had been made unusable, so a shared database was not an option. It is one trial, not a benchmark.

## Names you will see in docker

estol was called `agentbed` until 2026-12-23. What is stored under the old name keeps it on purpose, so that leases and images made by older binaries stay visible and nothing is orphaned:

- containers `agentbed-<id>-<service>` (builds: `agentbed-build-<key>-<service>`); images `agentbed-golden/<profile>/<service>:<key>`;
- labels `agentbed.*` (leases carry `agentbed.v2.*`; golden images carry `agentbed.golden`, `agentbed.role=golden`);
- the state directory `~/.local/state/agentbed` (`$XDG_STATE_HOME/agentbed`; lock files only; `ESTOL_STATE` moves it) and the colima profile `agentbed` with the socket `~/.colima/agentbed/docker.sock`;
- fallbacks that are still read: `AGENTBED_*` variables after `ESTOL_*`, `.agentbed.json` after `.estol.json`, `~/.config/agentbed/` after `~/.config/estol/`.

To clean up: `estol down --all` removes every lease on the daemon. `estol gc` removes dead leases and old golden images. Golden images are listed with `docker image ls --filter label=agentbed.golden` and removed with `docker rmi REPOSITORY:TAG`. `scripts/vm.sh delete` removes the whole VM. Delete the state directory by hand if you want it gone.

## Security

- **A profile is code.** `migrate` commands run on your machine, with your rights and your environment, whenever a golden image has to be built (the first use, and after a change to the migration files, the profile or the base image), and so does anything they start (such as `go run`). Do not run estol in a repository you do not trust. An agent that can edit `.estol.json` can run host commands. The profile `env` can set variables such as `PATH` or `LD_PRELOAD` for the command and for `migrate`. `eval "$(estol up)"` runs the export lines a profile produces: they are quoted, but they can set such variables in your shell, so do not use it on a profile you have not read.
- Access to the docker daemon is root-equivalent on Linux (the `docker` group). A profile can name any pulled image and any container command.
- Services are published on `127.0.0.1` only, and a daemon address must be a local socket or loopback. Other users of the same machine can still reach loopback ports.
- The default credentials (`admin`/`admin`, `root`/`root`) are throw-away values and are visible in `docker inspect` and in process lists.
- A world-writable profile is refused (the file itself; not its directory, and not the files it runs). A profile found by searching upwards, the link that names it (if it is a symlink) and the directory that holds it must belong to you or to root, and that directory must not be world-writable, so another local user cannot plant a profile, or a link to one of yours, in a shared parent directory. A file you name with `--profile` is not checked for its owner.
- To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Limits and known issues

- **Lease cap.** By default (VM memory in MiB - 600) / 400, from 1 to 12: 12 for the 6 GiB VM tested. A profile whose memory limits add up to more than 896 MiB is budgeted proportionally more. `ESTOL_MAX` overrides it, with no upper bound; `doctor` warns when it is above the memory-based value. At the cap, `run` and `up` fail at once with "no capacity", or wait for a slot with `--wait`. The 400 MiB budget lies between the about 252 to 256 MiB per lease on average (the peak total divided by ten) measured with ten leases at once and the 470 MiB peak of the heaviest single lease, both on one private Go service. An idle Postgres lease held roughly 70 to 90 MiB in two benchmarks, an idle MySQL lease about 240 MiB.
- **Times.** Lease services must be ready within 60 s (generic: `ready_timeout`, up to 600). Golden build containers get 1 GiB and 90 s to be ready, expire after 45 min, and one build waits up to 20 min for another build of the same key. A `migrate` command has 15 min. A new lease is not reaped for its first 2 min. The default TTL is 2 h, and a live owner PID keeps a lease up to 24 h past its TTL.
- **Ports.** `{portN}` and ports declared `0` come from 41000-48999, checked free when chosen and not reserved. That range lies inside the default ephemeral range of Linux (32768-60999), so another program's outgoing connection can take one. Docker chooses the host ports of the services itself (35005 and 35006 in the quickstart).
- **Ids.** A lease id is 32 bits (8 hex digits), redrawn if a listed lease has it. `down` removes containers by that id.
- **Containers.** Each has a memory limit and a process limit (512; Redis 128). The tmpfs of a data directory is the memory limit minus 192 MiB (at least 128 MiB), so a full database ends in "no space", not an OOM kill.
- **PID namespace.** Lease ownership uses a PID, so every estol process that shares one daemon must share a PID namespace. Agents in separate containers or sandboxes that mount the docker socket can have a live lease reaped after two minutes.
- **Symlinks.** `init_sql_files` and `key_paths` are checked as paths only. A symlink inside the repo is followed, also to a file outside it.
- **Two OS users on one daemon** use separate admission locks (the lock is in each user's state directory), so together they can exceed the cap.
- **Services.** Postgres 16 and MySQL 8.4 images were tested. MariaDB, MySQL 8.0 and 9, and Postgres 18 were not. Generic services have no snapshot and start empty.
- **Platforms.** macOS with colima is the setup it was developed and measured on; Linux was checked once in CI (see above). A daemon on another machine does not work. The loopback check applies to `--host`, the variables, the config file and `DOCKER_HOST`; the endpoint of a docker context is not checked, so a context that points at a remote daemon would make leases there, where their ports are not reachable from your machine.
- **Image licences are yours.** estol pulls and ships no image. The MySQL image is GPL-2. Redis 7.4 and later is under RSALv2 or SSPL (Redis 8 adds AGPLv3 as a third option), and `redis:7-alpine` may be such a version.
- Golden images are rebuilt when the base image id changes. A build container left by a crashed build expires after 45 min and is removed by the next `gc`, `up` or `run`.

## Status

Pre-1.0. It was tested on one setup, the profile format may change, and all numbers above come from one machine and, for the comparison, one private repository.

## Name

estol is Catalan for a fleet or a flock, said es-TOL. When the name was chosen (2026-12-23) PyPI, crates.io, Homebrew and Debian had no package of that exact name, npm had no `estol` but three packages whose names start with `estol-`, and the GitHub repositories called estol were small and unrelated. `eSTOL` is also an aviation term (electric short take-off and landing). No trademark register has been searched.

## Licence and contributing

MIT: see [LICENSE](LICENSE). Contributions: see [CONTRIBUTING.md](CONTRIBUTING.md). More: [docs/design.md](docs/design.md), [docs/services.md](docs/services.md), [docs/benchmarks.md](docs/benchmarks.md).
