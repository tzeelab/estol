# estol: running an existing compose file (design)

**Status: steps 0 and 1 are built; [compose.md](compose.md) says how to use them. Golden images (`snapshot`, step 2) are still a proposal.** The mechanisms marked "checked" were tried with throwaway scripts on 2026-12-24; see [What was checked](#what-was-checked).

## Summary

A profile may name a compose file instead of describing services. For each lease estol asks `docker compose config` for the resolved model, rewrites the parts that make two copies collide, and lets `docker compose` create and start the result. The project keeps one definition of its test stack for CI and for agents. estol owns names, ports, admission, readiness and clean-up.

Services that are slow to fill (MySQL, Postgres, Elasticsearch) can opt in to a golden image with one field. That is a second step: the first is useful without it.

Goals:

- the compose file keeps working unchanged with plain `docker compose up`, in CI or by hand;
- two leases of one file share no container, volume, network or host port;
- a killed run leaves nothing that `estol gc` cannot find;
- a compose feature that would break the isolation is refused with a message, never ignored.

Not goals: replacing compose, building images, several copies of one service, a compose file on a remote daemon.

## Profile

```json
{
  "name": "shop",
  "compose": {
    "files": ["docker-compose.test.yml"],
    "services": {
      "db":      {"memory": "1g", "snapshot": "/var/lib/mysql"},
      "account": {"service": "account_db", "memory": "1g", "snapshot": "/var/lib/mysql"},
      "redis":   {"memory": "128m"},
      "sqs":     {"memory": "256m", "port_vars": {"SQS_PORT": 9324}},
      "buckets": {"service": "create-buckets", "memory": "128m", "once": true}
    }
  },
  "migrate": [["make", "migrate-test"]],
  "key_paths": ["migrations"],
  "after_ready": [["./scripts/init-search.sh"]],
  "env": {
    "DB_DSN": "root:root@tcp({db_addr})/app",
    "ACCOUNT_DB_ADDR": "{account_addr}",
    "REDIS_ADDR": "{redis_addr}",
    "SQS_URL": "http://{sqs_addr}"
  }
}
```

| field of a service | meaning |
|---|---|
| (its key) | the name used in placeholders and `ESTOL_<NAME>_*`. Same rule as today: `[a-z][a-z0-9]{0,11}` |
| `service` | the compose service, when its name differs from the key (`account_db`, `create-buckets`) |
| `memory` | the memory limit. Required unless the compose file sets one; it wins over the file's |
| `once` | the container is a job: it must exit 0 before the lease is ready, and is not expected to keep running |
| `port_vars` | compose variable to container port: estol picks the host port first and sets the variable to it (see [Advertised addresses](#advertised-addresses)) |
| `snapshot` | the data directory; the service gets a golden image (step 2) |
| `ready_timeout` | seconds, 1 to 600, default 60 |

- Only the listed services are started. Leaving out Kibana means not listing it. What a listed service depends on has to be listed too (built this way; the proposal was to start it silently): it needs a memory limit and may be a job, and the error names it.
- Placeholders are `{S_host}`, `{S_port}`, `{S_addr}`, and `{S_<container port>_port}` and `_addr` when a service publishes several (`{s3_9001_addr}`). There is no `{S_dsn}`: estol does not know the credentials in a compose file.
- `{project}` is the compose project of the lease.
- `compose` together with `services` is an error in the first version. The two would sit on different networks.
- The limit of 8 services becomes 16 for compose profiles, dependencies included.
- `after_ready` is a list of host commands run once per lease, with the lease's environment, after every service is ready and before the command. If one fails, the lease is removed and estol exits 125 with a message that names the hook, so it cannot be read as a test failure. It is useful for `services` profiles too.

There is no `--compose FILE --services a,b` flag. The mapping from addresses to the variables the tests read has to be written somewhere, and the profile is that place.

## What estol does with the file

`docker compose --profile '*' -f FILE config --format json SERVICE...` resolves `extends`, `include`, anchors, variables and relative paths, and works without a daemon, so `estol check` still needs none. estol edits that JSON and gives it to `docker compose -p agentbed-<id> -f -` on stdin. It is never written to disk, because interpolated secrets are in it. estol stays standard library only: no YAML parser and no compose library.

### Rewritten

| in the file | in the lease | why |
|---|---|---|
| project `name`, `container_name` | `agentbed-<id>`, `agentbed-<id>-<name>` | the names estol already uses, so `ls`, `down` and the reaper work as they are |
| resolved `name` of volumes and networks | removed; compose derives it from the project | `config` writes the resolved name into its output. Left in, **two projects share one network** (seen in the check) |
| `ports[].published`, `host_ip` | docker's choice (or the `port_vars` pick), `127.0.0.1` | fixed host ports are the collision this exists for |
| labels | `agentbed.v2.*` on containers, volumes and networks | clean-up without the file |
| `restart: always`, `unless-stopped` | `no` | a restarted service has lost its data or hides a crash; `on-failure` is kept |
| writable bind mounts | read-only, with a line in the log | two leases of one checkout would write to the same host files. A service that does need to write fails visibly |
| `healthcheck` | `start_period` = `ready_timeout`, `start_interval` = 500 ms, unless its own are longer or shorter; also for a check that comes with the image | without an interval docker probes first after 30 s (checked: 30.1 s against 0.7 s) |
| memory limit | the profile's `memory`, in the one place the file uses | compose refuses different values in `mem_limit` and `deploy` |
| `build`, `profiles`, `pull_policy` | removed | estol never builds or pulls |

### Refused

`external` volumes and networks; a named volume whose `driver_opts` point at a host path; `network_mode: host` or `container:...`; `pid` or `ipc: host`; static addresses or subnets; a mount of the docker socket; more than one replica; published UDP ports; `build` without `image` (each lease would be a new project and need its own build); a service without a memory limit in either place.

`estol check` reports all of them at once, by service, not one per run. Other fields pass through unchanged. This is a list of known problems and not a sandbox: a compose file is code, like the rest of the profile.

### Advertised addresses

Remapping ports is not enough for a service that tells clients its own address: Kafka's listeners, the queue URLs of ElasticMQ. With a remapped port, two ElasticMQ containers both kept answering `http://localhost:9324/...`, so a client that follows the URL leaves its lease.

`port_vars` solves this with a variable that has a default, so the file still works without estol:

```yaml
  sqs:
    environment: {SQS_PORT: "${SQS_PORT:-9324}"}
    ports: ["${SQS_PORT:-9324}:9324"]
    # elasticmq.conf:  node-address { port = 9324, port = ${?SQS_PORT} }
```

estol cannot detect this problem in general. The documentation has to name the usual services.

## Life of a lease

1. Resolve, check and rewrite the model. Check that the images are present.
2. Take the admission lock, reap, and admit by weight.
3. Pick the `port_vars` ports and resolve again with them.
4. `docker compose create --pull never`, then release the lock. Creating took 0.3 to 0.5 s for up to 5 containers. Starting can take minutes when services wait for each other, and must not hold the lock: other runs give up on it after 2 minutes.
5. `docker compose start`, which respects `depends_on` conditions (checked, `service_healthy` and `service_completed_successfully`).
6. Wait until every service is ready, then run `after_ready`, then the command.
7. Remove containers by name, then networks and volumes by label. No compose file is needed, so another process can reap the lease from any directory.

**Ready** means: healthy, if the service has a healthcheck, and every published port accepts a connection. The second part matters because the MySQL and Postgres images run a temporary server without TCP on first start, which a healthcheck over the socket can take for the real one. A `once` job is ready when it has exited 0.

`docker compose up --wait` is not used. It returned an error for a job that exited 0 at once, and success for one that was still running and later exited 7.

### Changes to the reaper

- **Slow starts.** Today a service that is not `running` two minutes after creation condemns the lease, even with a live owner. A chain of slow services would be reaped by a neighbour while it starts. New label `agentbed.v2.start_by`: until then, `created` is not a fault. An older estol on the same daemon does not know the label.
- **Jobs.** `once` services are left out of `agentbed.v2.services`, so an exited job is not a missing service, also for older binaries.
- **Orphans.** A run killed between creating the network and the first container leaves a network with no container. `gc` and `up` must also list networks and volumes by label and expiry.
- **Networks are limited.** Docker's default address pools held 30 more networks on the test machine. The default cap of 12 leases fits; `ESTOL_MAX` above about 25 does not. The error when they run out says what to do; `doctor` does not warn yet.

## Golden images (step 2)

This reuses the scheme of generic services with a [`snapshot`](services.md#generic-services-with-a-snapshot). Nothing in it knows about MySQL:

1. start the snapshot services and their dependencies as a build project, on named volumes, with their own entrypoint;
2. run `migrate` on the host against them;
3. stop them, copy each volume to `/golden` in a container of the same image, commit;
4. in a lease, use that image, put a tmpfs on the data directory, and set the entrypoint to `sh -c 'cp -a /golden/. DIR/ && exec "$@"'` followed by the original entrypoint and command.

Keeping the original entrypoint means mounted configuration, command flags and environment apply exactly as in CI. The official MySQL entrypoint sees an existing data directory and skips its initialisation.

**The key must not depend on the checkout.** `config` prints absolute paths, so two worktrees with the same files give different JSON, and each agent would build its own images. Paths inside the repository are made relative before hashing (checked: then equal). The key also covers the contents of the files mounted into snapshot services, the image ids, `migrate`, `env` and `key_paths`.

`migrate` without a `snapshot` is an error, as it is today without a Postgres or MySQL service. Use `after_ready` for a schema that is applied to every lease.

## Using compose inside the tests

A harness that calls `docker compose exec db ...` finds its lease with `"COMPOSE_PROJECT_NAME": "{project}"` in `env` (checked). This is not set by default: `docker compose up` under that name recreates the containers from the original file, with its fixed ports.

## Alternatives

| | for | against |
|---|---|---|
| **Rewrite the resolved model (this proposal)** | the file stays the only definition; compose does ordering and its own syntax; no new dependency | needs the compose plugin; a list of refusals to maintain |
| Import compose services into estol's own kinds | golden images at once, one code path | estol would reimplement `depends_on`, networks, healthchecks and mounts, and differ from compose in each |
| An override file (`-f base -f override`) | simple | needs `!reset` or `!override` for every port and name, and cannot see what the base file contains |
| Tell projects to use `docker compose -p` themselves | no work | nobody then limits, reaps, picks ports or waits. That is the harness estol exists to replace |

## Steps

0. **Before compose (built):** admission by weight. The limit was computed from the new lease alone and running leases were only counted, so a heavy profile next to a light one was both wrongly refused and wrongly admitted. Compose leases are heavy and would hit this at once. Each lease now has a label `agentbed.v2.weight`; a new one is admitted when the sum fits.
1. **Compose without golden images (built)**, with `after_ready`. This alone replaces a queue: three MySQL 8.0 servers, Redis and a job were ready in 13.3 s from nothing. Against test runs of many minutes that is small.
2. **`snapshot` for compose services.** The same stack was ready in 4.2 s with two leases starting at once. Worth it when migrations are slow or runs are short.
3. If asked for: `estol init --compose FILE` to write a first profile.

Tests for step 1: two leases of a file with fixed ports, `container_name`, a named volume and a job; a chain of slow services while another run reaps; `kill -9` between create and start; every refusal; `$$` in a value; a failing job and a failing `after_ready`, both 125; nothing left afterwards, networks and volumes included.

## Open questions

- **No memory limit in the file: error or default?** Built as an error. A default such as 512m would start Elasticsearch and then kill it; no limit at all would make admission meaningless. The cost is one number per service.
- **Writable bind mounts: read-only or refused?** Built as read-only with a log line, because most files mount configuration without `:ro` and never write to it.
- **Jobs that only seed snapshot services** run again in every lease and have to be idempotent. Running them once during the golden build would be faster. Left out until someone needs it.
- **Oldest supported versions.** Only Docker Engine 29.5.2 and 29.10.1 (compose 5.4.0 and 5.8.1) were tried with recorded versions; the versions on the Ubuntu runner were not recorded, so whether anything older ran there is unknown. `start_interval` needs Docker Engine 25; on older ones estol leaves the healthcheck alone (not tried).

## What was checked

Linux container, 4 CPUs, 16 GiB, docker 29.10.1, compose 5.8.1, images `mysql:8.0`, `redis:7-alpine`, `softwaremill/elasticmq-native`. Every figure is a single observation, not a benchmark, and the scripts are not in this repository.

| | result |
|---|---|
| two parallel leases of one file with fixed ports, container names and a named volume | separate data; no container, volume or network left |
| `config` to `up -f -` with `$$` in a value | the container got a single `$` |
| `create`, then `start` | conditions respected; `up` after `create` also kept the containers |
| three MySQL 8.0 with a mounted `my.cnf` and flags, golden images | 13.3 s cold, 4.2 s for each of two parallel leases; settings and data correct, a write in one not seen in the other |
| the build of those three images after `migrate` (stop, copy, commit) | 15.2 s |
| ElasticMQ with `SQS_PORT` | the queue URL carried the lease's port |

Not checked: Elasticsearch and Kafka through compose, older compose versions, a real project's compose file. The last one is still open: step 1 was tried on a stack of the same shape (three MySQL 8.0, Redis, a job, ElasticMQ, RustFS), not on a real project.

These were throwaway checks on Linux. Also on 2026-12-24, the compose tests of the Docker suite (`go test -tags docker`) passed on macOS with a colima VM (Docker Engine 29.5.2, compose plugin 5.4.0) and in the `docker` workflow on an Ubuntu runner; they include Postgres 16 (`TestDockerComposeExample`).
