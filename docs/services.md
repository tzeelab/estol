# estol: services

A lease is a set of **services**. Kinds: `postgres`, `mysql`, `redis`, `generic`. This page is the reference for the profile fields, the placeholders, the golden images, the labels and the limits. The big picture is in [design.md](design.md), a plain list of the profile fields in [profile.md](profile.md), the commands in [usage.md](usage.md), the measurements of whole test runs in [benchmarks.md](benchmarks.md).

The profile file is `.estol.json`; `.agentbed.json` is still found when there is no `.estol.json` (the tool was called `agentbed` until 2026-12-23, and docker labels, image names and container names keep that name: `agentbed.*`, `agentbed-golden/`, `agentbed-<id>-<service>`). Paths in a profile (`init_sql_files`, `key_paths`) are relative to the repository directory: the directory that holds the profile when it is found by the upward search, the git root of the current directory when `--profile FILE` is used. They may not be absolute or leave that directory.

## Profile

```json
{
  "name": "shop",
  "ports": 1,
  "services": {
    "db":    {"kind": "mysql", "database": "shop", "databases": ["shop_e2e"], "init_sql_files": ["db/schema.sql"]},
    "pg":    {"kind": "postgres"},
    "cache": {"kind": "redis"},
    "mail":  {"kind": "generic", "image": "axllent/mailpit:latest", "ports": {"smtp": 1025, "http": 8025}, "ready_port": "http"}
  },
  "migrate": [["make", "migrate"]], "key_paths": ["db", "migrations"],
  "env": {"DB_DSN": "{db_dsn}", "PG_PORT": "{pg_port}", "REDIS_ADDR": "{cache_addr}", "SMTP": "{mail_smtp_addr}", "HTTP_PORT": "{port0}"}
}
```

`estol check [--profile FILE]` reads the profile without docker and prints the services, every valid placeholder and the env a lease would get with sample ports. Run it first when you write a profile.

Rules that `check` and every other command enforce:

- Unknown fields are errors (the JSON decoder names the field only). So is a field that does not apply to the kind (`user` on a redis service), a missing `kind`, a generic service with no `image`, several ports without a `ready_port` or `ready_cmd`, a bad image reference, a bad tmpfs path, and a profile that uses `{port3}` with `"ports": 2`. Errors about a service name it.
- Profile name: lower-case letters, digits, `_` and `-`, at most 40 characters. `ports`: 0 to 8.
- Service names: `[a-z][a-z0-9]{0,11}`, at most 8 per profile. Ports of a generic service: 1 to 4, written `name: container port`; port names follow the same rule as service names, so `{<service>_<port>_port}` is unambiguous.
- `memory`: a number followed by `m` or `g` (`512m`, `1g`). `ready_timeout`: 1 to 600 seconds.
- SQL services: `database`, `databases`, `user` and `password` use only letters, digits, `_`, `.` and `-` (up to 60 characters), because they go into URLs and shell lines unescaped. A MySQL user name has at most 32 characters.
- `migrate` needs `key_paths` (otherwise a stale golden image would be reused for ever) and at least one postgres or mysql service. A profile file that is world-writable is refused, and so is a profile found by searching upwards when it, its symlink or its directory belongs to neither you nor root, or when that directory is world-writable (use `--profile FILE` for a file you have read), because its `migrate` commands run on the machine.

### Kinds

| kind | state | what a lease container is | fields (defaults) |
|---|---|---|---|
| `postgres` | snapshot | the image's `postgres`, its data directory on a tmpfs filled from the golden image | `image` (`postgres:16-alpine`), `user` (`admin`), `password` (`admin`), `database` (`test-db`), `databases`, `init_sql_files`, `args`, `memory` (`768m`) |
| `mysql` | snapshot | the image's `mysqld`, same scheme | `image` (`mysql:8.4`), `user` (`root`), `password` (`root`), `database` (`test`), `databases`, `init_sql_files`, `args`, `memory` (`512m`) |
| `redis` | none | `redis-server --save "" --appendonly no`, tmpfs `/data`; ready when `redis-cli ping` answers | `image` (`redis:7-alpine`), `memory` (`128m`) |
| `generic` | none | any image, started as it is | `image` (required), `ports`, `env`, `command` (arguments after the image: its CMD, the entrypoint is kept), `tmpfs`, `ready_port` or `ready_cmd`, `ready_timeout` (60 s), `memory` (`256m`) |

