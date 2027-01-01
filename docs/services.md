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
- `migrate` needs `key_paths` (otherwise a stale golden image would be reused for ever) and at least one service with a golden image (postgres, mysql, or generic with `snapshot`). A profile file that is world-writable is refused, and so is a profile found by searching upwards when it, its symlink or its directory belongs to neither you nor root, or when that directory is world-writable (use `--profile FILE` for a file you have read), because its `migrate` commands run on the machine.

### Kinds

| kind | state | what a lease container is | fields (defaults) |
|---|---|---|---|
| `postgres` | snapshot | the image's `postgres`, its data directory on a tmpfs filled from the golden image | `image` (`postgres:16-alpine`), `user` (`admin`), `password` (`admin`), `database` (`test-db`), `databases`, `init_sql_files`, `args`, `memory` (`768m`) |
| `mysql` | snapshot | the image's `mysqld` (or `mariadbd` where it has no `mysqld`), same scheme | `image` (`mysql:8.4`), `user` (`root`), `password` (`root`), `database` (`test`), `databases`, `init_sql_files`, `args`, `memory` (`512m`) |
| `redis` | none | `redis-server --save "" --appendonly no`, tmpfs `/data`; ready when `redis-cli ping` answers | `image` (`redis:7-alpine`), `memory` (`128m`) |
| `generic` | none, or snapshot | any image, started as it is; with `snapshot`, its data directory on a tmpfs filled from a golden image | `image` (required), `ports`, `env`, `command` (arguments after the image: its CMD, the entrypoint is kept), `tmpfs`, `ready_port` or `ready_cmd`, `ready_timeout` (60 s), `memory` (`256m`), `snapshot` |

Default `args` of `postgres`: `-c fsync=off -c synchronous_commit=off -c full_page_writes=off -c max_connections=200 -c max_wal_size=256MB -c listen_addresses=* -c shared_buffers=32MB`. Default `args` of `mysql`: `--skip-log-bin --performance-schema=OFF --loose-innodb-redo-log-capacity=8388608 --innodb-buffer-pool-size=33554432 --innodb-doublewrite=OFF --innodb-flush-log-at-trx-commit=0 --loose-mysqlx=OFF --max-connections=200`. `args` replace these defaults, they are not added to them.

Every lease container also gets `--pids-limit 512` (128 for redis) and `--memory` from `memory`.

Every service container that estol starts for a lease (the `services` form and the older `pg_*` form alike) also runs under docker's own init (`docker run --init`: docker-init, which is tini, is PID 1 and starts the service as its child). It reaps the processes that a `docker exec` or an orphan leaves behind, which a service as PID 1 does not always do (the Redis and Kafka images do not), and it keeps a Postgres postmaster from restarting the whole server when an orphan that it adopted dies by a signal or exits with a status other than 0 or 1 (seen with PostgreSQL 16). `docker stop` still reaches the service: the init passes the signal on. The containers of a compose profile are made by `docker compose` and run under an init only if the compose file says `init: true` for the service. The daemon's host needs `docker-init` (Docker Engine installs it); without it a lease container does not start and `estol up` prints the daemon's message (`exec: "docker-init": executable file not found`), after the golden build, which does not need it. Elasticsearch's own tini logs one warning at start under it, and the image works. An image whose entrypoint insists on being PID 1 (s6-overlay and systemd-style images check this) may refuse to start, and there is no switch to turn the init off for one service. A lease or a warm lease that an older estol made keeps running without it; a reset makes the services that have a golden image again, with it. The containers of an `estol golden` build do not run under the init.

