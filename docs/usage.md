# estol: usage

The commands, exit codes and settings in full, and what estol does not do. For a first run, start with the [README](../README.md#quickstart). The profile fields are in [profile.md](profile.md).

- [Commands](#commands)
- [Variables and signals](#variables-and-signals)
- [Exit codes](#exit-codes)
- [Which docker daemon](#which-docker-daemon)
- [Dedicated VM (optional)](#dedicated-vm-optional)
- [Requirements and platforms](#requirements-and-platforms)
- [Security](#security)
- [Limits and known issues](#limits-and-known-issues)
- [Names you will see in docker](#names-you-will-see-in-docker)
- [Notes on the quickstart output](#notes-on-the-quickstart-output)
- [A trial with coding agents](#a-trial-with-coding-agents)

## Commands

All commands except `check`, `version` and `help` need a reachable daemon. `--profile`, `--context` and `--host` are accepted by all of them that talk to Docker; `check` takes only `--profile`.

| command | what it does |
|---|---|
| `estol run [--ttl D] [--wait D] -- CMD ARGS` | lease, run the command with the lease's environment, release. `--ttl` default 2h, above 0 and at most 720h: the lease expires after that, but a live owner PID keeps it up to 24 h longer. If this process dies, the next `up`, `run` or `gc` removes the lease once it is 2 min old. `--wait` default 0: how long to wait for a free slot. `--pool N` (or `ESTOL_POOL=N`) keeps N warm leases for the next run, see [pool.md](pool.md) |
| `estol up [--ttl D] [--wait D] [--json]` | lease with no command. Prints `export NAME='value'` lines (or JSON). It has no owner PID, so it lives until `down` or its TTL (default 2h) has passed and a later `up`, `run` or `gc` removes it |
| `estol down ID... \| --all` | remove leases. `--all` removes every lease on the daemon, also those of other runs |
| `estol ls` | leases, host ports, age, time to expiry, owner PID, memory budget (`MIB`), state; and the lease limit and how much of the memory is budgeted |
| `estol gc [--keep-golden N]` | remove expired, orphaned and half-made leases, networks and volumes that a killed compose lease left, expired build containers and the build volumes of crashed generic snapshot builds; remove golden image sets beyond the newest N (default 5) per profile, never one built in the last 24 h |
| `estol golden` | build, or find, the golden images of the profile (`run` does it for you) |
| `estol pool fill [-n N] [-ttl D] [-claim-ttl D] [-idle]`, `estol pool drain` | keep paused, ready leases of the profile that `up` and `run` take instead of starting one; remove the ones nobody has taken. Opt-in, no compose profiles and no `after_ready`; see [pool.md](pool.md) |
| `estol reset [flags] ID [SERVICE...]` | put the services of a lease that have a golden image (Postgres, MySQL, generic with `snapshot`) back to it: same host ports, labels and expiry. Changed `key_paths` files are loaded first. Flags go before the id |
| `estol doctor` | docker version and VM size, lease limit, whether the profile's images are present, what a lease of the profile is budgeted (and what estol learned from earlier leases of it), and its golden images: built or not yet, and the size of their data, or that an image says nothing about it |
| `estol check [--profile FILE]` | read the profile without Docker (a compose file needs the docker CLI and its compose plugin, but no daemon): services, placeholders, the environment a lease would get |
| `estol version` (`-v`, `--version`), `estol help` (`-h`, `--help`) | print the version, print the usage |

## Variables and signals

`run` also gives the command `ESTOL_LEASE`, `ESTOL_PORT<n>`, and for each service `ESTOL_<SERVICE>_PORT`, `_ADDR` (and `_DSN` for Postgres and MySQL; `_<PORTNAME>_PORT` and `_ADDR` for generic services). Every `ESTOL_*` name is also set as `AGENTBED_*`. `ESTOL_MAX` sets the lease limit and `ESTOL_STATE` the lock directory (with the pool also its claim files). `ESTOL_POOL=N` makes every `run` keep N warm leases, see [pool.md](pool.md). A nested `estol run` with the same profile inside a run reuses its lease. Without a terminal on stdin, the command runs in its own process group, gets the signals estol receives, and whatever it leaves behind is stopped when it ends (TERM, then KILL after 2 s). At a terminal it stays in your group.

## Exit codes

`run` exits with the command's own code. Other codes: **125** estol itself failed (bad profile, no capacity, daemon unreachable, missing image, and so on); **127** the command could not be started; **128+n** the command was killed by signal n, or estol was interrupted before the command started; **2** usage error (no command, unknown command or flag, bad `--ttl`); **1** from `down` or `reset` when a lease does not exist or cannot be removed or reset. A second signal during `up`, `golden` or `reset` exits 130. A failing `after_ready` command is a 125 too. A test command may itself exit 125, so read the `estol:` lines on stderr. If a lease is lost while the command runs and the command fails, estol prints `LEASE <id> LOST` and keeps the command's code.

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

## Requirements and platforms

- A `docker` CLI on `PATH` and a Docker daemon on the same machine (ports are published on `127.0.0.1` of the daemon's machine). estol never pulls images: pull what the profile names first.
- `docker-init` on the daemon's host (Docker Engine installs it): the containers of a lease start with `docker run --init`, so a daemon without it cannot start one.
- **Tested:** macOS on Apple Silicon (Apple M4 Pro, 24 GB), with a dedicated colima VM (4 CPU, 6 GiB, 20 GiB disk, Ubuntu guest, Docker 29.x).
- **Checked in CI, not otherwise used:** native Docker on Linux. The unit tests pass on Ubuntu and macOS runners, and the tests that need a daemon passed on an Ubuntu runner of GitHub Actions. The workflow was started by hand six times: the first run failed one timing test (`TestDockerCapacityWaitAndReap`, fixed since) and still showed green, because the job may fail without failing the build, so read the log; the next five passed (`go test` took 68 s in the first of them and 141 s on the code of v0.2.0, which has more tests; four tests for heavier services are skipped because their images are not pulled). The workflow is set to run nightly; as of 2026-12-24 no nightly run has happened yet.
- **Untested:** Docker Desktop, OrbStack, Intel Macs, and Linux with a remote or rootless daemon. CI cross-builds linux/amd64, linux/arm64, darwin/amd64 and darwin/arm64.
- **Windows is not supported** (estol uses file locks and process groups). Use WSL2, also untested.
- To build: Go 1.27 or newer (`go.mod` says 1.27). The `ci` workflow builds and tests with the Go version in `go.mod`, on Linux (with `-race`) and on macOS; an older Go is not tested. The nightly `docker` workflow and the release build use the current stable Go.

## Security

- **A profile is code.** `migrate` and `after_ready` commands run on your machine, with your rights and your environment (plus `DOCKER_HOST` or `DOCKER_CONTEXT` of the daemon estol uses, so a command that runs `docker` reaches the same one), `migrate` whenever a golden image has to be built (the first use, and after a change to the migration files, the profile or the base image) and `after_ready` in every lease, and so does anything they start (such as `go run`). Do not run estol in a repository you do not trust. An agent that can edit `.estol.json` can run host commands. The profile `env` can set variables such as `PATH` or `LD_PRELOAD` for the command, `migrate` and `after_ready`. A compose file is code as well: it can mount any host path the docker daemon can read. `eval "$(estol up)"` runs the export lines a profile produces: they are quoted, but they can set such variables in your shell, so do not use it on a profile you have not read.
- Access to the docker daemon is root-equivalent on Linux (the `docker` group). A profile can name any pulled image and any container command.
- Services are published on `127.0.0.1` only, and a daemon address must be a local socket or loopback. Other users of the same machine can still reach loopback ports.
- The default credentials (`admin`/`admin`, `root`/`root`) are throw-away values and are visible in `docker inspect` and in process lists.
- A world-writable profile is refused (the file itself; not its directory, and not the files it runs). A profile found by searching upwards, the link that names it (if it is a symlink) and the directory that holds it must belong to you or to root, and that directory must not be world-writable, so another local user cannot plant a profile, or a link to one of yours, in a shared parent directory. A file you name with `--profile` is not checked for its owner.
- To report a vulnerability, see [SECURITY.md](../SECURITY.md).

## Limits and known issues

- **Lease cap.** By default the memory budgets of all running leases must fit in the VM memory minus 600 MiB, and at most 12 leases run. A lease is budgeted 400 MiB (or the `weight_mib` its profile declares, if that is more), or proportionally more when the memory limits of its profile add up to more than 896 MiB, or when the data of its golden images, as their labels say, is large (a snapshot service counts a third of its memory limit plus its data, at most its limit; [services.md](services.md#containers-labels-limits)): 12 small leases on the 6 GiB VM tested. Leases of different profiles are added up by their size. A lease is also budgeted at least what earlier leases of its profile peaked at, which estol reads when a lease ends; it only raises a weight (the rule, and what it does not protect, are in [services.md](services.md#containers-labels-limits)). `ESTOL_MAX` replaces all of this with a plain number of leases, with no upper bound; `doctor` warns when it is above the memory-based value. At the cap, `run` and `up` fail at once with "no capacity", or wait for a slot with `--wait`. The 400 MiB budget lies between the about 252 to 256 MiB per lease on average (the peak total divided by ten) measured with ten leases at once and the 470 MiB peak of the heaviest single lease, both on one private Go service. An idle Postgres lease held roughly 70 to 90 MiB in two benchmarks, an idle MySQL lease about 240 MiB.
- **Times.** Lease services must be ready within 60 s (generic and compose: `ready_timeout`, up to 600). Golden build containers get 1 GiB and 90 s to be ready (a generic service with `snapshot`: its own `memory` and `ready_timeout`), expire after 45 min, and one build waits up to 20 min for another build of the same key. A `migrate` or `after_ready` command has 15 min. A new lease is not reaped for its first 2 min, and a compose lease not because a service still waits for another, until the sum of its `ready_timeout`s has passed. The default TTL is 2 h, and a live owner PID keeps a lease up to 24 h past its TTL.
- **Ports.** `{portN}` and ports declared `0` come from 41000-48999, checked free when chosen and not reserved. That range lies inside the default ephemeral range of Linux (32768-60999), so another program's outgoing connection can take one. Docker chooses the host ports of the services itself (35005 and 35006 in the quickstart).
- **Ids.** A lease id is 32 bits (8 hex digits), redrawn if a listed lease has it. `down` removes containers by that id.
- **Containers.** Each has a memory limit and a process limit (512; Redis 128). The tmpfs of a data directory is the memory limit minus 192 MiB (at least 128 MiB). It counts against the container's memory limit together with the memory of the service itself, so a service that needs more than 192 MiB of its own can be OOM-killed before the tmpfs is full: MongoDB with `memory: 1g` was killed while loading a set that ends at 346 MiB of data and indexes, and ran without being killed with 2 GiB (see [services.md](services.md)); the default of a generic service is 256m. Give the service that loads much data a higher `memory`. That a full Postgres or MySQL data directory ends in "no space" and not in an OOM kill was not tested.
- **PID namespace.** Lease ownership uses a PID, so every estol process that shares one daemon must share a PID namespace. Agents in separate containers or sandboxes that mount the docker socket can have a live lease reaped after two minutes.
- **Symlinks.** `init_sql_files` and `key_paths` are checked as paths only. A symlink inside the repo is followed, also to a file outside it.
- **Warm leases** (the pool) are opt-in and have limits of their own: no compose profiles, no `after_ready`, one estol version per daemon, measured on colima only (its docker tests also pass on an Ubuntu runner). They are in [pool.md](pool.md#limits).
- **Two OS users on one daemon** use separate admission locks (the lock is in each user's state directory), so together they can exceed the cap.
- **Services.** Postgres 16 and MySQL 8.4 images were benchmarked; `postgres:18-alpine`, `mysql:8.0`, `mysql:9`, `mariadb:10.11` and `mariadb:11` passed a smaller check (`bench/image_compat.sh`; `mariadb:11` since v0.4.1, see [limits](services.md#limits)). For services of a compose file see [compose.md](compose.md#limits). Generic services start empty unless the profile gives `snapshot` (tested with MongoDB 7, Elasticsearch 8.17, Kafka 3.9 and Redis).
- **Platforms.** macOS with colima is the setup it was developed and measured on; Linux was checked in CI (see [Requirements and platforms](#requirements-and-platforms)). A daemon on another machine does not work. The loopback check applies to `--host`, the variables, the config file and `DOCKER_HOST`; the endpoint of a docker context is not checked, so a context that points at a remote daemon would make leases there, where their ports are not reachable from your machine.
- **Image licences are yours.** estol pulls and ships no image. The MySQL image is GPL-2. Redis 7.4 and later is under RSALv2 or SSPL (Redis 8 adds AGPLv3 as a third option), and `redis:7-alpine` may be such a version.
- Golden images are rebuilt when the base image id changes. A build container left by a crashed build expires after 45 min and is removed by the next `gc`, `up` or `run`; the named volume of a crashed generic snapshot build is removed by the next `gc` once it has expired.

## Names you will see in docker

estol was called `agentbed` until 2026-12-23. What is stored under the old name keeps it on purpose, so that leases and images made by older binaries stay visible and nothing is orphaned:

- containers `agentbed-<id>-<service>` (builds: `agentbed-build-<key>-<service>`, and for a generic snapshot service its data copy `agentbed-build-<key>-<service>-copy`, and a volume with the build's name); images `agentbed-golden/<profile>/<service>:<key>`;
- compose leases also have networks and volumes named `agentbed-<id>_...`;
- labels `agentbed.*` (leases carry `agentbed.v2.*`; golden images carry `agentbed.golden`, `agentbed.role=golden`);
- the state directory `~/.local/state/agentbed` (`$XDG_STATE_HOME/agentbed`; lock files, and with the pool its claim files, drain markers and `pool-fill.log`; `ESTOL_STATE` moves it) and the colima profile `agentbed` with the socket `~/.colima/agentbed/docker.sock`;
- fallbacks that are still read: `AGENTBED_*` variables after `ESTOL_*`, `.agentbed.json` after `.estol.json`, `~/.config/agentbed/` after `~/.config/estol/`.

To clean up: `estol down --all` removes every lease on the daemon. `estol gc` removes dead leases and old golden images. Golden images are listed with `docker image ls --filter label=agentbed.golden` and removed with `docker rmi REPOSITORY:TAG`. `scripts/vm.sh delete` removes the whole VM. Delete the state directory by hand if you want it gone, but not while a claimed warm lease runs (see [pool.md](pool.md#limits)): `estol down --all` first.

## Notes on the quickstart output

`<home>` stands for the home directory. That setup has a config file that points at a dedicated colima VM (see [Which docker daemon](#which-docker-daemon)). Without one, the line ends with "on the current docker context", or "on docker host X (from DOCKER_HOST)" when that variable is set. If a config file selects another daemon than the one `docker pull` used, pull against that daemon: `estol doctor` prints the exact command. A second run took about 0.6 s in total, and when the command ended nothing was left: 0 leases and 0 containers. The image build, the 2.87 s and the 0.6 s are single observations from the first run on the tested setup. If Docker is not reachable, `run` exits with 125 and says so.

## A trial with coding agents

In one trial, three coding agents were given a task that did not mention estol and were told to read the project's `CLAUDE.md`, which held a similar section; all three used estol for every test run. The runs were short, with at most three leases at once, only Postgres and Redis were involved, and the usual database ports had been made unusable, so a shared database was not an option. It is one trial, not a benchmark.
