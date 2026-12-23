# estol: design

estol gives each AI agent or test run its own isolated docker containers (Postgres, MySQL, Redis, any image) on free `127.0.0.1` ports, so many runs can use one machine at once and nothing is left behind when a run dies. The commands and flags are in [usage.md](usage.md), the profile fields in [profile.md](profile.md) and [services.md](services.md), the measurements in [benchmarks.md](benchmarks.md).

The tool was called `agentbed` until 2026-12-23. Stored names keep the old name on purpose, because a label cannot be changed on a running container or in an image: docker labels `agentbed.*`, the image repository `agentbed-golden/`, container names `agentbed-<id>-<service>`, the colima profile `agentbed`, the state directory. Settings are read from `ESTOL_*` first and from `AGENTBED_*` second, and the profile file `.agentbed.json` is still found when there is no `.estol.json`.

## 1. Why

Several agents that run one repository's integration or e2e tests on one machine collide on what the tests fix in advance: host ports and container names in a shared compose file, and databases that the tests create, drop or truncate under their own names. A Postgres shared by the agents is therefore unsafe, and each run needs its own instances and its own ports.

## 2. Design

**One lease = the services of the profile (Postgres, MySQL, Redis, generic containers) + N free host ports.** Postgres and MySQL start from a *golden* image whose data directory is already migrated.

- *Golden image.* Built once per profile and migration set and cached under a key: a hash of the settings of the Postgres and MySQL services, the `migrate` commands, the `env`, the contents of the files under `key_paths` and `init_sql_files`, and the ids of the base images. The build starts the engine with its data directory moved to `/golden`, creates the databases, runs the `init_sql_files` and the host-side `migrate` commands against it, stops it cleanly and runs `docker commit`. Every agent that shares a migration set shares one golden image. A branch with new migrations builds its own on first use; one build runs at a time per key and the others wait. A failed build is not remembered: each waiting run repeats it in turn. Details: [services.md](services.md), "Golden images".
- *Lease.* One `docker run` per service. For Postgres and MySQL the data directory is a tmpfs, filled with `cp -a /golden/. DIR/` before the engine starts (Postgres runs with `fsync=off` and similar settings by default). Ports are published on `127.0.0.1` with a docker-chosen host port. The tmpfs is sized under the memory limit (limit minus 192 MiB, at least 128 MiB), so a full database ends in a disk-full error and not in an out-of-memory kill. The uid of the engine's user is read from the image at build time (the docker tests cover an Alpine image, uid 70, and a Debian image, uid 999). Leases never pull images: `docker run --pull never`, and missing images are reported together with the pull command.
- *Ports for the agent's own servers* (`ports` in the profile, 0 to 8) come from a random range, 41000 to 48999. Each is checked free on both `127.0.0.1` and the wildcard address (a loopback bind succeeds beside a wildcard listener on macOS) and is never a port that another lease already holds.
- *State lives in docker labels*, so there is no database or state file to corrupt. Every container of a lease carries `agentbed.v2.lease`, `.service`, `.services` (all service names of the lease), `.profile`, `.created`, `.expires`, `.owner` (the pid of the `estol run` process, 0 for `up`), `.ports` (the reserved host ports), and `agentbed.role=svc`. Admission control (the lease limit, port choice, container start) runs under one file lock.
- *Cleanup.* `estol run` releases its lease when the command ends and on SIGINT, SIGTERM and SIGHUP, also while it is still waiting for a build, a lock or a free slot. Every lease has a TTL (default 2 h, `--ttl` up to 720 h). `up`, a waiting `up` or `run --wait`, and `gc` reap a lease when
  - its TTL has passed and its owner process is gone, or it has no owner (an `up` lease);
  - its owner process is gone (after a 2-minute guard for young leases);
  - a service container of the lease is missing or not running (same guard).

  A live owner keeps its lease past the TTL, so a long test run is not cut off, but for at most one more day. Containers are removed with `rm -f -v`, and a tmpfs is mounted on every path an image declares as `VOLUME`, so no anonymous volume is created.