A generic service starts empty and its data is gone with the lease, unless the profile names its data directory with `snapshot` ([below](#generic-services-with-a-snapshot)).

A generic service that must put its own published address in its configuration (Kafka's advertised listener) declares that port as `0`. estol then picks a free host port, publishes the container port on that same number (`-p 127.0.0.1:P:P`), and the service's `env`, `command` and `ready_cmd` can use `{self_host}` and `{self_<portname>_port}`. Such a service can have a snapshot too, since v0.4.0 ([below](#generic-services-with-a-snapshot)). A different `{self_...}` name is an error at load; other braces, such as JSON in an argument, are left alone. The first port of a service is the one with the lowest number the profile gives, and `0` sorts first. Picked ports are checked free at the moment they are chosen, like the `ports` reserved for the agent. See `examples/kafka.json`.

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

There is one set of images per profile state. Every snapshot service (postgres, mysql, and generic services with `snapshot`) gets an image `agentbed-golden/<profile>/<service>:<key12>`. The key hashes the snapshot services' settings, `migrate`, `env`, the contents of the files under `key_paths` and `init_sql_files`, and the ids of the snapshot services' base images (not the images of redis or of generic services without `snapshot`).

A set is one unit: estol finds it only when every tag exists, and builds the whole set otherwise. The build runs one container per snapshot service (memory limit 1 GiB, or the service's own `memory` for a generic one; named `agentbed-build-<key12>-<service>`, label `agentbed.role=build` and an expiry 45 minutes ahead), all started together, so a `migrate` command sees every database at once. Then:

1. wait for each engine (up to 90 s), create `databases`, run `init_sql_files`;
2. run each `migrate` command on the host in the repository directory, with the placeholder env (15 minutes at most). estol prints each command before it runs it;
3. stop every container with a 60 s grace period and check each one: a data directory is committed only if the engine exited with code 0 and was not OOM-killed;
4. `docker commit` with the labels `agentbed.role=golden`, `agentbed.golden`, `agentbed.profile`, `agentbed.service` and `agentbed.uid` (uid:gid of the engine's user, read from the container), and `agentbed.data_mib` (the size of the data in MiB, when it could be read; for a SQL service it is read before the service stops).

The data directory of Postgres and MySQL is moved to `/golden` (`PGDATA=/golden`, `mysqld --datadir=/golden`), a path for which the base image declares no `VOLUME`, so `docker commit` keeps it. A lease copies it onto a tmpfs owned by that uid:gid (`cp -a /golden/. DIR/ && exec postgres|mysqld ...`).

Postgres: `database` is created by the image, each of `databases` with `CREATE DATABASE`. Init files run through `psql -f -` with `ON_ERROR_STOP`. The build container runs `postgres -c wal_recycle=off` (a parameter of Postgres 12 and newer: an image whose `PG_MAJOR` is not a whole number of 12 or more, or that names none, is built without it), so the clean stop that ends the build leaves the WAL segment in use and not the segments a big load left for reuse.

One measurement (2026-12-28, `postgres:16-alpine`, a fixture of 60 tables of 10000 rows): the data directory of the golden image held 14 WAL segments, 224 of its 371 MiB, and a lease copied all of them into its tmpfs at start; it is now 163 MiB and the tmpfs of a lease right after start is 208 MiB lower.

The label `agentbed.data_mib` is read before that stop, as before, so in that measurement it still counted those segments and the budget weight of a lease did not change: 628 MiB for a Postgres service with a 768 MiB memory limit. That is kept on purpose: a lease that writes grows its WAL and its tables again, and one that updated every row of all its tables a few times (with the default arguments, in a burst of under a minute, without the Postgres autovacuum getting time to run) filled its tmpfs (576 MiB) and reached a peak of 628 MiB of memory with and without `wal_recycle=off`; its writes then failed with `No space left on device`. The weight is what the build read, not a promise about the worst case: by the Postgres documentation (not measured here) a checkpoint that has finished before the label is read removes the WAL segments written before it began, so a load that writes more than about a third of `max_wal_size` (1 GB by default in the build container), or a build that runs longer than `checkpoint_timeout` (5 minutes) since the last checkpoint, can get a smaller label and a smaller weight.

An image built by an earlier version keeps its old content, because the golden key does not change: to rebuild it smaller, `docker rmi` its tag (`estol golden` prints it) and run `estol golden`.

MySQL accounts: `root` always has the profile's `password` and may connect from any host (the official image's `root@%`). A `user` other than `root` is created with `ALL PRIVILEGES` on `database` and on each of `databases`. Databases are created at build with `CREATE DATABASE IF NOT EXISTS`. Init files run through the `mysql` client over TCP as root, in `database`, with `utf8mb4`, and stop at the first error. A MySQL service counts as ready when a TCP login runs `SELECT 1`: the image's temporary server during the first start has no TCP and no password, so it never passes that.

Every path an image declares as `VOLUME` gets a tmpfs unless the profile or the engine already mounts one there, so no lease creates an anonymous volume. Containers are also removed with `rm -f -v`. The tmpfs of a data directory is the service's `memory` minus 192 MiB (at least 128 MiB). It counts against the container's memory limit together with what the service itself uses, so a generic service that loads much data may need a higher `memory` (MongoDB: see "Loading data into a lease" below).

`estol gc` keeps the newest 5 sets per profile (`--keep-golden N`) and removes older sets once they are over a day old, and dangling golden images over a day old. Images of the earlier single-image scheme (`agentbed-golden/<profile>:<key>`) are removed once a day old, whatever their number. Nothing prunes automatically. `gc` also removes the named volumes that a crashed generic snapshot build left, once they have expired.

### Generic services with a snapshot

`snapshot` is the absolute path of the service's data directory in its image (MongoDB `/data/db`, Elasticsearch `/usr/share/elasticsearch/data`, Redis `/data`). Nothing else is new in the profile: the data is loaded by `migrate`, which is how the SQL services already get theirs, and `key_paths` names the fixture files, so a changed fixture builds a new image on the next `up`, `golden` or `reset`.

The build of such a service:

1. starts a container with the image's own entrypoint and the service's `env`, `command`, `tmpfs` and `memory`, with the data directory on a named volume (a tmpfs is gone when the container stops, and the data can only be copied from a service that has stopped), and waits for `ready_port` or `ready_cmd` for up to `ready_timeout`;
2. runs the `migrate` commands on the host, as for SQL services. The placeholders of the service (`{mongo_port}`, `{es_port}`) point at this build container, so a client on the host can load it, or a throwaway container of the same image (`docker run -i --rm --network host mongo:7 mongosh --port "$MONGO_PORT" < fixtures/seed.js`);
3. stops it with a 60 s grace period. The data is kept only if the service was not OOM-killed and exited 0, or 143 (SIGTERM): the Elasticsearch JVM exits 143 after its own clean shutdown, mongod and Redis exit 0. A process that dies of SIGTERM without cleaning up also exits 143, and this check cannot tell it apart;
4. copies the volume to `/golden` in a container of the same image, run as root with the service's `memory`, no network and 256 processes (the image needs `sh`, `ls`, `du`, `cut`, `stat`, `mkdir` and `cp`), reads the owner of the data directory, and commits that container. The build fails if the directory holds no file at all (a wrong `snapshot` path) or if the data is larger than the tmpfs of a lease (`memory` minus 192 MiB), checked before the copy. It cannot tell a `migrate` that reached nothing from a service that wrote its own files at start, as MongoDB and Elasticsearch do: check the data in a first lease.

A lease runs the image's own entrypoint and command (or `command`) as that owner after `cp -a /golden/. DIR/` has filled the tmpfs, so the entrypoint's step down from root does not run. An image whose service refuses to start as that user, or that needs root for something besides the data directory, does not fit.

A port the profile leaves to estol (`0`) works with a snapshot (v0.3.0 and earlier refuse such a profile), for a service that puts its own published address in its configuration (Kafka's advertised listener). The build container gets a port picked the same way (free on the host and not held by a lease or by another golden build, published on the same number), and the placeholders the `migrate` commands see (`{kafka_addr}`) point at it, so a client on the host can load the build (shown with Redis; the Kafka test loads it from a client container with host networking in the VM). A new lease and a warm lease get a port of their own, usually not the build's (the build is removed, so by chance it can be the same number), and the service starts from the golden data on it. estol keeps the picked ports with the lease (the label `agentbed.v2.picked`) and uses them again for a reset and a claim. The service has to start from its data directory on another port than the one the data was written with. Kafka 3.9 in KRaft mode does, and a test of this repository shows it, for `apache/kafka:3.9.0` with one broker and one partition (why it does was not examined): a topic with 1000 records in the golden image is read through the advertised address of two leases that run at once, a write to one stays out of the other, a reset starts the broker on the same port again, and a warm lease is claimed with the port it was made with. Set `KAFKA_LOG_DIRS` to the `snapshot` path: in that image the default log directory is another one, and a build then fails with "holds no file" after the whole `migrate` ran. A service that keeps the address it listened on in its data directory and insists on it at its next start does not fit, and estol cannot tell. The memory of such a lease is the usual one of a snapshot service: the tmpfs of the data directory is `memory` minus 192 MiB.

`estol reset ID [SERVICE...]` puts the services of a lease that have a golden image back to it: the container is removed and a new one started from the golden image with the same host ports, labels and expiry. Files under `key_paths` that changed since the lease was made are built into a new golden image first, so a reset also loads a changed fixture. It does not touch services without a golden image, and a service that is not running cannot be reset (its host ports were chosen by docker and are not known any more): use `down` and `up`. Postgres and MySQL can be reset too. Run it in the repository that made the lease: it takes the lease by its profile name only, and builds that repository's golden image.

For Elasticsearch use `"ready_cmd": ["curl", "-sf", "localhost:9200/_cluster/health?wait_for_status=yellow&timeout=1s"]`. A plain `_cluster/health` does not wait for the restored indices, so the lease can be called ready before they can be queried; the bench script uses this form and counted the documents right after every `up` and `reset`.

Measured with `bench/services_snapshot.sh 3`, wall time of the estol command, MongoDB with 20 collections of 20000 documents and 3 indexes each (the generator of "Loading data into a lease") and Elasticsearch with 5 indexes of 5000 documents (the same count, but other fields and no mapping), n=3 per column (the `up` and `reset` columns after one warm-up round), median [min..max], 2026-12-23. The script was run twice, an hour apart, the second time after the review fixes to the copy step (`up` and `reset` were not changed by them); both runs are in the table because they differ by more than their own ranges:

| | golden build, first use | `estol up`, data is there | `estol reset`, same port |
|---|---|---|---|
| MongoDB 7, 332 MiB in `/data/db`, run 1 | 6.40 s [6.27..6.60] | 0.93 s [0.85..0.93] | 1.03 s [1.00..1.05] |
| MongoDB 7, run 2 | 6.96 s [6.74..7.29] | 1.00 s [0.97..1.00] | 1.11 s [1.10..1.12] |
| Elasticsearch 8.17, 2 MiB, run 1 | 11.05 s [10.91..11.09] | 6.63 s [6.62..6.64] | 6.75 s [6.70..7.83] |
| Elasticsearch 8.17, run 2 | 11.87 s [11.06..12.16] | 7.02 s [7.01..7.26] | 7.14 s [6.91..7.33] |

The 332 MiB of MongoDB are the whole directory (journal and WiredTiger files), not the 51 + 18 MiB of data and indexes of the same data. An empty MongoDB lease took 0.75 s in the baseline of "Plain docker against estol", so the data adds 0.2 to 0.25 s. With so few documents Elasticsearch gains little from the snapshot (for more, see the next table): the JVM start (6.2 to 7 s in these runs) is the same with or without data, so a snapshot saves only the load (1.76 s for these 25000 documents and 2.80 s for 125000, in "Loading data into a lease"), and a reset of Elasticsearch is a restart, not a faster restore. Each run counted the documents of the first collection or index after every `up` and after every `reset` and compared the host port: no wrong count, no changed port. Nothing was counted in the other collections and indices.

#### Loading in every run against a snapshot (2026-12-24, v0.2.0)

Both scripts were run again on the code of v0.2.0, same VM, n=5 after a warm-up, one container at a time, median [min..max]. "Load in every run" is `estol up` of an empty lease plus the load, added up per round (`bench/services_seed.sh 5`). "Snapshot" is `estol up` of a lease that already holds the data (`bench/services_snapshot.sh 5`). Both load the same documents: MongoDB from the same generator, Elasticsearch from the files of `bench/es_fixture.py` (5 indexes with a mapping, one client, one `_bulk` request of 5000 documents after the other). The large Elasticsearch sets ran with `memory: 3g` and the same 512 MB heap.

| data | load in every run | snapshot, `estol up` | snapshot, `estol reset` | building the image, once |
|---|---|---|---|---|
| MongoDB 7, 400000 documents | 2.96 s [2.94..3.06] | 0.97 s [0.96..1.04] | 1.14 s [1.12..1.18] | 7.02 s [6.65..7.98] |
| MongoDB 7, 2000000 documents, `memory: 2g`, run 1 | 13.58 s [11.79..17.70] | 1.11 s [1.01..1.17] | 1.24 s [1.20..1.74] | 19.70 s [18.42..20.28] |
| the same, run 2 | 12.52 s [11.83..18.51] | 1.16 s [0.97..1.53] | 1.35 s [1.19..1.62] | 19.25 s [18.02..19.45] |
| Elasticsearch 8.17, 25000 documents (2.0 MiB) | 8.58 s [7.91..9.23] | 7.67 s [6.49..8.32] | 7.67 s [6.65..8.82] | 12.72 s [12.42..14.06] |
| Elasticsearch 8.17, 500000 documents (33.5 MiB) | 14.45 s [13.55..15.21] | 6.64 s [6.30..7.43] | 6.80 s [6.40..7.67] | 16.94 s [16.52..17.25] |
| Elasticsearch 8.17, 2000000 documents (132 MiB), n=3 | 33.83 s [33.68..34.23] | 8.04 s [7.47..8.08] | 8.36 s [8.30..9.28] | 40.56 s [38.77..41.92] |

The start of Elasticsearch, 6 to 8 s, is in every column and no snapshot shortens it. What a snapshot removes is the load, and that grows with the data: 1.72 s for 25000 documents, 7.03 s for 500000 and 26.04 s, about 26 s, for 2000000. So with 25000 documents the gain is about a second, less than the spread between runs. Several clients in parallel would load faster than the one used here; that was not tried. The machine was in use during these runs as well (load average 3 to 7).

The machine was busy with other work during the two MongoDB runs with 2000000 documents (load average 5 to 10), and the load varied by more than 5 s between rounds. The day before, on a quieter machine, loading the same data took 10.32 s [10.28..10.56] (n=3, "Loading data into a lease"). Where one figure is quoted, it is that lower one against the higher of the two snapshot medians: 10.32 s against 1.16 s. The two were not measured on the same day.

The data directory of the 2000000 MongoDB documents is 450 MiB. After every `up` and `reset` the documents of the first collection or index were counted: no wrong count and no changed host port in these runs. The commands for the large sets are `SVCS=mongo SCALE=5 MONGO_MEM_MIB=2048 bench/services_snapshot.sh 5` and `SVCS=es SCALE=80 ES_MEM_MIB=3072 bench/services_snapshot.sh 3` (`SCALE=20` for 500000), and the same with `services_seed.sh`. `services_snapshot.sh` also times the claim of a warm lease from the same data ([pool.md](pool.md); results in [benchmarks.md](benchmarks.md#with-data-loaded-schema-and-fixtures)); `POOL=0` leaves that arm out and `POOL_BATCH=1` makes one warm lease at a time, for a large data set. The Elasticsearch figures in the tables of 2026-12-23 come from earlier versions of the two scripts, which loaded each index with one `_bulk` request and did not use the same fields.

## Containers, labels, limits

Every container of a lease is named `agentbed-<id>-<service>` (`<id>` is 8 hex characters) and carries the labels `agentbed.v2.lease`, `.service`, `.services` (every service name of the lease), `.profile`, `.created`, `.expires` (unix seconds), `.owner` (pid of the `estol run` process, 0 for `up`), `.ports` and `.weight` (the memory budget in MiB), and `agentbed.role=svc`. The last one overrides the `agentbed.role=build` that a golden image inherits from its build container.

The reaper treats a lease as dead when its TTL has passed and its owner process is gone or absent, when its owner process is gone, or when a service named in `.services` has no container or is not running. The last two apply only after a 2-minute guard for young leases. The reason names the service ("its mail is exited"). A live owner keeps a lease past its TTL for at most one more day.

Leases made by the earliest versions of the tool, before services existed (containers named `pg` and `redis`, labels `agentbed.lease`, `agentbed.role` with the value `pg` or `redis`), are still listed and reaped.

Containers start one after another under the admission lock. Then readiness is awaited for all services at once and the first failure stops the others. The probe is `pg_isready` for postgres, the TCP login above for mysql, `ready_cmd` (run with `docker exec`, ready when it exits 0) if the generic service has one, else a TCP connection to `ready_port` (or the first port) that is not dropped at once. It runs every 50 ms for the first second, every 250 ms until 5 s, then every 500 ms. Leases use `docker run --pull never`: missing images are reported together, with the pull command for the chosen daemon, before anything starts. The error of a service that does not start names the service and its container, says whether it was OOM-killed and with which exit code, and shows the last 15 log lines.

Without `ESTOL_MAX` (or the old `AGENTBED_MAX`) a lease starts when its weight and the weights of the running leases, of any profile, fit in `VM MiB - 600`, and at most 12 leases run. A lease that would be alone always starts. The weight is 400 MiB for Postgres 768m + Redis 128m (896 MiB of memory limits), scaled up with the sum of the profile's service memory limits, and never below 400. The data of a snapshot service is in memory too (its data directory is a tmpfs), so the weight also counts it: each snapshot service needs a third of its memory limit plus the MiB of data its golden image says (the label below), at most its memory limit; every other service needs its share of the weight by limits (its memory limit times 400, divided by 896); and the lease weighs the larger of the sum and the weight by limits. The third was measured on Postgres (a paused warm lease held its data plus at most 20 MiB), MySQL (160), Kafka (288) and MongoDB (65); Elasticsearch holds more, 679 MiB with 3 MiB of data at a limit of 1536m (44% of it), so a snapshot of Elasticsearch with a lot of data can hold about 160 MiB more than its weight. A profile with little data weighs what it did before (the shape above stays at 400 MiB up to 87 MiB of Postgres data); one with a lot of data weighs more, so a lease can be refused with "no capacity" where it was admitted before. The golden build writes the size of the data on the image as the label `agentbed.data_mib` (`du -sk` of the data directory, in MiB, read before a SQL service stops and after a generic one stopped; for a Postgres image built with `wal_recycle=off` that is before the clean stop removes the WAL a load left, so the label can say more than the image holds, see Postgres above); an image without a usable label (built by v0.3.0 or earlier, which wrote none, or by a build that could not read the size of its data) counts by the limits alone: `doctor` says so, one entry per snapshot service with the tag and the commands for the daemon it talks to: `docker rmi` of that tag (it fails while a lease made from it still exists) followed by `estol golden` in the repository, which builds the golden images of the whole profile again, with the label. Nothing has to be done to run tests: `up`, `run` and `pool fill` say nothing about it (they read the label for every lease, and a line there reached whoever runs the tests every time); rebuilding the image is the machine owner's choice. `doctor` also says when a golden image is not built yet, when its label cannot be read, and when the tags of the golden images cannot be worked out (a key path that is not there, say). A lease keeps the weight it was admitted with, also when `reset` puts a golden image with more data into it (a fixture changed since the lease was made). `doctor` prints up to how many leases of the profile fit the connected VM when nothing else runs (the count at the weight it prints); `check` prints the weight ("at least", for a profile with snapshot services, because the data is not known before the image exists), and `ls` the weight of every lease and how much of the memory is taken. With `ESTOL_MAX` only the number of leases counts.

A profile can declare `weight_mib`, a floor for the weight of its leases (a test suite that holds more than the weight by limits, say): a lease weighs the largest of the declared figure, the weight by limits and the sum with data (and the learned figure below). It is a floor the owner declares, an estimate: a lease is admitted before its suite has used any memory. estol also keeps one it measured: `doctor` shows it, `check` does not (it does not ask the docker daemon).

A lease is also budgeted at least what earlier leases of its profile peaked at. When a lease ends (`estol run` returns, or `estol down ID`), estol reads `memory.peak` of each running container, adds them, and keeps the largest sum of each day for 21 days under the profile's name and its service names (for a compose profile the services that run: a job is left out, though its memory limit still counts in the cap below; profiles of two repositories that share a name but not their services do not share readings), from leases that lived at most a day. The next lease is budgeted that figure plus 3%, at most the sum of its memory limits, when that is more than its other weights: a profile `shop` whose suite peaked at 700 MiB is budgeted 721, so a VM with 5300 MiB to budget holds 7 such leases, not 12. It only raises a weight, and `ESTOL_MAX` switches it off, as does a docker VM whose memory is not known. It counts page cache, so it can read high. The reading adds at most 3 seconds to ending leases (one limit for all the leases of one `estol down`, which reads every lease it removes, `--all` included). Not protected: the first leases of a profile on a machine are budgeted as before, so a first burst is not protected. Running leases keep the budget they were admitted at, and so do warm pool leases filled before a reading (labels cannot change); a refill after the next release uses the new figure. A lease that is killed, expires or is removed by gc leaves no reading, so the heaviest runs can be missed; one that lost a container is read for the containers that still run, so it may read low. Images without `cat` and kernels before 5.19 give none. A suite that resets per test is read only since its last reset. The readings are in `learned-v1.json` in the state directory (a corrupt file reads as none; delete it to forget them); `doctor` prints the figure.

`doctor` and `check` say when the figure they print is the declared one (`doctor` also when it is the learned one; `check` does not ask the docker daemon, so it never prints the learned figure), and the count `doctor` prints is made with it; `doctor` also says when the weight it prints is more than the VM can budget (such a lease starts only when no other lease runs; not said under `ESTOL_MAX`, which switches the memory check off with the declared weight), and, with `ESTOL_MAX` set, when it is above the count that fits at that weight. A warm lease of the pool is taken only by a claimer that declares the same figure: a profile that declares none, or one that is no more than the weight by limits, keeps the pool key it had (warm leases made before the field existed stay claimable). Warm leases made at another declared figure are not taken; they keep their slot and budget until an `up` or `run` that starts cold needs the room, a refill of the pool in the same checkout does after an hour, they expire, or `estol pool drain` in that checkout removes them.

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
| Elasticsearch 8.17 | `docker.elastic.co/elasticsearch/elasticsearch:8.17.0` | 6.03 s [6.02..6.62] (2026-12-21) | 682 MiB (heap 256 to 512 MB) | single node, security off; `ready_cmd` checks the cluster health; 7.23 s [6.66..7.71] two days later, see the next section |

RabbitMQ, MongoDB and Elasticsearch were each run as two leases at once with a marker written in each (a vhost, a document, an index); each lease saw only its own. All four start empty: what a test needs in them, it creates.

An early version of these profiles gave RabbitMQ and MongoDB a `ready_cmd` (`rabbitmq-diagnostics`, `mongosh`) that `docker exec` ran every 50 ms. RabbitMQ then exited with code 1 during boot and MongoDB was OOM-killed at a 512 MiB limit. A RabbitMQ started by hand without a probe at the same limit ran, so the probe is the likely cause. Several things changed together afterwards (no `ready_cmd`, MongoDB at 1 GiB with a 0.25 GB cache, a slower probe), so which one mattered was not isolated. The probe now backs off as described above.

### Plain docker against estol, for services that start empty

`bench/services_baseline.sh 5`: `estol up` against `docker run` of the same image, memory limit, process limit, environment, command and published port (these runs were made before estol passed `--init`; a re-run with the current estol differs from the raw arms by that flag), one container at a time, n=5 and a warm-up, the arms interleaved, the same ready check and the same polling schedule in every arm (MongoDB: the port accepts and stays open for 200 ms, as estol checks it; Elasticsearch: `curl _cluster/health` inside the container). Same VM as above. "Same tmpfs" gives the image's `VOLUME` paths the tmpfs that estol gives them.

| | `estol up` | `docker run`, image defaults | `docker run`, same tmpfs |
|---|---|---|---|
| MongoDB 7 | 0.75 s [0.70..0.77] | 0.67 s [0.65..0.72] | 0.66 s [0.59..0.67] |
| Elasticsearch 8.17 | 7.23 s [6.66..7.71] | 6.95 s [6.34..7.56] | 6.86 s [6.37..7.45] |

For a service that starts empty, `estol up` is not faster than `docker run`. Against `docker run` with image defaults, the medians are 0.08 s slower for MongoDB and 0.28 s for Elasticsearch, and the ranges overlap in both; against the same-tmpfs arm the gap is 0.09 s and 0.37 s. Redis is the same case (0.25 s against 0.13 s, in "Against a fresh container per run"). What estol gives these services is a lease of its own (a free port, labels, a time limit, removal), not speed. The Elasticsearch figure of the section above, 6.03 s, was measured two days earlier on the same VM. Elasticsearch `estol up` took 6.23 s to 7.23 s in runs of 2026-12-23 alone, so the spread of about 1 s was not looked into; quote none of these without its date.

### Loading data into a lease

The generic services above start empty. `bench/services_seed.sh 3` (n=3 and a warm-up, one container at a time) loads data into a lease and compares the cost with a container that starts with that data. The data sizes are chosen in the script and are not those of a real test suite. MongoDB: 20 collections of 20000 documents with 3 indexes each (`SCALE=1`), loaded with `mongosh` inside the container; `SCALE=5` is 100000 documents per collection. Elasticsearch: 5 indexes, each with a mapping and 5000 documents (`SCALE=1`), loaded with `_bulk` from the host; `SCALE=5` is 25000 per index. The 2000000-document row is `SCALE=5 MONGO_MEM_MIB=2048 SVCS=mongo bench/services_seed.sh 3`. "Restore" is an emulation made by the script, not a lease (estol has its own since: [Generic services with a snapshot](#generic-services-with-a-snapshot), measured in that section): the seeded data directory is copied into an image once, and a plain `docker run` container whose tmpfs data directory is filled from that image with `cp -a /golden/. DIR/` (the scheme the golden images of Postgres and MySQL use) is timed until it is ready and until a query returns the seeded count of one collection or index. The empty lease and the load go through `estol up`, the restore through `docker run`, so "saved" (up and load, minus restore with data) includes the gap of the previous section: taken out, the savings are about 0.1 s (MongoDB) and 0.3 s (Elasticsearch) smaller. The one-off build of that image took 6.0 s (MongoDB, `SCALE=1`), 17.8 s (MongoDB, `SCALE=5`) and 12.2 to 12.5 s (Elasticsearch).

| data | empty lease up | load | up and load | restore, ready | restore, with data | saved, computed from the medians |
|---|---|---|---|---|---|---|
| MongoDB, 400000 documents (51 + 18 MiB data and indexes) | 0.73 s [0.73..0.80] | 2.17 s [2.14..2.18] | 2.90 s | 0.90 s [0.87..0.95] | 1.18 s [1.14..1.24] | 1.7 s (59%) |
| MongoDB, 2000000 documents (255 + 91 MiB), `memory: 2g` | 0.78 s [0.76..0.83] | 9.54 s [9.45..9.80] | 10.32 s | 0.86 s [0.77..0.97] | 1.14 s [1.04..1.25] | 9.2 s (89%) |
| Elasticsearch, 25000 documents (2.0 MiB) | 6.72 s [6.58..7.16] | 1.76 s [1.54..1.85] | 8.48 s | 6.50 s [6.49..7.08] | 6.70 s [6.65..7.32] | 1.8 s (21%) |
| Elasticsearch, 125000 documents (8.4 MiB) | 6.23 s [6.05..6.64] | 2.80 s [2.56..2.84] | 9.03 s | 6.42 s [6.41..6.43] | 6.57 s [6.57..6.60] | 2.5 s (27%) |

"With data" includes one query; on an empty MongoDB lease that query (`mongosh` in the container) took 0.24 s [0.23..0.26] in the 400000-document run and 0.22 s [0.21..0.23] in the 2000000-document run. The memory of the container 5 s after the load was 483 MiB (MongoDB, 400000 documents), 859 MiB (MongoDB, 2000000), 707 MiB and 749 MiB (Elasticsearch); after the restore it was 407, 537, 684 and 692 MiB. Elasticsearch started in 6.2 to 6.7 s in these runs, with or without data, so a snapshot saves little there: the load, 2 to 3 s, and not the JVM start. MongoDB starts in under a second, so the load is most of the cost and the saving grows with the data.

With `memory: 1g` (the value of the MongoDB profile above; the default of a generic service is 256m) the MongoDB lease was OOM-killed (`OOMKilled=true`, exit 137, reproduced by hand) while loading the 2000000 documents. The data directory is a tmpfs and counts against the limit with the memory of mongod; the peak was not measured, so how much came from the tmpfs and how much from mongod and `mongosh` was not separated. The MongoDB `SCALE=5` run at 1 GiB is not in the table; the 2000000-document row was measured with `memory: 2g`.

## Limits

- Postgres 16 and MySQL 8.4 are the images the benchmarks ran on. `bench/image_compat.sh` ran a smaller check against five more (2026-12-28; five tables of 1000 rows, read back with the database's own client): the golden build, `up`, `reset` (rows deleted from the last table came back) and the claim of a warm lease passed with `postgres:18-alpine` (its `PGDATA` is `/var/lib/postgresql/18/docker` and the image declares `/var/lib/postgresql` as its volume), `mysql:8.0` (8.0.46), `mysql:9` (9.7), `mariadb:10.11` (10.11.20) and, since v0.4.1, `mariadb:11` (11.8.10). Kind `mysql` runs the image's `mysql` command in the container (to see whether the server answers, and to load the profile's SQL) and its `mysqld` to start a lease; `mariadb:11` ships `mariadb` and `mariadbd` only, so v0.4.0 ended its probe with exit status 127 after the 90 s that a golden build waits for a SQL service. Since v0.4.1 estol runs `mariadb` where there is no `mysql`, and `mariadbd` where there is no `mysqld`. An image with neither name still ends with exit status 127, and the message says that it has no `mysql` or `mariadb` command. The check says nothing about big data, other tags, or the budget of these images; the `loose-` prefix on some MySQL defaults makes a server that lacks the option (before 8.0.30) ignore it instead of stopping, and no server before 8.0.46 was run.
- A generic service has a snapshot only when the profile gives `snapshot`; without it MongoDB, ClickHouse, Kafka and the like start empty and the tests create their topics, indexes and documents. Snapshots were run against MongoDB 7, Elasticsearch 8.17 and Kafka 3.9 (and Redis in the Docker test); other images are untested. The Kafka numbers in [benchmarks.md](benchmarks.md#with-data-loaded-schema-and-fixtures) were run on a fixed port, with every client inside the lease container, by a version that refused a snapshot with a port of 0; `examples/kafka.json` has no `snapshot` (it names no data directory and does not set `KAFKA_LOG_DIRS`). `examples/kafka-snapshot` is a profile that has one, on a port estol picks (v0.4.0), and `bench/kafka_snapshot.sh` times it ([benchmarks.md](benchmarks.md#with-data-loaded-schema-and-fixtures)). Seeding with `migrate` happens in the golden build, and `reset` puts that data back. For steps that have to run in every lease after its services are ready, use [`after_ready`](compose.md#after_ready).
- No ordering between services, and no services shared between leases.
- Per-service tuning goes only through `args` (SQL kinds) and `env`, `command` and `tmpfs` (generic).
- `estol check` does not start containers: it checks the profile and prints sample values, not whether an image starts.
- Platforms: the numbers above come from macOS on Apple Silicon with a colima VM. Other setups are described in [design.md](design.md), section 3.
