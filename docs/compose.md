# estol: running an existing compose file

If your tests already have a compose file, a profile can point at it instead of describing the services again. Each `estol run` gets its own copy of the stack: own containers, network, volumes and host ports. The compose file stays the only definition, and `docker compose up` keeps working with it in CI or by hand.

It needs the docker compose plugin. Two combinations with recorded versions were tried: (1) compose 5.8.1 with Docker Engine 29.10.1 on Linux, by hand, on a stack of three MySQL 8.0 databases, Redis, a seed job, ElasticMQ and RustFS; (2) compose plugin 5.4.0 with Docker Engine 29.5.2 in a colima VM on macOS, with the compose tests of the Docker suite. Those tests also pass on an Ubuntu runner of GitHub Actions, whose versions were not recorded. There are no golden images for these services yet: every lease starts them from nothing. Why it works this way is in [compose-design.md](compose-design.md).

## A profile

```json
{
  "name": "shop",
  "compose": {
    "files": ["docker-compose.test.yml"],
    "services": {
      "db":    {"memory": "1g"},
      "stock": {"service": "stock_db", "memory": "1g"},
      "cache": {"memory": "128m"},
      "sqs":   {"memory": "256m", "port_vars": {"SQS_PORT": 9324}},
      "seed":  {"service": "seed-cache", "memory": "64m", "once": true}
    }
  },
  "after_ready": [["make", "migrate-test"], ["./scripts/create-buckets.sh"]],
  "env": {
    "DB_DSN": "root:root@tcp({db_addr})/shop",
    "STOCK_DB_ADDR": "{stock_addr}",
    "REDIS_ADDR": "{cache_addr}",
    "SQS_URL": "http://{sqs_addr}"
  }
}
```

A small one that runs as it is: [`examples/compose/`](../examples/compose).

`files` are the arguments you would give to `docker compose -f`, relative to the repository. `services` names what a lease starts, 1 to 16 of them:

| field | meaning |
|---|---|
| (the key) | the name in placeholders and in `ESTOL_<NAME>_PORT`: a lowercase letter, then up to 11 lowercase letters or digits |
| `service` | the name in the compose file, when it is not the key |
| `memory` | the memory limit, like `512m`. Required unless the compose file has `mem_limit` or `deploy.resources.limits.memory`; it wins over the file's. The sum decides how many leases fit |
| `once` | `true`: a job. It must exit 0 before the lease is ready and is then expected to be gone. Assumed when another service waits for it with `service_completed_successfully` |
| `port_vars` | variables of the compose file that stand for a host port, each with its container port; see [below](#services-that-tell-clients-their-address) |
| `ready_timeout` | seconds from the start of the container, 1 to 600, default 60 |

- **List what the services depend on, too.** A dependency takes memory and may be a job, so estol wants to know it; the error names it. Services you leave out are not started.
- Placeholders: `{db_host}`, `{db_port}`, `{db_addr}`, and by container port `{s3_9001_port}`, `{s3_9001_addr}`. Without a port in the name, it is the lowest container port. There is no `{db_dsn}`: estol does not know the credentials in your file. `{project}` is the compose project of the lease.
- `services` and `migrate` do not go together with `compose`. Load schemas with `after_ready`.

Run `estol check` after every edit. It needs the docker CLI with the compose plugin, but no daemon, and reports every problem at once.

## after_ready

A list of commands that run on your machine, in the repository, once per lease: after all services are ready and before your command. They get the environment of the lease. When one fails, the lease is removed, your command does not run, and estol exits with 125, so a broken setup does not look like a failed test. Each has 15 minutes at most. It works with an ordinary `services` profile too.

## What a lease changes in the file

| in the file | in a lease |
|---|---|
| project name, `container_name`, `name` of volumes and networks | one per lease |
| host ports | a free port that docker chooses, on `127.0.0.1` only |
| writable bind mounts | read-only, and estol says so: the leases of one checkout would share the files |
| `restart: always`, `unless-stopped` | off, so that a crash shows. `on-failure` stays |
| health check | the same check, but every 500 ms until it first passes. Without an `interval`, docker would look for the first time after 30 s. Needs Docker Engine 25 |
| `build`, `pull_policy` | ignored: estol never builds or pulls. Build and pull the images first |
| `profiles` | ignored: the list in `.estol.json` decides |

A service is **ready** when its health check passes, if it has one, and each of its published ports accepts connections.

## What estol refuses

These would let two leases touch each other, or cannot exist twice:

- external volumes and networks, and volumes whose `driver_opts` name a host path;
- `network_mode`, `pid`, `ipc` or `uts` of the host, or of a container outside the file; `external_links`; `volumes_from: container:...`;
- fixed addresses, subnets and bridge names;
- a mount of the docker socket or of a directory above it, and `use_api_socket`;
- more than one replica, and published UDP ports;
- `build` without `image`, a missing bind-mount source, and a service without a memory limit.

Everything else passes through to compose unchanged, also `privileged`, `devices` and `cap_add`. estol does not add `init`: a compose service runs under docker's init only if its file says `init: true`. The list catches accidents. It is not a sandbox: a compose file is code, like the rest of the profile.

## Services that tell clients their address

Some services hand out their own address: Kafka in its listeners, ElasticMQ in its queue URLs. If that says port 9324 while the lease has the service on port 41873, clients leave their lease and **may reach another one's or a stack you run by hand**. estol cannot detect this.

Use a variable with a default, so that the file still works without estol:

```yaml
  sqs:
    environment: {SQS_PORT: "${SQS_PORT:-9324}"}
    ports: ["${SQS_PORT:-9324}:9324"]
    # and in elasticmq.conf:   node-address { port = 9324, port = ${?SQS_PORT} }
```

With `"port_vars": {"SQS_PORT": 9324}` estol picks a free host port for container port 9324 and sets the variable to it.

## Scripts that call docker compose

A script that runs `docker compose exec db ...` finds the containers of its lease when the profile's `env` has `"COMPOSE_PROJECT_NAME": "{project}"`. Do not run `docker compose up` under that name: it recreates the containers from the original file, with the fixed ports.

## Limits

- **Start-up time.** Every lease initialises its databases. If yours take long, the `services` form with [golden images](services.md#golden-images) is faster.
- **Networks.** Each lease needs a docker network, and docker's default address pools have room for about 30. estol's own cap of 12 leases fits. With `ESTOL_MAX` above about 25 you may run out.
- **Older binaries.** An older estol on the same daemon can remove a compose lease whose services take more than two minutes to start, and leaves its network and volumes. The next `up` or `gc` of a current one removes those.
- **Tested** through compose: Postgres 16, MySQL 8.0, Redis, ElasticMQ and RustFS. **Not tested:** Elasticsearch, Kafka, compose versions other than 5.4.0 and 5.8.1 (the Ubuntu runner's were not recorded), a real project's compose file.