Default `args` of `postgres`: `-c fsync=off -c synchronous_commit=off -c full_page_writes=off -c max_connections=200 -c max_wal_size=256MB -c listen_addresses=* -c shared_buffers=32MB`. Default `args` of `mysql`: `--skip-log-bin --performance-schema=OFF --loose-innodb-redo-log-capacity=8388608 --innodb-buffer-pool-size=33554432 --innodb-doublewrite=OFF --innodb-flush-log-at-trx-commit=0 --loose-mysqlx=OFF --max-connections=200`. `args` replace these defaults, they are not added to them.

Every lease container also gets `--pids-limit 512` (128 for redis) and `--memory` from `memory`.

A generic service starts empty and its data is gone with the lease. One that must start with data does not fit this kind.

A generic service that must put its own published address in its configuration (Kafka's advertised listener) declares that port as `0`. estol then picks a free host port, publishes the container port on that same number (`-p 127.0.0.1:P:P`), and the service's `env`, `command` and `ready_cmd` can use `{self_host}` and `{self_<portname>_port}`. A different `{self_...}` name is an error at load; other braces, such as JSON in an argument, are left alone. The first port of a service is the one with the lowest number the profile gives, and `0` sorts first. Picked ports are checked free at the moment they are chosen, like the `ports` reserved for the agent. See `examples/kafka.json`.

A service's `env` names may contain dots (Elasticsearch settings).

### Placeholders

These are the values of the profile's `env`. The `migrate` commands run with that env; their argument lists are not expanded.

Per service `S`:

- `{S_host}` (always `127.0.0.1`), `{S_port}` and `{S_addr}` (`127.0.0.1:port`) for the service's first container port (lowest number);
- SQL kinds also `{S_user}`, `{S_password}`, `{S_database}`, `{S_dsn}` and `{S_url}`. For postgres both `dsn` and `url` are `postgres://u:p@h:port/db?sslmode=disable`. For mysql `dsn` is the Go driver form `u:p@tcp(h:port)/db` and `url` is `mysql://u:p@h:port/db`;
- generic services also `{S_<portname>_port}` and `{S_<portname>_addr}`.

Plus `{lease}` and `{port0}` to `{port7}`: host ports reserved for the agent's own servers (`ports`).

Every command run by `estol run`, and every `export` line of `estol up`, gets:

- `ESTOL_LEASE` and `ESTOL_PORT<i>`;
- per service: `ESTOL_<S>_PORT`, `ESTOL_<S>_ADDR`, `ESTOL_<S>_DSN` (SQL kinds) and `ESTOL_<S>_<PORTNAME>_PORT` and `_ADDR` (generic), with the service name in upper case: for services named `pg` and `redis` they are `ESTOL_PG_PORT`, `ESTOL_PG_DSN`, `ESTOL_REDIS_ADDR` and so on;
- every one of these also under its old name, `AGENTBED_LEASE`, `AGENTBED_PG_PORT`, ...;
- for `estol run` only, when estol was told which docker daemon to use (`--host`, `--context`, their variables or the config file), `ESTOL_DOCKER_HOST` or `ESTOL_CONTEXT` (and the `AGENTBED_` twin), so that a nested `estol run` uses the same daemon. `DOCKER_HOST` and `DOCKER_CONTEXT` are not set: a command that calls docker itself still uses the current docker context. Pass `docker --host "$ESTOL_DOCKER_HOST"` when it must use the daemon of the lease.

During the golden build the placeholders of services without a snapshot, and all `{portN}`, are empty (known but blank): those services and ports do not exist yet.

### Older fields

`pg_image`, `redis_image` (`"none"` for no redis), `pg_user`, `pg_password`, `pg_database`, `databases`, `init_sql_files`, `pg_args`, `pg_memory` and `redis_memory` become the services `pg` (postgres) and `redis` (redis). Mixing them with `services` is an error. `up --json` keeps `pg_port` and `redis_port` (the ports of the services named `pg` and `redis`, else 0) and adds `services`: `{name: {kind, port, addr, dsn, ports}}` (`dsn` only for SQL kinds, `ports` only for generic services).

## Golden images

There is one set of images per profile state. Every snapshot service (postgres, mysql) gets an image `agentbed-golden/<profile>/<service>:<key12>`. The key hashes the snapshot services' settings, `migrate`, `env`, the contents of the files under `key_paths` and `init_sql_files`, and the ids of the snapshot services' base images (not the images of redis or generic services).

A set is one unit: estol finds it only when every tag exists, and builds the whole set otherwise. The build runs one container per snapshot service (memory limit 1 GiB, named `agentbed-build-<key12>-<service>`, label `agentbed.role=build` and an expiry 45 minutes ahead), all started together, so a `migrate` command sees every database at once. Then:

1. wait for each engine (up to 90 s), create `databases`, run `init_sql_files`;
2. run each `migrate` command on the host in the repository directory, with the placeholder env (15 minutes at most). estol prints each command before it runs it;
3. stop every container with a 60 s grace period and check each one: a data directory is committed only if the engine exited with code 0 and was not OOM-killed;
4. `docker commit` with the labels `agentbed.role=golden`, `agentbed.golden`, `agentbed.profile`, `agentbed.service` and `agentbed.uid` (uid:gid of the engine's user, read from the container).

The engine's data directory is moved to `/golden` (`PGDATA=/golden`, `mysqld --datadir=/golden`), a path for which the base image declares no `VOLUME`, so `docker commit` keeps it. A lease copies it onto a tmpfs owned by that uid:gid (`cp -a /golden/. DIR/ && exec postgres|mysqld ...`).

Postgres: `database` is created by the image, each of `databases` with `CREATE DATABASE`. Init files run through `psql -f -` with `ON_ERROR_STOP`.

MySQL accounts: `root` always has the profile's `password` and may connect from any host (the official image's `root@%`). A `user` other than `root` is created with `ALL PRIVILEGES` on `database` and on each of `databases`. Databases are created at build with `CREATE DATABASE IF NOT EXISTS`. Init files run through the `mysql` client over TCP as root, in `database`, with `utf8mb4`, and stop at the first error. A MySQL service counts as ready when a TCP login runs `SELECT 1`: the image's temporary server during the first start has no TCP and no password, so it never passes that.

Every path an image declares as `VOLUME` gets a tmpfs unless the profile or the engine already mounts one there, so no lease creates an anonymous volume. Containers are also removed with `rm -f -v`. The tmpfs of a data directory is the service's `memory` minus 192 MiB (at least 128 MiB).

`estol gc` keeps the newest 5 sets per profile (`--keep-golden N`) and removes older sets once they are over a day old, and dangling golden images over a day old. Images of the earlier single-image scheme (`agentbed-golden/<profile>:<key>`) are removed once a day old, whatever their number. Nothing prunes automatically.

## Containers, labels, limits

Every container of a lease is named `agentbed-<id>-<service>` (`<id>` is 8 hex characters) and carries the labels `agentbed.v2.lease`, `.service`, `.services` (every service name of the lease), `.profile`, `.created`, `.expires` (unix seconds), `.owner` (pid of the `estol run` process, 0 for `up`) and `.ports`, and `agentbed.role=svc`. The last one overrides the `agentbed.role=build` that a golden image inherits from its build container.

The reaper treats a lease as dead when its TTL has passed and its owner process is gone or absent, when its owner process is gone, or when a service named in `.services` has no container or is not running. The last two apply only after a 2-minute guard for young leases. The reason names the service ("its mail is exited"). A live owner keeps a lease past its TTL for at most one more day.

Leases made by the earliest versions of the tool, before services existed (containers named `pg` and `redis`, labels `agentbed.lease`, `agentbed.role` with the value `pg` or `redis`), are still listed and reaped.

Containers start one after another under the admission lock. Then readiness is awaited for all services at once and the first failure stops the others. The probe is `pg_isready` for postgres, the TCP login above for mysql, `ready_cmd` (run with `docker exec`, ready when it exits 0) if the generic service has one, else a TCP connection to `ready_port` (or the first port) that is not dropped at once. It runs every 50 ms for the first second, every 250 ms until 5 s, then every 500 ms. Leases use `docker run --pull never`: missing images are reported together, with the pull command for the chosen daemon, before anything starts. The error of a service that does not start names the service and its container, says whether it was OOM-killed and with which exit code, and shows the last 15 log lines.

The lease limit without `ESTOL_MAX` (or the old `AGENTBED_MAX`) is `(VM MiB - 600) / weight`, between 1 and 12. The weight is 400 MiB for Postgres 768m + Redis 128m (896 MiB of memory limits), scaled up with the sum of the profile's service memory limits, and never below 400. `doctor` prints the resulting limit for the connected VM and the profile; `check` prints the weight.

## Measured: one lease of each kind

Machine: Apple M4 Pro, 24 GB, dedicated colima VM (4 CPU, 6 GiB, docker 29.5.2, Ubuntu 24.04), n=5 serial, `bench/services_bench.sh`. Lease ready is the time of `up` until every service answers. Values are median [min..max].

| service | golden build (once per migration set) | lease ready | idle memory | data directory |
|---|---|---|---|---|
| postgres (a small test schema) | 2.7 s | 0.41 s [0.30..0.44] | 70 MiB | 46 MiB used of 576 |
| mysql 8.4 (one table) | 8.3 s | 0.56 s [0.56..0.60] | 240 MiB | 98 MiB used of 320 |
| redis | none | 0.25 s [0.23..0.26] | 3 MiB | |
| memcached (generic) | none | 0.43 s [0.42..0.44] | 2 MiB | |
| all four in one profile | 9.3 s | 0.95 s [0.93..1.03] | 70 + 240 + 3 + 2 MiB | |

A second run of the same script the same day (n=3) gave 0.29 s [0.28..0.34] for the Postgres lease against 0.41 s above. That is two clusters, not noise around one value; the cause was not looked into. A MySQL service holds about 240 MiB at idle, 98 MiB of it the data directory in memory, so a lease with MySQL costs more than one with Postgres only. The docker tests run MySQL, Postgres and a generic service in one profile.

### Against a fresh container per run

The same VM, n=5 serial, `bench/fresh_baseline.sh`: time from `docker run` of the stock image to ready, which is what a harness that starts a container per run pays before any migration.

| service | stock container to ready | estol lease | note |
|---|---|---|---|
| postgres | 0.73 s [0.73..0.77] | 0.41 s [0.30..0.44] | the stock database is still empty: migrations come on top, once per run; the golden build pays them once per migration set |
| mysql 8.4 | 4.21 s [4.19..4.27] | 0.56 s [0.56..0.60] | about 7.5 times faster; also empty |
| redis | 0.13 s [0.12..0.14] | 0.25 s [0.23..0.26] | slower, about 2 times, by 0.12 s. There is nothing to snapshot. Before `docker run` estol checks the images, takes the admission lock, picks ports and sets labels; which of these costs the 0.12 s was not isolated |

Comparisons with a shared compose file and a template database on real test runs are in [benchmarks.md](benchmarks.md).

### Messaging, document and search services (as generic)

`EXT=1 bench/services_bench.sh 3`: same VM, n=3 serial, `up` until ready. Memory limits in the profiles: Kafka 1 GiB, RabbitMQ 512 MiB, MongoDB 1 GiB, Elasticsearch 1536 MiB.

| service | image | lease ready | idle memory | note |
|---|---|---|---|---|
| Kafka (KRaft, one broker) | `apache/kafka:3.9.0` | 3.26 s [2.13..3.27] | 271 MiB (heap capped at 400 MB) | port `0` and `{self_main_port}`: `examples/kafka.json`. `TestDockerKafkaAdvertisesItsPublishedPort` creates a topic on each of two leases through the published address with a client that sees only `127.0.0.1:port`; neither lease sees the other's topic |
| RabbitMQ | `rabbitmq:alpine` | 2.24 s [2.24..2.24] | 117 MiB | ready is the port only; `rabbitmqctl` calls right after it worked |
| MongoDB 7 | `mongo:7` | 0.75 s [0.73..0.75] | 372 MiB | `--wiredTigerCacheSizeGB 0.25`; ready is the port only |
| Elasticsearch 8.17 | `docker.elastic.co/elasticsearch/elasticsearch:8.17.0` | 6.03 s [6.02..6.62] | 682 MiB (heap 256 to 512 MB) | single node, security off; `ready_cmd` checks the cluster health |

RabbitMQ, MongoDB and Elasticsearch were each run as two leases at once with a marker written in each (a vhost, a document, an index); each lease saw only its own. All four start empty: what a test needs in them, it creates.

An early version of these profiles gave RabbitMQ and MongoDB a `ready_cmd` (`rabbitmq-diagnostics`, `mongosh`) that `docker exec` ran every 50 ms. RabbitMQ then exited with code 1 during boot and MongoDB was OOM-killed at a 512 MiB limit. A RabbitMQ started by hand without a probe at the same limit ran, so the probe is the likely cause. Several things changed together afterwards (no `ready_cmd`, MongoDB at 1 GiB with a 0.25 GB cache, a slower probe), so which one mattered was not isolated. The probe now backs off as described above.

## Limits

- MariaDB and other MySQL-compatible images, MySQL 8.0 and 9, and Postgres 18 images (another data directory layout) are untested. The `loose-` prefix on some MySQL defaults makes a server that lacks the option (before 8.0.30) ignore it instead of stopping; MySQL 8.0 is still untested, so do not rely on it.
- There is no snapshot for generic services (MongoDB, ClickHouse, Kafka and the like start empty). Topics, indexes and documents are created by the tests. `migrate` commands run only during the golden build, when generic services do not exist yet, so they cannot seed them. There is no hook that runs after a generic service is ready.
- No ordering between services, and no services shared between leases.
- Per-service tuning goes only through `args` (SQL kinds) and `env`, `command` and `tmpfs` (generic).
- `estol check` does not start containers: it checks the profile and prints sample values, not whether an image starts.
- Platforms: the numbers above come from macOS on Apple Silicon with a colima VM. Other setups are described in [design.md](design.md), section 3.
