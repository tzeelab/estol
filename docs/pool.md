# estol: warm leases (pool)

A warm lease is an ordinary lease that estol started ahead of time and paused. `estol up` and `estol run` of the same profile take one instead of starting a lease, so the services are already migrated, already started and only have to be unpaused. The pool is opt-in: nothing is made until you ask for it, and without it estol behaves as before.

- [When it pays](#when-it-pays)
- [Use](#use)
- [What a claim takes](#what-a-claim-takes)
- [What a warm lease costs](#what-a-warm-lease-costs)
- [Refill after a run](#refill-after-a-run)
- [Checkouts, state directories and daemons](#checkouts-state-directories-and-daemons)
- [What cannot be pooled](#what-cannot-be-pooled)
- [Limits](#limits)

## When it pays

A claim saves the start of the services, so it saves the most for services that are slow to start. The numbers of `bench/pool_bench.sh` are in [benchmarks.md](benchmarks.md#warm-leases): the time from the start of `estol up` until the first write is accepted, claim against cold start, and what a paused warm lease holds. Postgres and MySQL start fast, so a claim saves between a tenth and half a second; Kafka needs a second more and Elasticsearch six, and that is where a pool is worth its memory. A warm lease is made from the same golden image as any lease, so the schema and fixtures that `migrate` or `init_sql_files` put into it are already there; the numbers with data loaded (a claim against loading the data in every run and against a snapshot alone) are in [benchmarks.md](benchmarks.md#with-data-loaded-schema-and-fixtures). The pool does not look at the kind of a service: Postgres, MySQL, Redis and generic services (Kafka and Elasticsearch are generic services) go the same way, and so does a profile that mixes them.

## Use

```
estol pool fill [-n N] [-ttl 12h] [-claim-ttl 2h] [-idle] [--profile FILE]
estol pool drain [--profile FILE]
estol run --pool N -- CMD ARGS          (or ESTOL_POOL=N in the environment)
```

- `estol pool fill` makes warm leases until N of them (default 1) are paused and ready. It builds no golden image: if there is none for the current fixture files it says so and does nothing, and the next cold `up` or `run` builds it. It never takes the last free slot or the last MiB of the memory budget; a pool that would not leave room for one more lease of the profile stays smaller, and that is not an error. `-idle` waits until the VM is idle first (see [refill after a run](#refill-after-a-run)).
- `-ttl` is how long a warm lease may wait for a claim (default 12 h). `-claim-ttl` is the longest claim it must still be able to serve (default 2 h, the default `--ttl` of a run). `-ttl` must be at least an hour above `-claim-ttl`: a claim never outlives the warm lease it took.
- `estol pool drain` removes the warm leases of the profile that nobody has claimed, in this checkout, whatever their fixture state. It also tells a refill that was waiting for idle before the drain not to fill.
- `estol run --pool N` runs the command as usual, and after the lease is released starts one `estol pool fill -idle` in a process of its own, detached, to bring the pool back to N. It starts none when the run was interrupted or lost its lease, or when a nested `run` reused the lease of the outer one. N is at most the lease limit minus one. `ESTOL_POOL=N` does the same for every `run`; a profile that cannot be pooled makes `--pool` exit 2 and the variable print one line and be ignored.
- `estol ls` shows a warm lease with the state `pooled`, and counts it in the lease limit and the memory budget. `estol down ID` removes one too.

## What a claim takes

A claim happens inside `up` and `run`, before a cold start is considered. It takes the oldest warm lease for which all of this holds:

- same profile name, services, ports and images, the same golden images, which carry the files of `key_paths` and `init_sql_files`, and the same `weight_mib` where it makes a lease weigh more than its memory limits do: the warm lease is what a cold start would make now. After you change a fixture file the old warm leases no longer match, and the next claim starts cold until a refill makes new ones;
- every container is paused;
- its labels give it at least as long to live as the claim's `--ttl`, so no other estol process reaps the claimed lease before the claim expires;
- the host ports it reserved are still free, and not used by another lease.

The claim is a file in the state directory (`claims/`) created exclusively, then one `docker unpause`. Two agents that claim at the same moment get different warm leases, and a third gets none and starts cold: the cold start is always the fallback. The claimed lease then behaves like any lease: the claim's `--ttl` and the owner PID decide when it expires, `run` releases it at the end. A warm lease keeps the host ports it was made with, so the environment variables of a claim point at those.

## What a warm lease costs

A paused warm lease holds its memory: the data of the services stays in the VM's RAM (tmpfs) and so do their processes. It also holds a slot of the lease limit and its share of the memory budget, as a running lease does, so a pool of N is N leases for `estol ls` and for the cap. What a paused warm lease measured on the VM of `bench/pool_bench.sh` is in [benchmarks.md](benchmarks.md#warm-leases), against the budget estol reserves for it. In v0.3.0 that budget was worked out from the memory limits of the services alone, so a warm lease with a lot of data held more than its share: 861 MiB against 457 MiB for MySQL with 60 tables of 10000 rows ([benchmarks.md](benchmarks.md#with-data-loaded-schema-and-fixtures)). Since v0.4.0 the budget also counts the data of the golden image of a snapshot service (that row is budgeted 1024 MiB), so fewer warm leases of a large data set fit a VM.

On a VM of 5911 MiB (budget 5311 MiB) a profile with MySQL and 60 tables of 10000 rows is budgeted 1024 MiB per lease: estol admitted 5 of them and refused the sixth, five running leases held 4.3 GiB and the VM still had 1.1 GiB available, and a fill of 5 warm leases made 4 and said why ([benchmarks.md](benchmarks.md#with-data-loaded-schema-and-fixtures), "A VM that is nearly full").

When the VM is full, a cold start does not fail while a warm lease could make room: `up` and `run` remove unclaimed warm leases, oldest first, until the new lease fits. A pool is therefore a cache, not a reservation. A fill leaves one slot free for that reason, and a warm lease being made never takes another warm lease's place: when the VM filled up meanwhile, the fill fails with "no capacity" and the next refill tries again.

Warm leases of an older fixture state of the same profile in the same checkout make room for the new state's pool once they have waited an hour (right after a fixture change they are kept, so that switching branches back and forth does not throw both pools away).

## Refill after a run

A claim empties the pool by one, so `run --pool N` makes the next one when the command is done, not while it runs. The refill is a short process of its own: no daemon and no recurring job, and one per release.

`-idle` makes it wait until the VM is idle: the CPU use of all running estol containers, added up, is below 30% of one CPU in two samples a second apart. After 10 minutes it fills anyway, so a refill is deferred and not dropped. Only one refill with the same parameters waits at a time; a second one leaves a mark and exits, and the one that waits serves it. Its output goes to `pool-fill.log` in the state directory.

Making a warm lease starts the services of a profile, which competes with whatever else is using the VM. The idle gate protects against work that is already running when a refill wants to start. It does not protect work that arrives after the refill has started.

## Checkouts, state directories and daemons

A warm lease belongs to the state directory and the docker daemon that made it. Another `ESTOL_STATE`, or the same one on another daemon, never claims, evicts, drains or refills it: a warm lease of another state directory shows in `estol ls` as pooled by another state dir (or as in use, when it is running) and goes away at its own expiry. The claim files live in the state directory, so a warm lease needs the state directory that made it.

Within one state directory, a warm lease is also marked with the checkout it was made for: the directory the profile was found in (or, with `--profile FILE`, the git root of the current directory), symlinks resolved. Two worktrees of one repository are two checkouts. The mark limits two things: `pool drain` removes only the warm leases of its own checkout, and a fill replaces only its own checkout's warm leases of an older fixture state, so two worktrees on different branches do not throw away each other's pools. Everything else goes by the pool key, which has no checkout in it: two checkouts with the same profile, images and fixture files share their warm leases, and one may claim, count or replace a warm lease the other made. That is the same lease a cold start in either would make. The path is compared as written after symlinks are resolved, so a directory typed in another letter case on a case-insensitive volume is another checkout. When the profile is in a subdirectory, `run --pool` from there without `--profile` and `pool drain --profile svc/.estol.json` from the repository root are two checkouts (the second reads `key_paths` from the git root): use the same form for both.

## What cannot be pooled

- **Compose profiles.** A compose lease is made by `docker compose` as a project with its own network and volumes, on a path of its own in estol. Fill, pause and claim work on the services that estol starts itself, and were not built for a compose project.
- **Profiles with `after_ready`.** Those commands run once at the start of a lease, against files that the key does not cover. A warm lease would run them at fill time and keep their effect, so a claim could get state from before the files changed. These profiles can still use [`snapshot` and `reset`](services.md).
- **Profiles without services.**

`estol pool fill` and `run --pool` say so and refuse (exit 2); `ESTOL_POOL` is ignored with one line. Compose and `after_ready` profiles could be supported, each with its own rules, if there is a need for it.

## Limits

- **Platforms.** It was developed and measured on macOS with colima. The docker tests of the pool also pass on the Ubuntu runner of the docker workflow, which measures nothing. It was not tried with Docker Desktop or OrbStack, and a daemon on another machine does not work (see [usage.md](usage.md#limits-and-known-issues)).
- **Older binaries.** Another estol of an older version on the same daemon sees a warm lease as an ordinary lease with no owner. v0.2.0 removes it when its label expires (a claim only takes a warm lease that outlives it, so a claimed lease is safe for the length of the claim). v0.1.0 treats a paused lease as broken and removes a warm lease about two minutes after it was made, so no pool survives it; a claimed lease runs, and it removes that at the label expiry like v0.2.0. Use the same version of estol for every user of one daemon while you use a pool.
- **The state directory.** The owner and the expiry of a claimed lease are in `claims/` of the state directory, because labels cannot change after `docker run`. If that directory is deleted or moved while a claimed lease runs, the next `up`, `run` or `gc` takes the lease for a broken warm lease and removes it. Run `estol down --all` before you delete it.
- **Time.** A warm lease is a lease that was made some hours ago. The clock in its containers kept running while it was paused in a VM that may have slept; nothing measured what that does to a service that depends on it.
- **Leftover files.** Locks, marks and drain markers of the refill are small files in the state directory. A file older than a day is removed by the next fill. `learned-v1.json` and its lock (the peak memory of earlier leases, services.md) are not removed.
- **The budget of a member.** A warm lease keeps the budget it was filled with: a member filled before a reading of the learned weight still weighs the old figure after it is claimed; a refill after a release is budgeted at the new one, and the learned figure is not part of the pool key.
- **Pools of different profiles** share the VM's slots and budget and are not balanced against each other.
- **A claim that fails.** A warm lease whose unpause fails because somebody else took it stays, and the next warm lease or a cold start follows. One that was thawed but whose services are not ready is removed. Tests cover warm leases that are stale or have a taken port and an unpause that finds the lease taken; a service that fails to come back after a successful unpause has no test.
- **Not built:** a daemon that refills by itself, pool sizes that follow demand, a refill after `estol up` and `estol down` (only after `run --pool`).
