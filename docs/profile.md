# estol: writing a profile

This page lists every field of `.estol.json` and every placeholder. For a first profile, start with the [README](../README.md#use-it-in-your-project). How each kind of service is built and started is in [services.md](services.md).

A profile is a JSON file. `estol` looks for `.estol.json` (else `.agentbed.json`) from the current directory up to the git root (outside git: the current directory only), or you pass `--profile FILE`. Paths inside a found profile are relative to the directory that holds it. With `--profile FILE` they are relative to the git root of the current directory (or the current directory outside git). Unknown fields are an error, and a world-writable profile is refused. Run `estol check` after every edit.

## Top-level fields


| field | type | default | required |
|---|---|---|---|
| `name` | string: lowercase letters and digits, single `_` or `-` between them, at most 40 | none | yes |
| `services` | object: service name to service (below). Names: a lowercase letter, then up to 11 lowercase letters or digits. At most 8 services | Postgres `pg` and Redis `redis` | no |
| `compose` | object: `files` and `services`. Takes the services from your compose file; see [compose.md](compose.md) | none | no; not together with `services` or `migrate` |
| `migrate` | list of commands, each a list of strings (no shell) | none | no; needs `key_paths` and a service with a golden image: Postgres, MySQL, or a generic service with `snapshot` |
| `key_paths` | list of files or directories inside the repo (relative, no `..`) | none | yes if `migrate` is set |
| `after_ready` | list of commands, each a list of strings (no shell). They run on your machine in every lease, once its services are ready and before your command, with the lease's environment. A failure ends the run with 125 | none | no |
| `env` | object: variable name to a value with `{placeholders}` | none | no |
| `ports` | integer 0 to 8: free host ports kept for your own servers (`{port0}` ...) | 0 | no |
| `weight_mib` | integer 0 to 65536: the MiB a lease of this profile is budgeted at least. A floor you declare: a lease weighs the largest of this, what its memory limits and the data of its golden images give ([services.md](services.md#containers-labels-limits)) and what earlier leases of the profile peaked at, which estol measures itself; 0 declares nothing. `ESTOL_MAX` switches it off with the rest of the memory budget. An estol without this field (v0.4.3 or older) refuses a profile that has it, even with 0 | 0 | no |
| `pg_image`, `pg_user`, `pg_password`, `pg_database`, `databases`, `init_sql_files`, `pg_args`, `pg_memory` | the older form of one Postgres service `pg` (see below): string, string, string, string, list, list, list, string | as for a Postgres service | no; not together with `services` |
| `redis_image`, `redis_memory` | the older form of the service `redis`: strings; `redis_image` `"none"` means no Redis | as for Redis | no; not together with `services` |

## Service fields

A field that does not apply to the kind is an error.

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
| `ready_timeout` | generic | seconds, 1 to 600. Default 60. Also the time a golden build waits for a service with `snapshot` |
| `snapshot` | generic | absolute path of the data directory in the image. The service gets a golden image of that directory, built once with `migrate` against it, and each lease starts with a copy of it on a tmpfs. A port `0` works too; a path that is not clean (a trailing `/`, `.` or `..`), `/`, or one that a `tmpfs` entry lies in is an error. See [services.md](services.md#generic-services-with-a-snapshot) |

Redis takes only `image` and `memory` (it starts with no persistence and `/data` on tmpfs). For MySQL a user other than `root` is created with all rights on `database` and `databases`; the `root` password is the profile's `password` (default `root`). Defaults of `args`: Postgres `fsync=off`, `synchronous_commit=off`, `full_page_writes=off`, `max_connections=200`, `max_wal_size=256MB`, `shared_buffers=32MB`, `listen_addresses=*`; MySQL no binary log, no performance schema, a 32 MiB buffer pool, doublewrite off, `innodb_flush_log_at_trx_commit=0`, 200 connections.

## Placeholders

Use these in the profile's `env`. `{lease}` is the lease id.

- `{port0}` to `{port7}`, as many as `ports` says.
- Every service: `{NAME_host}` (always `127.0.0.1`), `{NAME_port}`, `{NAME_addr}` (`127.0.0.1:PORT`). With several ports, "port" is the lowest container port.
- Postgres and MySQL also: `{NAME_user}`, `{NAME_password}`, `{NAME_database}`, `{NAME_dsn}`, `{NAME_url}`. For Postgres, `dsn` and `url` are `postgres://user:password@127.0.0.1:PORT/database?sslmode=disable`. For MySQL, `dsn` is the Go form `user:password@tcp(127.0.0.1:PORT)/database` and `url` is `mysql://...`.
- Generic services also: `{NAME_PORTNAME_port}` and `{NAME_PORTNAME_addr}` for each entry of `ports`.
- Services of a compose file: `{NAME_<container port>_port}` and `_addr`, and `{project}`; see [compose.md](compose.md).
- Inside a generic service's own `env`, `command` and `ready_cmd`: `{self_host}` and `{self_PORTNAME_port}`. Use them with a port declared as `0` for software that must know its published address (see `kafka.json`).

Each `{name}` in an `env` value is replaced once. There is no nesting, no shell and no `$VAR`. An unknown name is an error when the profile loads. `migrate` commands get the same `env` table against the build container, where `{lease}` is `build`, the Postgres and MySQL values are set, and the other services and all `{portN}` are empty. A `migrate` command is an argument list run on the host in the repo directory, with your environment plus that table, once per golden build, with a 15 minute limit. estol prints each one before it runs it. `key_paths` (and the `init_sql_files`) decide when a golden image is rebuilt: list every file the migrations read.

## The older form

Without `services`, the fields listed in the table (`pg_*`, `databases`, `init_sql_files`, `redis_*`) describe the services `pg` (Postgres) and `redis`. They cannot be mixed with `services`. A profile with only a `name` therefore means Postgres 16 plus Redis 7 with the defaults above.

## Examples in `examples/`

- `quickstart/`: Postgres with a `schema.sql`, plus Redis. Used in the [quickstart](../README.md#quickstart).
- `postgres-redis.json`: the older `pg_*` form (one Postgres, one Redis) with two reserved ports. It needs only the `postgres:16-alpine` and `redis:7-alpine` images.
- `migrations.json`: a template for a service whose schema comes from migration files in a `migrations/` directory, applied on the host by the [`migrate`](https://github.com/golang-migrate/migrate) CLI (which must be installed). `estol check` accepts it; the migrate step itself was not run here.
- `generic-stack.json`: MySQL, Redis and memcached; it needs only the `mysql:8.4`, `redis:7-alpine` and `memcached:alpine` images. A Docker test runs MySQL, Postgres and a generic memcached service together; the file itself was not run as it is.
- `compose/`: a compose file with fixed ports, a named volume and a job, and the profile that runs it. It needs `postgres:16-alpine` and `redis:7-alpine`.
- `race/`: a coupon that two customers redeem at the same moment, with and without the lock, and a script for one try. It needs `postgres:16-alpine`. See [benchmarks.md](benchmarks.md#repeating-a-race-and-why-a-lease-is-not-a-load-test).
- `kafka.json`: one Kafka 3.9 node as a generic service on a port estol picks. It starts empty. A Kafka lease like this one came up in 3.26 s median [2.13..3.27] (n=3) on the tested setup.
- `kafka-snapshot/`: the Kafka node of `kafka.json` with a `snapshot` of its data directory (`KAFKA_LOG_DIRS` points at it) and a `fixtures/seed.sh` that makes a topic of 1000 records in the golden image, through a throwaway client container of the same image. It needs `apache/kafka:3.9.0`. The port is still `0`: every lease gets an address of its own.
- `mongo-snapshot.json`: MongoDB 7 with a `snapshot` of `/data/db`, loaded by a `migrate` command that runs `mongosh` in a throwaway `mongo:7` container on the docker host's network from `fixtures/seed.js` (a file you write: it is in `key_paths`, so a change to it builds a new golden image). The numbers of a profile of this shape are in [services.md](services.md#generic-services-with-a-snapshot). It needs `docker` on the host that estol uses, and that command assumes it talks to the same daemon as estol.