- *Interface for agents.* `estol run -- COMMAND` leases, exports the environment, runs the command, releases, and returns the command's exit code (125 means estol itself failed). A nested `estol run` reuses the outer lease: `ESTOL_LEASE` is checked against docker, and a value that names no live lease of the same profile (for example from an old `eval $(estol up)`) is ignored with a warning and a new lease is made. If the lease dies during a failing run, estol prints `LEASE ... LOST`, so an agent does not debug code for an infrastructure problem. `up --json` and `down` are for tools that cannot wrap a command.
- *Profile.* `.estol.json` is searched from the current directory upwards and never past the git root, so a worktree inside another checkout does not pick up the outer profile. With `--profile FILE` the repository is the git root of the current directory. The profile maps lease values to the environment variable names that the repository's own tests already read. `migrate` requires `key_paths`, otherwise a stale golden image would be reused for ever.
- *Services that must know their own published port* (Kafka's advertised listener) are supported: a generic service declares that port as `0`, estol picks a free host port, publishes the container port on the same number, and the service's `env`, `command` and `ready_cmd` can use `{self_host}` and `{self_<port>_port}`. See [services.md](services.md) and `examples/kafka.json`.

## 3. Limits

- estol is not a CI system and not a scheduler across machines. The docker daemon must run on the same machine: ports are published on its `127.0.0.1` and the lease owner is a local pid.
- Platforms. Tested: macOS on Apple Silicon (M4 Pro, 24 GB) with a dedicated colima VM (4 CPU, 6 GiB, 20 GiB disk, Ubuntu guest, docker 29.x). Checked once in CI: Linux with native docker (the docker-backed tests passed on an Ubuntu runner, four heavy-service tests skipped). Untested: Docker Desktop, OrbStack, Intel Macs. The release script cross-builds for linux/amd64, linux/arm64, darwin/amd64 and darwin/arm64. Windows is not supported; use WSL2.
- Services: Postgres, MySQL 8.4, Redis and generic containers (any image, empty at start), declared per profile; see [services.md](services.md). Not built: a snapshot for generic services (Elasticsearch, Kafka, MongoDB start empty). MariaDB, MySQL 8.0 and 9, and Postgres 18 images are untested.
- Isolation is per instance. Runs on the same machine still share CPU, disk and the docker VM's memory. Measured on a private Go service with 59 migrations (Postgres 768m + Redis 128m per lease, 4 CPU / 6 GiB colima VM; Postgres was at `shared_buffers=128MB` then, the default is now 32MB and these figures were not repeated):
  - an idle lease: Postgres 91 MiB and Redis about 3 MiB (8 leases at once: 727 MiB and 26 MiB in total, `bench/lease_bench.sh`);
  - the peak of one lease running one test group alone: 295 to 303 MiB for one group and 470 to 472 MiB for another (3 runs each, `bench/lease_mem.sh`);
  - ten concurrent runs of a mix of three groups, 3 rounds: the VM used 3.1 GiB at the peak (3102 to 3143 MiB, 422 to 442 MiB before) and the lowest available memory was 2767 MiB (`bench/scale.sh`).
- Without `ESTOL_MAX` the lease limit is `(VM MiB - 600) / weight`, between 1 and 12. The weight is 400 MiB for the shape above (limits of 896 MiB) and grows with the sum of the memory limits of the profile's services. The numbers 400 and 600 are rules of thumb taken from the measurements above, not guarantees. A 2 GiB VM gets a limit of 3 and the error for a fourth lease says so (`--wait` queues instead). The limit counts the VM's total memory, not what its other containers already use: on a VM that also runs other containers, set `ESTOL_MAX` lower.
- A host port chosen for an agent's server could be taken by an unrelated process between the choice and its use: it is checked at choice time only.
- Without a terminal (agents, CI) the command run by `estol run` gets its own process group: INT, TERM and HUP reach the whole tree (`sh -c 'go test | tee'`), and what it leaves running is killed when it exits. If estol itself is SIGKILLed that group keeps running and its lease is reaped later (estol sets no parent-death signal). At a terminal the command stays in the caller's group so it can read the terminal.
- A profile's `migrate` commands run on the host with the rights of whoever runs estol, like the repository's own task runner. estol logs each one before running it, refuses a world-writable profile, refuses a profile found by searching upwards when it, its symlink or its directory belongs to neither you nor root or the directory is world-writable, and searches parent directories only up to the git root. There is no approval step: whoever can edit `.estol.json` in a checkout can already edit that checkout's build files and tests.
- Lock files live in `ESTOL_STATE` (default `$XDG_STATE_HOME/agentbed`, else `~/.local/state/agentbed`). All runs that share a docker daemon must share that directory (the same user does by default); two state directories on one daemon would not exclude each other.
- `gc` removes golden images that are over 24 hours old beyond the newest 5 per profile (`--keep-golden N` changes the 5); nothing prunes automatically.
- Anyone who can run `estol down ID` can remove any lease (same user, same machine, no secrets involved).
- Tests that need external systems that cannot run in a container (a third-party API, a real mail provider) are out of scope.

## 4. What exists and what was checked

Commands: `run`, `up`, `down`, `ls`, `gc`, `golden`, `doctor`, `check`, `version`.

Tests: `go test ./...` runs the logic tests without docker. `go test -tags docker -timeout 15m ./...` runs real containers: six parallel leases that must not see each other's data, capacity wait and reaping, a Debian image with another uid, a `run` with nesting and cleanup, process-tree kill and a lost lease, MySQL, Postgres and a generic service in one profile, a generic service that never starts, Kafka advertising its picked port, and RabbitMQ, MongoDB and Elasticsearch as generic services.

Measured with the scripts in `bench/` (a private Go service with 59 migrations; Postgres + Redis profile; 4 CPU / 6 GiB colima VM):

- Lease ready, one at a time: median 0.45 s, range 0.43 to 0.65 s (n=5). Eight leases at once: all ready after 2.97 s (per lease: median 1.58 s, 0.64 to 2.84 s). Source: `bench/lease_bench.sh`.
- Ten concurrent test runs (a mix of three test groups), 3 rounds: 97.6, 99.7 and 99.7 s per round, against about 460 s for the same ten runs one after another (the sum of their times alone: 4 x 59.3 s, 3 x 70.5 s, 3 x 3.8 s). In every round all ten runs had the same PASS/FAIL set and exit code as their single-lease baseline, and no lease or container was left behind. Source: `bench/scale.sh`.
- The VM stopped and started under four leases: while it is down, `estol run` and `estol ls` fail at once with exit code 125 and say docker cannot be reached. After the restart the four leases show as `exited` and `gc` removes them, a `run` that was in progress keeps its command's exit code and prints `LEASE ... LOST`, a new lease works, and nothing is left in the daemon, volumes included. Source: `bench/restart.sh`.

Comparisons with a shared compose file, a template database and a fresh container per run are in [benchmarks.md](benchmarks.md).

Not checked: any platform other than the one named in section 3, and a run of a whole private test suite (only groups of it were run).
