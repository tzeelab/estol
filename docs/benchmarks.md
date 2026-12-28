# Benchmarks

Machine: Apple M4 Pro, 24 GB, macOS. Every container ran in one dedicated colima VM (4 CPU, 6 GiB, docker 29.5.2 on Ubuntu 24.04.4); test binaries ran on the host. Runs were made on 2026-12-21 and 2026-12-22, when the tool was still called agentbed. Raw outputs of that time carry the old name, which also stays in stored names (docker labels, image and container names).

Every number below was produced by a script. The table says which one, and whether you can run it from this repository. Some numbers come from a private harness that is not shipped: they are marked "not reproducible from this repository". Most scripts that are shipped were run against a private Go service with 59 migrations, which is not shipped either, so those figures cannot be reproduced here even though the script can be run on a project of your own.

| Section | Script | Reproducible from this repository |
|---|---|---|
| The arms compared: results 1 and 2, patched tests | private harness `compare.sh`, not shipped | no |
| Where the memory of a lease goes, `pg_args` variants | private sampler `lease_mem_breakdown.sh` and its summary script, not shipped | no |
| Lease ready time, memory per lease | `bench/lease_bench.sh` | script yes, the service profile no |
| Memory of one lease under heavy test groups | `bench/lease_mem.sh` | script yes, the private tests no |
| Ten runs at once | `bench/scale.sh` | script yes, the private tests no |
| The docker VM stopped and started | `bench/restart.sh` | script yes, the private service profile no |
| Cost of a fresh container, no estol | `bench/fresh_baseline.sh` | yes (stock images only) |
| Cost per kind of service, Kafka | `bench/services_bench.sh` (Kafka needs `EXT=1`) | yes (needs the images and `examples/kafka.json`) |
| Repeating a race, pgbench in a lease | `bench/race.sh`, `bench/tps.sh` | yes (needs `postgres:16-alpine` and `examples/race`) |
| Warm leases: claim against cold start, memory held | `bench/pool_bench.sh` | yes (needs the images of the four services and `examples/kafka.json`) |
| Warm leases held for one hour | private sampler, not shipped | no |
| Warm leases with data loaded: MongoDB, Elasticsearch | `bench/services_seed.sh`, `bench/services_snapshot.sh` (`POOL=0` leaves the claim arm out) | yes (needs `mongo:7` and the Elasticsearch 8.17 image) |
| Warm leases with data loaded: Postgres, MySQL, Kafka | `bench/services_schema.sh` (the SQL data is made by `bench/schema_gen.py`) | yes (needs `postgres:16-alpine`, `mysql:8.4` and `apache/kafka:3.9.0`) |
| Warm leases with data loaded: the SQL service | private harness, not shipped | no |
| Kafka with a snapshot on a port estol picks, read from the host | `bench/kafka_snapshot.sh` with `bench/kafka_probe.py` | yes (needs `apache/kafka:3.9.0`, `examples/kafka.json` and `examples/kafka-snapshot`) |
| Other SQL images: Postgres 18, MySQL 8.0 and 9, MariaDB | `bench/image_compat.sh` | yes (needs the images; nothing is timed) |
| A VM that is nearly full | private script, not shipped | no |

`scale.sh` and `lease_bench.sh` were edited after the runs below: the wording of their summary lines changed, not what they measure. The median helper of `fresh_baseline.sh`, `lease_bench.sh`, `services_baseline.sh`, `services_bench.sh`, `services_seed.sh` and `services_snapshot.sh` was changed later to take the mean of the two middle values for an even number of runs (it took the lower one); every figure from them below has an odd n, so none changes. Intervals are timed with `perl` `Time::HiRes`, because the start-up of python (0.115 s on the test machine) would sit inside every interval.

## Comparison with the usual ways

Source: private harness `compare.sh`, run on 2026-12-21. Not reproducible from this repository. Format: median [min..max] (n).

One private Go service with 59 migrations served as the test subject: Postgres and Redis, an integration suite run by group. Five short groups (a few seconds each) and four heavy groups ("group A" to "group D", about 3 minutes in total when run one after another) were used. Every arm runs the same compiled test binary on the same groups, in the same VM.

### The arms

| arm | what it is | who wrote it |
|---|---|---|
| **estol** | `estol run`: Postgres and Redis from a pre-migrated golden image, gone when the command ends | this repository |
| **compose** | the service's own shared test setup: stock Postgres on tmpfs and Redis from a compose file, kept up, `migrate up` before each run, the suite's fixed http and grpc ports. Only the two database host ports were moved, because the usual ones were taken on the test machine | the service's repository |
| **composeq** | the same, with a lock so that concurrent agents queue: what a team does about two agents meeting on the shared database | the benchmark author |
| **tmpl** | the best do-it-yourself setup with one shared Postgres: tuned like estol's (fsync off, 200 connections), a migrated template database, `migrate up` on the template and `CREATE DATABASE ... TEMPLATE` per run, a Redis container per run, own http and grpc ports | the benchmark author |
| **perrun** | a testcontainers-style harness written by hand: a fresh tuned Postgres and a Redis container per run, `migrate up` of the whole schema, own ports, removed afterwards. The testcontainers library itself was not installed or run | the benchmark author |

Not equal between arms: estol's containers have memory limits (768m for Postgres, 128m for Redis), the others have none, and compose is stock Postgres. `migrate` is a prebuilt binary in every arm (the first table also shows `composego`, which runs the service's `go run` migrate command as its task runner does).

### Method

- Repetitions are interleaved across arms, with the first arm rotating. Repetition 0 is a warm-up and is not reported.
- n=5 for the five short groups, n=3 for the four heavy groups, n=2 for the patched-tests run. One-time costs: n=3.
- A round in which any run's PASS/FAIL set or exit code differs from the estol serial run is not given a wall time.
- "VM memory" is the increase of the VM's `used` memory over the start of the round, sampled every 0.3 s from outside. The test binaries run on the host and are not in it.
- "Stays up" is `docker stats` at the end of the run, after the tests (it includes data in tmpfs).
- The same few tests of the service fail in every arm, plain compose included (one test in the short groups, two in the heavy groups). They are the reference result, so they are not caused by estol. Their causes were not looked into.
- The memory columns were measured with Postgres at `shared_buffers=128MB`, the Postgres default at that time. The estol default is now 32MB (see the variants section).

### Result 1: five short groups (n=5)

| | one-time | provisioning per run | the 5 groups one after another | all 5 at once | VM memory, increase during the round | stays up between runs |
|---|---|---|---|---|---|---|
| compose (shared) | 6.05 s [5.98..7.11] | **0.03 s** [0.03..0.04] (`go run` as the task runner does: 0.26 s) | **16.19 s** [15.81..16.70] | collapses: 24 of 25 runs differ from the serial result | +33 MiB [17..59] (runs collapse) | 560 MiB |
| composeq | same | same | same | 17.70 s [17.16..18.76] | +42 MiB [15..109] | 560 MiB |
| tmpl | 0.97 s [0.92..1.02] | 0.21 s [0.20..0.21] | 17.56 s [17.43..17.76] | 9.13 s [8.13..10.15] | +124 MiB [123..144] | 220 MiB |
| perrun | none | 1.00 s [0.96..1.16] | 21.48 s [21.18..22.45] | **7.58 s** [7.58..7.60] | +557 MiB [508..607] | 0 |
| **estol** | golden build 2.55 s [2.49..2.89], again whenever a migration changes | 0.49 s [0.46..0.56] | 18.96 s [18.74..20.17] | **7.59 s** [7.07..8.08] | +554 MiB [477..652] | 0 |

### Result 2: four heavy groups, A to D (n=3)

| | one-time | provisioning per run | the 4 groups one after another | all 4 at once | VM memory, increase during the round | stays up |
|---|---|---|---|---|---|---|
| compose (shared) | 5.98 s [5.98..7.45] | 0.03 s [0.03..0.03] | **184.25 s** [184.17..188.69] | not run again (shown to collapse in result 1) | | 570 MiB |
| composeq | same | same | same | 196.37 s [194.31..196.86] | +178 MiB | 570 MiB |
| tmpl | 0.92 s [0.91..0.95] | 0.20 s [0.18..0.21] | 186.28 s [185.48..187.38] | **collapses: 8 of 12 runs differ** (wall of those rounds 77.74 s [75.69..96.45]: not a timing) | +369 MiB | 418 MiB |
| perrun | none | 0.95 s [0.92..1.04] | 191.47 s [191.12..192.02] | **78.69 s** [78.18..79.74] | +1061 MiB | 0 |
| **estol** | golden 2.64 s [2.56..2.92] | 0.46 s [0.45..0.56] | 187.60 s [186.37..189.78] | **78.70 s** [78.25..79.22] | +1123 MiB | 0 |

Why tmpl collapses: some tests create databases of their own, with fixed names, on the same Postgres. Two agents on one instance meet in them even when each has its own database from the template. Evidence: the tests that failed in tmpl and not in the reference (read for one repetition: five tests) all go through the test fixture that creates those databases. The error of the one read to the end shows that a shared database with a fixed name held rows of another agent. The errors of the other four were not read. A shared instance cannot give this suite isolation without changing the tests.

### Can that limit be removed? Yes, in two places of the tests (n=2)

Only two places in the suite name a database of their own with a fixed name. A third place that creates databases already uses a random name. Deriving both names from the suite's own database name is a patch of 7 lines added and 5 removed. The patch was applied to a copy of the checkout (not shipped), and the four heavy groups were run again with estol and tmpl. The tmpl arm also drops the databases a run leaves, as a do-it-yourself setup has to. n=2 plus a warm-up.

| four heavy groups, patched tests | provisioning per run | the 4 groups one after another | all 4 at once | VM memory, increase | stays up |
|---|---|---|---|---|---|
| tmpl | 0.20 s [0.19..0.21] | 187.58 s [187.58..189.03] | 79.68 s [79.68..79.69], **0 of 8 runs differ** (8 of 12 before the patch) | +452 MiB | 285 MiB |
| estol | 0.43 s [0.42..0.47] | 195.13 s [195.13..196.43] | 77.11 s [77.11..77.66], 0 of 8 differ | +1128 MiB | 0 |

With the patch the estol serial run gives the same PASS/FAIL set and the same two failures as before, so the patch does not change what the tests do on an isolated database. A shared Postgres with a database per run then keeps pace with estol (79.7 s against 77.1 s with four agents) and takes about 40% of the VM memory during a round (+452 against +1128 MiB), with 285 MiB resident between runs. This is untested beyond these four groups: other groups may share other state, which a run of the whole suite would show. It also needs someone to write and maintain that harness (template, cleanup of databases left by a crash, ports), which estol already has.

### What the comparison says

- **One agent at a time**: estol is not the fastest. The shared compose is 0.46 s cheaper in provisioning (0.49 against 0.03 s). It finishes the same work 2.8 s sooner over five short groups (+0.55 s per run, +17%) and 3.4 s sooner over four heavy ones (+0.84 s per run, +1.8%). What estol gives here is isolation and not having to start and keep a database up.
- **Several agents at once**: on this service the shared compose cannot be used (24 of 25 runs wrong), so the real alternative is to queue. estol finishes 2.3 times sooner (7.59 s against 17.70 s) on the short groups and 2.5 times sooner on the heavy ones (78.70 s against 196.37 s), with five and four agents on 4 CPUs.
- **Against a hand-written per-run container harness (perrun)**: the same concurrent time (7.59 and 7.58 s, 78.70 and 78.69 s) and about the same memory (+554 and +557 MiB, +1123 and +1061 MiB). The golden image saves about 0.5 s of provisioning per run (0.49 against 1.00 s, 0.46 against 0.95 s) and 2.5 s and 3.9 s over the serial sums (18.96 against 21.48 s, 187.60 against 191.47 s). What estol adds over such a harness is that it is already written (ports, readiness, migrate once, cleanup after a crash, labels, limits), not speed.
- **Memory**: four heavy agents took +1.1 GiB of the VM, 2.5 times what a shared Postgres with a database per run took (+1128 against +452 MiB on the patched tests; +369 MiB in the unpatched run, in which 8 of 12 runs were wrong). The shared setups keep 220 to 570 MiB resident between runs (compose's tmpfs data is not cleaned between runs).
- **The cheapest isolation measured is tmpl**: +124 MiB and 9.13 s with five short agents against 7.59 s, and +452 against +1128 MiB with four heavy ones. It needs no image. On this service it needs the two-place change of the tests above. Without it, 8 of 12 runs were wrong.

## Where the memory of a lease goes

Source: private sampler `lease_mem_breakdown.sh` and its summary script (neither shipped). Not reproducible from this repository. Run on 2026-12-22, one lease at a time, the four heavy groups A to D, on the dedicated VM. The sampler reads the cgroup of the lease's Postgres container every 0.3 s (`memory.stat`, `df` of the tmpfs, `pg_stat_activity`, size of `pg_wal` and `base/`). The Redis container (3 MiB idle) is not in these numbers. All rows of this section were measured with `shared_buffers=128MB`, the Postgres default at that time, unless the variant says otherwise.

Peak of the container in MiB, median of 2 runs, `base` variant of the last run (24 runs in all, none shared with another lease). Earlier runs gave a sum of 1245 (n=3), 1242 and 1233:

| group | peak | tmpfs = `base/` + `pg_wal` | other shared memory (shared_buffers) | backend anon | kernel | clients |
|---|---|---|---|---|---|---|
| A | 305 | 125 = 44 + 80 | 45 | 62 | 73 | 14 |
| B | 473 | 230 = 150 + 80 | 129 | 76 | 37 | 20 |
| C | 247 | 102 = 38 + 64 | 28 | 49 | 67 | 16 |
| D | 202 | 92 = 43 + 48 | 40 | 38 | 32 | 7 |
| sum of the four | 1227 | 549 (45%) = 275 data (22%) + 272 WAL (22%) | 242 (20%) | 225 (18%) | 209 (17%) | |

- A lease holds about 91 MiB before the first test runs: the golden image copied onto tmpfs (33 MiB of data and 32 MiB of WAL in the first sample of a run) plus the processes. The first sample of a run can catch the copy half-way (48 to 93 MiB over all runs). `lease_bench` also measured 91 MiB per Postgres. So up to 30% of the four-lease sum is there before any work.
- `base/` (22%) is the data the tests write (23 to 140 MiB of databases per group). It varies little between variants (38 to 155 MiB per group). Nothing here tried to shrink it. The WAL (22%) starts as two full 16 MiB segments from the golden image (in images built before the `wal_recycle=off` change, see below) and the run grows it to 48 to 80 MiB.
- `file` is within 8 KiB of `shmem` in every one of 17,359 samples, so there is no page cache outside the tmpfs and the shared buffers.
- Of the kernel part, 145 MiB (69%) is unreclaimable slab and 50 MiB (24%) reclaimable slab. The kernel cannot give the unreclaimable part back under pressure. Why a Postgres container holds 20 to 54 MiB of it was not examined.
- The sum 1227 MiB is four solo peaks of the Postgres container. The +1128 MiB measured with four agents at once (patched-tests table above) is the VM as a whole, with the Redis containers, taken with a different sampler. The two figures are not derived from each other. The four peaks probably do not fall together, which would put 1128 / 4 = 282 MiB per lease under the 307 here, but that was not checked.

### Changing the Postgres arguments

What changing `pg_args` of the profile gives (they apply when the lease starts). Sum of the four peaks, n=2 per variant. In every variant of every run, run 1 of each group has the same PASS/FAIL set and exit code as `base`. The three runs were made in this order: run 1 at 00:29Z, run 2 at 01:30Z, run 3 at 02:29Z.

| variant | sum of peaks | against the base of its run | wall, sum of the four medians |
|---|---|---|---|
| `shared_buffers=32MB` (run 3) | 1148 | -79 (-6.4%), -75 of it in group B | 197 s (base 199 s) |
| that plus `min_wal_size=32MB max_wal_size=64MB wal_recycle=off` (run 3) | 1101 | **-126 (-10.3%)** | 193 s |
| the same two variants (run 1) | 1147 and 1125 | -95 and -117 | 194 s and 192 s (base 193 s) |
| WAL 32/64 MB and `wal_recycle=off` alone (run 1, n=2) | 1193 | -49 (-3.9%) | 201 s (group B 77 s against 72 s for the base of that run) |
| WAL 32/64 MB, `wal_recycle=off`, `wal_init_zero=off` (run 2) | 1179 | -54 (-4.4%) | 200 s |
| the line above plus `wal_level=minimal max_wal_senders=0` (run 2) | 1311 | **+78 (+6.3%)**: tmpfs grows (group B 296 against 230 MiB) while the kernel part falls from 209 to 86 MiB; not explained | 196 s |
| that plus `shared_buffers=32MB` (run 2) | 1198 | -35 (-2.8%) | 197 s |

- The sparse-WAL setting (`wal_init_zero=off`) gave no more than the plain smaller WAL (-54 MiB against -49 MiB, in different runs): `pg_wal` stays at 43 to 62 MiB. The two full segments that come in the golden image (32 MiB at the first sample) may set that floor. That was not tested; an image built since the `wal_recycle=off` change below keeps one segment, and the small-fixture case was not measured after it.
- The wall-time column is only comparable inside one run. In run 2 the `base` wall times were shared with leases of another process (see below), so against a clean base (193 to 199 s in the other runs) those variants are between -2% and +4%. Group B's wall time with the WAL-only variant (77 s against 72 s) came back as 75 s in the next run and 72 s with both settings: not explained, not shown to be a cost of the setting, not shown to be free either.
- **Done:** the default Postgres arguments of estol now include `shared_buffers=32MB` (`services.go`; a profile with its own `pg_args` replaces the defaults and is unchanged; the arguments are part of the golden key, so a change of the defaults rebuilds each Postgres golden image once; the server reads them only when a lease starts). The smaller WAL is not in the default: it gave less on its own (-3.9%) and the wall-time effect of the WAL-only variant was not settled. The comparison tables and the peaks above were measured before this change.
- Settings that need nothing on the client side take at most about 10% off a lease (`shared_buffers=32MB` plus the smaller WAL), with the same PASS/FAIL set in every group and a wall time between -2% and +4% of the base (two runs of each; the smaller WAL alone was at +4% once). `wal_level=minimal` is worse.
- The gap to a shared Postgres (+1128 against +452 MiB for four agents) is consistent with the per-instance costs above (91 MiB before any work, a WAL of 48 to 80 MiB, buffers, kernel slab). The shared arm was not broken down, so that is a reading and not a measurement.
- **Done after these runs:** the golden build of an image of Postgres 12 or newer that names its version in `PG_MAJOR` (as the official images do) runs `wal_recycle=off`, so the image no longer keeps the WAL segments a load left for reuse (docs/services.md, Postgres). Not tried: `initdb --wal-segsize=1`, which is not possible from a profile today: the golden build's `docker run` of Postgres has a fixed set of `-e` variables (`buildArgs` in `golden.go`), the profile's `env` goes only to the test process and `pg_args` only to the lease start. It would need a change in estol. Whether the MySQL lease (about 240 MiB idle, see below) has the same shape was not measured.

**Another process used the VM during these runs.** While the measurements ran, another process was using the same VM. An early sampler read "the first Postgres container in the VM" and in one run (discarded) read the other session's container. The script now follows only the lease it started (the lease carries the pid of its `estol run` in a label), waits up to 20 minutes for the VM to be free before each run, and records the most Postgres leases it saw at once. In run 3 that was one, in all 24 runs. In run 2, 6 of 32 runs had another lease for some time: their memory is unaffected (own container), their wall times are not usable. Run 1 used the old sampler: its database sizes do not vary between runs and no container was left at the end, which fits a clean VM, but that was not recorded.

## One lease: ready time, memory, fresh-container baseline

### Lease ready time and memory per lease

Source: `bench/lease_bench.sh`, run on 2026-12-21 against the profile of the private Go service with 59 migrations (Postgres and Redis), golden image already built. The output does not print the VM size. It prints a limit of 12 leases, which estol sets for a VM of about 6 GiB, and it was run four minutes after other files that name the dedicated 4 CPU, 5.8 GiB VM. Script yes, profile no.

| | n | median | min..max |
|---|---|---|---|
| lease ready, serial (`up`, then `down`) | 5 | 0.45 s | 0.43..0.65 s |
| lease ready, 8 at once, per lease | 8 | 1.58 s | 0.64..2.84 s |
| 8 at once, until all 8 are ready | 1 | 2.97 s | |

Memory of those 8 leases (`docker stats`): the 8 Postgres containers 727 MiB in total (91 MiB each), the 8 Redis containers 26 MiB in total. After cleanup: 0 leases.

In the comparison above, the same operation took 0.49 s [0.46..0.56] (n=5), because it includes the golden check and both services.

### Memory of one lease under a heavy test group

Source: `bench/lease_mem.sh`, run on 2026-12-21, one lease alone, 3 runs per group, samples about once per second, on the private service's tests. Script yes, tests no.

| group | peak of the lease (3 runs) | of it Postgres | of it Redis | median over the samples |
|---|---|---|---|---|
| B | 471, 470, 472 MiB | 468, 467, 469 MiB | 3 MiB | 426, 418, 427 MiB |
| A | 295, 303, 301 MiB | 292, 300, 298 MiB | 3 MiB | 169, 165, 163 MiB |

All six runs exited 0. The breakdown section above gives 473 and 305 MiB for the same two groups with a faster sampler.

### Cold cost of a fresh container, and what a lease costs per service

Source: `bench/fresh_baseline.sh` (fresh container) and `bench/services_bench.sh` (lease). Both reproducible from this repository. Both ran on 2026-12-21, on the dedicated VM, serial, n=5, stock images (`postgres:16-alpine`, `mysql:8.4`, `redis:7-alpine`).

A fresh container is `docker run` of the stock image until the server answers, with no migrations: what a test run pays when it starts a container itself. A lease in this table is a small schema from `testdata/`, already loaded in the golden image. The golden build is a one-time cost, repeated whenever the migrations change.

| service | fresh container to ready, median [min..max] | estol lease ready, median [min..max] | golden build, once | idle memory of the lease |
|---|---|---|---|---|
| Postgres | 0.73 s [0.73..0.77] | 0.41 s [0.30..0.44] | 2.7 s | 69.54 MiB |
| MySQL 8.4 | 4.21 s [4.19..4.27] | 0.56 s [0.56..0.60] | 8.3 s | 239.5 MiB |
| Redis | 0.13 s [0.12..0.14] | 0.25 s [0.23..0.26] | none | 3.301 MiB |

For Redis a lease is slower than a fresh container (0.25 against 0.13 s). There is nothing to migrate, so the lease adds work and saves none.

### Kafka

Source: `bench/services_bench.sh` with `EXT=1`, on 2026-12-21, on the same VM, `examples/kafka.json` (`apache/kafka:3.9.0`, one broker). A generic service starts empty and from nothing, so a lease is a start of the container, not a copy of a prepared state.

| | n | median | min..max |
|---|---|---|---|
| lease ready, serial | 3 | 3.26 s | 2.13..3.27 s |
| idle memory | | 270.6 MiB | |

The other generic services of that run (RabbitMQ, MongoDB, Elasticsearch) are in [services.md](services.md).

## Ten runs at once

Source: `bench/scale.sh`, run on 2026-12-21 (an earlier version of the script, see above) on the dedicated VM (docker 29.5.2, Ubuntu 24.04.4, 4 CPUs, 5.8 GiB), against the private Go service with 59 migrations. Script yes, tests no.

Ten runs at once, each in its own lease: 4 runs of group A, 3 of group B and 3 of a short group, 3 rounds. Each group was first run alone on one lease as a baseline (A 59.3 s, B 70.5 s, the short group 3.8 s, all exit 0).

| round | wall | runs with a PASS/FAIL set or exit code different from the baseline | VM used, peak (idle before) | VM available, minimum | containers, peak in total | leases up at once | host free memory, minimum |
|---|---|---|---|---|---|---|---|
| 1 | 97.6 s | 0 of 10 | 3143 MiB (422) | 2767 MiB | 2555 MiB | 10 | 56% |
| 2 | 99.7 s | 0 of 10 | 3102 MiB (432) | 2808 MiB | 2518 MiB | 10 | 42% |
| 3 | 99.7 s | 0 of 10 | 3112 MiB (442) | 2798 MiB | 2524 MiB | 10 | 46% |

The sum of the three kinds of baseline run one after another would be about 460 s (4 x 59.3 + 3 x 70.5 + 3 x 3.8). That figure is computed from the baselines, it was not measured. After every round: 0 leases left. The containers' total of 2518 to 2555 MiB is about 250 MiB per lease on average (total divided by 10), not a per-lease peak.

## The docker VM stopped and started under four leases

Source: `bench/restart.sh`, run once (n=1) on 2026-12-21 against a dedicated colima VM of 4 CPUs and 5.8 GiB, with the private service's profile. Script yes, profile no. What happened:

- Four leases were up (three from `up`, one from a `run` that executed `sleep 160; exit 5`). The VM stopped in 2.1 s and started again in 22.6 s.
- While the VM was down, `estol run -- true` and `estol ls` failed with exit 125 and the message "cannot reach docker", at once (0.1 s; an upper bound, that run was timed with a clock that adds 0.115 s).
- After the restart the four leases showed as `exited` (8 containers, all exited). A new lease worked at once (ready in 0.47 s, 0.8 s for the whole command).
- `gc`, after waiting out its two-minute guard, removed the 4 dead leases and pruned 0 golden images.
- The `run` that was in progress kept its command's exit code (5) and printed `LEASE ... LOST during the run`. The code prints that line only when the command's exit code is not 0.
- End state: 0 leases, 0 estol containers, 0 containers of any kind, 0 volumes in the daemon.

## Warm leases

Source: `bench/pool_bench.sh 5`, run on 2026-12-25 on the dedicated VM (docker 29.5.2, Ubuntu 24.04.4, 4 CPUs, 5.8 GiB), n=5 per service, each warm lease waiting 125 s before it was claimed. Script yes. The binary was the one of the commit that adds the pool. What the pool is: [pool.md](pool.md).

Kafka and Elasticsearch start empty here and Postgres and MySQL with a tiny schema; for runs with data loaded, see [below](#with-data-loaded-schema-and-fixtures). Both arms time `estol up --json` and then the wait until the first write is accepted (a row in Postgres and MySQL, a document in Elasticsearch, a record in Kafka); the index or topic is made before that write and is not timed. The cold arm and the claim arm use two state directories, so the cold arm cannot take a warm lease, and the cold arm ran while the warm leases of its batch aged. Medians, with the range in brackets, in seconds:

| service | cold start, up + first write | claim, up + first write | claim / cold | of that, `estol up` of the claim | making one warm lease (`pool fill`) | paused warm lease: docker stats | budget in `estol ls` |
|---|---|---|---|---|---|---|---|
| Postgres 16 | 0.393 [0.361-0.513] | 0.313 [0.270-0.330] | 0.80 | 0.249 | 0.56 | 64.6 MiB | 400 MiB |
| MySQL 8.4 | 0.714 [0.675-0.871] | 0.235 [0.226-0.257] | 0.33 | 0.179 | 0.78 | 235.7 MiB | 400 MiB |
| Kafka 3.9 (`examples/kafka.json`) | 2.494 [2.448-2.640] | 1.344 [1.332-1.427] | 0.54 | 1.158 | 3.55 | 282.7 MiB | 457 MiB |
| Elasticsearch 8.17 | 6.722 [6.621-7.358] | 0.443 [0.376-0.469] | 0.066 | 0.159 | 6.95 | 679.3 MiB | 685 MiB |

Every claim got a warm lease (5 of 5 per service) and no write failed. `estol ls`, one docker listing, which is the floor of any estol call, took 0.04 to 0.05 s. The differences of the medians in the table, which are the time a claim saves: Postgres 0.08 s, MySQL 0.48 s, Kafka 1.15 s and Elasticsearch 6.28 s.

The claim of Kafka is slower than the others because a claim waits for the profile's readiness check again after the unpause, and the `ready_cmd` of the example starts a Kafka client (a JVM). How much of the 1.16 s that is was not measured separately.

How much the Postgres claim saves moves with the load of the host. In this run the host was busy (1-minute load average 3.9 to 11.6, printed by the script before every batch; the VM 0.08 to 0.42) and the Postgres ratio was 0.80. A first run of an earlier build the same day, with the host at 3.3 to 7.5, gave 0.64, 0.32, 0.49 and 0.066 for the four services; and a Postgres-only comparison of the two builds (`SERVICES=pg AGE=60`, n=5, old, new, old, new, host load about 2.5) gave claim / cold of 0.67, 0.61, 0.63 and 0.62, with claim totals of 0.231, 0.219, 0.227 and 0.214 s, so the later build is not slower. Read the Postgres saving as 0.08 to 0.14 s.

The memory column is the sum of `docker stats` of the paused containers of one warm lease, read when the youngest of its batch was 125 s old: it counts the tmpfs of the data directory and the processes, not the page cache. A warm lease of Elasticsearch holds about all of the 685 MiB estol budgets for it (one of the five read 691 MiB, above it), a warm lease of MySQL or Kafka about three fifths, Postgres about a sixth.

A separate hold of one hour, with two warm leases each of MySQL, Kafka and Elasticsearch (a private sampler that reads the VM's own memory counters, not shipped, so not reproducible from this repository), found no growth in what they held (0.0 MiB change per lease over 13 samples) and gave 237, 289 and 684 MiB per warm lease, within 3% of the docker stats figures above. Six claims after that hour took 0.18 to 0.34 s for `estol up`; the Kafka of that sampler used a `ready_port` check, not the `ready_cmd` of `examples/kafka.json`.

### With data loaded: schema and fixtures

The table above starts Kafka and Elasticsearch empty and Postgres and MySQL with a tiny schema, so it measures the start of a service. A test run that needs data pays for the data as well. A warm lease is made from the same golden image as any lease, so what `migrate` or `init_sql_files` put into it is already there. This section compares three ways to have the data in a lease:

- **Load in every run**: `estol up` of an empty lease, then the load. The two times of each round are added up, from the rounds the script prints.
- **Snapshot**: `estol up` of a profile with `snapshot` and `migrate`. The golden image, built once, holds the loaded data directory.
- **Claim**: `estol pool fill`, the warm lease waits 125 s, then `estol up` takes it.

Source: `bench/services_seed.sh 5` for the load, `bench/services_snapshot.sh 5` for the other two, run one after the other for each row on 2026-12-25, on the same VM. The binary was built from the Go sources of commit 86043f6; its version string ends in `+dirty` because the bench script was edited at the time, and no Go file differed. The commands, one pair per row: `SVCS=mongo SCALE=1 MONGO_MEM_MIB=1024` (400000 documents), `SVCS=mongo SCALE=5 MONGO_MEM_MIB=2048` (2000000), `SVCS=es SCALE=1 ES_MEM_MIB=1536` (25000), `SVCS=es SCALE=20 ES_MEM_MIB=3072` (500000), with `POOL_BATCH=1` added for the snapshot script (one warm lease at a time). n=5 per cell and one warm-up round that is not counted. The data is the one of the two scripts (MongoDB: 20 collections with 3 indexes each; Elasticsearch: 5 indexes with a mapping, loaded by one `_bulk` client); its sizes are chosen there, not taken from a real suite. Seconds until `estol up` returns with the data in the lease, median [min-max]:

| data | load in every run | snapshot, `estol up` | claim | making a warm lease (`pool fill`) | paused warm lease holds | its budget in `estol ls` (v0.3.0) |
|---|---|---|---|---|---|---|
| MongoDB 7, 400000 documents | 2.73 [2.71-2.75] | 0.90 [0.90-0.91] | 0.39 [0.33-0.84] | 1.14 [1.02-1.69] | 397 MiB | 457 MiB |
| MongoDB 7, 2000000 documents | 11.19 [10.55-11.49] | 1.03 [1.01-1.11] | 0.35 [0.33-0.37] | 1.29 [1.15-1.30] | 515 MiB | 914 MiB |
| Elasticsearch 8.17, 25000 documents | 9.63 [8.77-10.14] | 7.68 [6.33-7.96] | 0.20 [0.17-0.24] | 6.30 [6.19-6.84] | 679 MiB | 685 MiB |
| Elasticsearch 8.17, 500000 documents | 12.27 [12.22-13.44] | 6.17 [6.13-6.24] | 0.23 [0.22-0.24] | 6.32 [6.29-6.35] | 712 MiB | 1371 MiB |

A count of the documents of the first collection or index followed every `estol up` of the snapshot and claim columns, the warm-ups included, and after every `estol reset` of the snapshot script: no count was wrong, and all 24 claims returned a warm lease. The count is not in the table; it added 0.14 to 0.34 s (medians of the per-round differences: 0.22 and 0.27 s after the MongoDB snapshot `up`, 0.34 and 0.31 s after the MongoDB claims, 0.14 to 0.17 s for Elasticsearch in both). The memory is `docker stats` of the paused containers at least 125 s after the lease was made, its range over the five leases at most 12 MiB wide.

- **A snapshot removes the load, a claim moves the start out of the run**: MongoDB starts in under a second, so the load is most of its cost and the snapshot already removes it (11.19 to 1.03 s with 2000000 documents); a claim takes off another 0.5 to 0.7 s, which `pool fill` spent earlier (1.1 to 1.3 s). Elasticsearch needs six to eight seconds to start with or without data, so the snapshot saves only the load (9.63 to 7.68 s with 25000 documents, 12.27 to 6.17 s with 500000) and the claim is where the time goes: 0.20 and 0.23 s, paid for by 6.3 s of `pool fill` beforehand. The start of an empty Elasticsearch lease took 7.70 and 6.08 s (medians of the seed runs of the two Elasticsearch rows).
- **Cost**: a paused warm lease of Elasticsearch holds 679 to 712 MiB while it waits, one of MongoDB 397 to 515 MiB. For the two large sets the budget in `estol ls` that these runs showed (v0.3.0), the weight estol gave the lease from the memory limit of the service, was above what the lease held (914 and 1371 MiB); since v0.4.0 the budget counts the data too ([services.md](services.md#containers-labels-limits)), so the MongoDB rows weigh more than the last column says, and an Elasticsearch snapshot with a lot of data can still hold more than its budget (its process holds more than a third of its limit). The hour-long hold above found no growth in the memory of leases without data; leases with data were not held that long.
- **Not interleaved, host not quiet**: the columns of a row were measured one after the other. The 1-minute load average of the host at the start of the eight runs was 1.4 to 19.2; the Elasticsearch 25000 snapshot and claim run started at 19.2, and its snapshot `up` ranged from 6.33 to 7.96 s. Compare the columns of one row. A first run of the same four rows earlier that day (two warm leases at a time for the two small rows, a load average of 5.0 to 10.7 at the start of its runs) gave the same order: the load arm 2.73 (3.47), 11.19 (12.64), 9.63 (8.71) and 12.27 s (14.28), the claim 0.39 (0.37), 0.35 (0.42), 0.20 (0.26) and 0.23 s (0.32); the first-run figure is in parentheses. The day before (v0.2.0), [services.md](services.md) measured the load and snapshot columns for the same data: its cells differ from these by up to 2.4 s in the load column (13.58 s for 2000000 MongoDB documents) and by up to 0.5 s in the snapshot column.
- **Load arm**: it starts one of estol's own leases (data directory in tmpfs, with the `command`, env and `memory` of the profile), so it does not include what a plain `docker run` would add or save.

SQL, a private service: one Go service with 59 migrations (76 tables in 9 schemas: everything outside `pg_catalog` and `information_schema`), Postgres and Redis. The same three arms (the golden image column is the snapshot), with the service's own migrate binary built beforehand for the load arm, n=5 and a warm-up that is not counted, six warm leases made at once (the first claim is the warm-up), a quiet host (load average 1.8 at the start of the wait). The harness is private and not in this repository, so this row cannot be reproduced from it. The second row includes one query that counts the tables, which every arm runs and which costs 0.16 s (golden image 0.63 against 0.47 s, claim 0.37 against 0.21 s):

| | load in every run | golden image, `estol up` | claim |
|---|---|---|---|
| `estol up` alone | 0.46 [0.45-0.48] (empty Postgres and Redis; the migrate binary then took 0.23 [0.22-0.25]) | 0.47 [0.46-0.48] | 0.21 [0.20-0.21] |
| up and the count of the tables | 0.86 [0.84-0.87] | 0.63 [0.62-0.64] | 0.37 [0.36-0.38] |

The golden image saves what the migrations cost (0.23 s; restoring the migrated data directory took the same time as starting an empty one within the spread, 0.47 against 0.46 s with overlapping ranges) and the claim saves the start of Postgres and Redis, another 0.26 s. Claim over load in every run is 0.42 and golden image over load 0.73 (printed by the harness, from the medians of the second row). A first run on a busy host (load average 5.7), with no warm-up dropped, gave 1.22, 0.81 and 0.49 s for the same row. The load arm is cheaper here than the usual way: its empty Postgres is itself restored from a golden image, which skips `initdb`, while a fresh Postgres container took 0.73 s to be ready in [Cold cost of a fresh container](#cold-cost-of-a-fresh-container-and-what-a-lease-costs-per-service) and the hand-written per-run harness 1.00 s per run in the first comparison, against 0.46 s of `estol up` plus 0.23 s of migrations here. The ratio of 0.42 is therefore the conservative one. This SQL row measures a schema only (the 59 migrations), no fixture rows; fixtures were loaded in the MongoDB and Elasticsearch rows of the table above and in the Postgres, MySQL and Kafka rows below.

**Postgres, MySQL and Kafka, with data a script of this repository makes.** The same three ways, run by `ROW=<row> bench/services_schema.sh 5`, one row at a time; the SQL data is made by `bench/schema_gen.py`, so anyone can regenerate it. For Postgres 16 (`postgres:16-alpine`) and MySQL 8.4 it is 60 tables, each with a key, a parent key (a foreign key to the first table in every table after it), a text payload and two secondary indexes, with 1000 or 10000 rows per table, written out as INSERT statements of 500 rows in one transaction. For Kafka 3.9 (`apache/kafka:3.9.0`) it is one topic of 3 partitions with 100000 or 1000000 records of 200 bytes (21 and 201 MiB in the data directory of the golden build). The six rows ran one after the other on 2026-12-27 on the same VM. n=5 per cell and one round that is not counted; n=3 for the golden build, and for `pool fill` and the memory of the warm lease in the Postgres and MySQL rows (those warm leases are made three at a time), n=5 for the memory and `pool fill` of Kafka (one at a time). The binary was built from the Go sources of commit `7aca157` (version `v0.3.1-0.20261227140532-7aca15705a2b`; no Go file differs from the tag v0.3.0), and the script of that commit made the numbers. The commit after it changes comments, the checks of arguments, of leftovers and of a daemon that does not answer, the handling of a signal, the text of the `migrate` command of the Kafka golden build when it does not find exactly one build container (otherwise the same commands run), and which Kafka calls count in the lists (a round counts only when every call worked; all did here); the changed script was run again only for one Postgres row and one Kafka row with N=1. Median [min-max]. The first three columns are seconds until `estol up` returns with the data in the lease (for the load arm, `up` plus the load), the golden build and `pool fill` are seconds of `estol golden` and `estol pool fill`, and the last two columns are MiB:

| data | load in every run (`up` + load) | snapshot, `estol up` | claim | golden build, first use | making a warm lease (`pool fill`) | paused warm lease holds | its budget in `estol ls` |
|---|---|---|---|---|---|---|---|
| Postgres 16, 60 tables of 1000 rows | 1.33 [1.23-1.39] | 0.42 [0.38-0.48] | 0.21 [0.19-0.22] | 4.64 [4.43-4.75] | 0.65 [0.61-0.69] | 99 MiB | 400 MiB |
| Postgres 16, 60 tables of 10000 rows | 6.82 [6.60-6.94] | 0.47 [0.46-0.68] | 0.26 [0.24-0.31] | 17.10 [16.79-17.13] | 0.78 [0.76-0.96] | 392 MiB | 400 MiB |
| MySQL 8.4, 60 tables of 1000 rows | 1.23 [1.16-1.30] | 0.70 [0.65-0.72] | 0.20 [0.19-0.25] | 9.78 [9.55-9.84] | 0.80 [0.78-0.85] | 260 MiB | 400 MiB |
| MySQL 8.4, 60 tables of 10000 rows (`memory` 1g) | 3.59 [3.57-3.68] | 0.77 [0.74-0.95] | 0.25 [0.21-0.28] | 17.58 [17.18-19.17] | 1.12 [1.11-1.12] | 861 MiB | 457 MiB |
| Kafka 3.9, 100000 records | 4.20 [4.17-5.23] | 3.27 [2.19-3.57] | 1.26 [1.18-1.41] | 6.06 [6.05-6.99] | 3.71 [3.48-3.80] | 306 MiB | 457 MiB |
| Kafka 3.9, 1000000 records | 5.43 [5.37-6.47] | 3.35 [2.25-3.36] | 1.07 [1.05-1.29] | 12.10 [10.85-12.14] | 3.53 [3.45-3.63] | 487 MiB | 457 MiB |

After every load, every `estol up` of the snapshot and every claim, the data was checked, the warm-up rounds included, and the check is not in the table. For Postgres and MySQL it counts the tables and the rows of the first and the last table, for Kafka it adds up the end offsets of the topic. No check found wrong data, and all 6 claims of every row got a warm lease (6 of 6). These are counts, not a comparison of the contents: the reads of Kafka count lines. The check took 0.04 to 0.07 s for Postgres and MySQL and 0.80 to 0.91 s for Kafka (a call of a Kafka tool, a JVM start included).

- **The snapshot removes the load, and with 10000 rows the load is most of the cost**: for Postgres with 10000 rows per table the load is 6.46 s of the 6.82 s, and `estol up` of the snapshot takes 0.47 s; for MySQL with 10000 rows 2.97 s of 3.59 s, and 0.77 s with the snapshot. For Postgres and MySQL a claim takes another 0.2 to 0.5 s off the `up` of the snapshot. With 1000 rows the load is smaller (0.91 s for Postgres, 0.55 s for MySQL) and MySQL gains the least: its snapshot is 0.53 s faster than the load per run (the ranges, 0.65-0.72 and 1.16-1.30, do not overlap), while the golden build took 9.78 s. Counted on the medians of this one run, with the golden build of n=3 and no run of it, the golden build is paid back after 6 runs for Postgres with 1000 rows, 3 with 10000, 19 for MySQL with 1000 rows, 7 with 10000, and 7 and 6 for the two Kafka sets (3 and 4 if the start of the snapshot is taken as equal to that of an empty broker, see below).
- **Kafka: the snapshot saves the load; its start could not be told from an empty broker's**: `estol up` of the snapshot took 3.27 [2.19-3.57] s with 100000 records and 3.35 [2.25-3.36] s with 1000000, and `estol up` of an empty broker, before the load, 2.11 [2.10-3.19] and 2.20 [2.13-3.27] s. In both arms the runs fall into two groups, 2.10 to 2.25 s and 3.15 to 3.57 s (3 and 4 of the 5 snapshot runs, 2 of 5 empty-broker runs in the upper group); the cause was not examined. Both arms have runs in both groups, so with n=5 the difference of the medians (2.11 against 3.27 s and 2.20 against 3.35 s) cannot be told from the spread between runs. What the snapshot takes away is the load step, 2.07 s for 100000 records and 3.23 s for 1000000 if the two starts are taken as equal (by the medians of up plus load against snapshot `up`, 0.93 and 2.08 s), and the ranges of up plus load and of the snapshot's `up` do not overlap (4.17-5.23 against 2.19-3.57, 5.37-6.47 against 2.25-3.36). A claim brings `up` to 1.26 s and 1.07 s, which is 2.94 s and 4.36 s under the load in every run; probably because it still runs the readiness check of the profile, a Kafka client, after the unpause (not isolated).
- **Kafka is usable after a claim**: after each check of the three arms a Kafka tool in the lease container wrote 100 records, read the first 100 records of partition 0 and read the new records of the partition that took most of them, and the end offsets of the topic had grown by exactly 100 in sum. This worked in every round, also in a lease taken from a warm lease that had been paused for at least 125 s. The medians of the three calls over the arms were 0.83 to 1.02 s (write), 0.85 to 0.94 s (first 100) and 1.36 to 1.44 s (new records). Each is a call of a Kafka tool with its JVM start, not the speed of Kafka, and the two reads should not be compared with each other: the second took about 0.5 s longer in every round, and the cause was not examined.
- **Cost**: a paused warm lease held 99 and 392 MiB (Postgres, 1000 and 10000 rows), 260 and 861 MiB (MySQL) and 306 and 487 MiB (Kafka), by `docker stats`. Two cells are above the budget the binary of these runs (v0.3.0) showed: MySQL with 10000 rows holds 861 MiB against 457 MiB (1.88 times), and Kafka with 1000000 records holds 487 MiB against 457 MiB (462 to 489 MiB over the five warm leases). The budget is worked out from the memory limit of the services, not from what they hold. Postgres with 10000 rows is close to its budget (392 against 400 MiB); the other three cells are under it (99 against 400, 260 against 400 and 306 against 457 MiB). What the cells hold is the data of the golden image plus what the process holds: the data directories of the six rows are 80, 372, 104, 701, 21 and 201 MiB (`docker run --rm --entrypoint du IMAGE -sk /golden` in each golden image), and the memory of the largest of the five warm leases of a row minus that is 19 and 20 MiB for Postgres, 157 and 160 for MySQL and 286 and 288 for Kafka, so the memory grows by 1.0 MiB per MiB of data in each of the three. Since v0.4.0 the budget counts the data (a third of the memory limit plus the data, at most the limit, and never below the budget by limits, [services.md](services.md#containers-labels-limits)); for these six rows it is 400, 628, 400, 1024, 457 and 542 MiB, none below what the lease held. The columns above show the v0.3.0 budget. The Postgres 10000-row cells were measured on images built before the `wal_recycle=off` change (docs/services.md, Postgres): in an image built since, that data directory is about 208 MiB smaller and the tmpfs of a lease right after start is 208 MiB lower, while the budget still counts the size the build read (372 MiB).
- **MySQL with 10000 rows did not load at the default 512m**: in two earlier runs of the same data, made with an earlier copy of the script, the load of the load arm stopped at 512m with `ERROR 1114 (HY000): The table 't21' is full`. A tmpfs of 512m is 320 MiB (the memory minus 192 MiB); how full it was was not recorded. The row above ran with `memory` 1g (a tmpfs of 832 MiB) in both profiles, which the script sets by default for this row (`SQL_MEM`); 768m was not tried. The other SQL rows ran at the defaults of 768m for Postgres and 512m for MySQL.
- **Kafka ran on a fixed port, and every call ran inside the lease**: `examples/kafka.json` has the port 0 (estol picks it), and the binary measured here (v0.3.0) refused a snapshot for a service with such a port (`port "main" is 0 (estol picks it): a service whose address is part of its data cannot have a snapshot`, from `estol check`). The script therefore derives a profile with a fixed port (41092). Later builds accept a snapshot with a port of 0 ([services.md](services.md#generic-services-with-a-snapshot)); the rows above ran with the fixed port, and the paragraph after them ran `bench/kafka_snapshot.sh` with a port estol picks. A fixed container port gets a random port on the host, which the broker does not advertise, so a client on the host should not be able to reach it (not tried); the load, the check and the use of the lease ran as `docker exec` in the lease container, and the `migrate` command of the golden build ran on the host and loaded the broker with `docker exec` in the build container. The load arm keeps its log directory in a tmpfs without a size set and the other two arms in the tmpfs of the snapshot (832 MiB), so the arms do not differ only in where the data comes from.
- **The load arm of Postgres and MySQL is cheap**: its empty lease is itself restored from a golden image of an empty schema (built in the first round), which skips the initialisation of the engine, as in the SQL paragraph above; the saving of the snapshot is therefore the conservative one. The empty broker of Kafka is a cold start.
- **One run, not interleaved, host not quiet**: each row is one run on one machine, so the ranges are the spread inside that run. The arms of a row ran one after the other. The 1-minute load average of the host at the start of the six rows, as the header of each row prints it, was 2.4 to 9.3, and 35 to 58% of its memory was free; it did not sleep (0 s in every row). Compare the columns of one row.

**Kafka with a snapshot on a port estol picks, and a client on the host** (`bench/kafka_snapshot.sh`, profile `examples/kafka-snapshot`: 1000 records of 100 bytes in the topic `events`, port 0). Three runs on 2026-12-28, the first with a private copy of the script and the other two with the script of this repository, one after the other on the same host. Each is n=5 after a warm-up round that is not counted, and 3 claims; seconds until `estol up` returns, median [min-max]:

| run | empty broker, `up` (`examples/kafka.json`, port 0) | snapshot, `up` | claim of a warm lease (waited 125 s) | golden build, once |
|---|---|---|---|---|
| 1 (private copy) | 2.46 [2.27-3.54] | 2.58 [2.42-3.82] | 1.31 [1.25-1.35] | 6.85 s |
| 2 | 2.16 [2.09-2.25] | 2.23 [2.22-3.46] | 1.20 [1.15-1.23] | 6.65 s |
| 3 | 2.10 [2.08-2.12] | 3.19 [2.15-3.25] | 1.03 [1.03-1.05] | 6.52 s |

After every `up` and every claim the topic was read two ways, not timed: by a client container on the host network of the VM (`kafka-get-offsets`), and from the host that runs the script by `bench/kafka_probe.py`, which sends two requests of the Kafka protocol (Metadata and ListOffsets) and connects to the address the broker advertises. It is a probe of the protocol, not a Kafka client. Every read of both kinds found `events:0:1000`, so a client on the host reaches a snapshot of Kafka that has a port estol picked. As in the rows above, the starts fall into a quicker group (2.1 to 2.9 s) and a slower one (3.1 s and more). The snapshot start was in the slower group in 7 of its 15 starts (2, 2 and 3 per run) and the empty broker's in 1 of its 15, so in these runs a snapshot of Kafka took about 1 s longer than an empty broker in some starts and not in others, and the medians of the arms differ by 0.12, 0.07 and 1.09 s; why was not examined. A fourth run, made while the disk of the VM was nearly full, is not in the table: it had the empty broker at 3.63 [2.42-4.06] s (4 of 5 slower), the snapshot at 2.65 [2.47-3.12] s and a golden build of 9.65 s, which shows how far the slow group moves under such conditions. The claim is about 1 s below `up` in every run. Paused, the three warm leases held 855 to 858 MiB together (about 285 MiB each, with 1 MiB of data); the budget of each is 457 MiB. The host was in use during these runs.

| run | empty broker, `up` (`examples/kafka.json`, port 0) | snapshot, `up` | claim of a warm lease (waited 125 s) | golden build, once |
|---|---|---|---|---|
| 1 (private copy) | 2.46 [2.27-3.54] | 2.58 [2.42-3.82] | 1.31 [1.25-1.35] | 6.85 s |
| 2 | 2.16 [2.09-2.25] | 2.23 [2.22-3.46] | 1.20 [1.15-1.23] | 6.65 s |
| 3 | 3.63 [2.42-4.06] | 2.65 [2.47-3.12] | 1.37 [1.24-1.79] | 9.65 s |

After every `up` and every claim the topic was read two ways, not timed: by a client container on the host network of the VM (`kafka-get-offsets`), and from the host that runs the script by `bench/kafka_probe.py`, which sends two requests of the Kafka protocol (Metadata and ListOffsets) and connects to the address the broker advertises. It is a probe of the protocol, not a Kafka client. Every read of both kinds in the three runs found `events:0:1000`, so a client on the host reaches a snapshot of Kafka that has a port estol picked. As in the rows above, the starts fall into a quicker group (about 2.2 to 2.9 s) and a slower one (3.3 s and more): 5 of the 15 snapshot starts and 5 of the 15 empty-broker starts of the three runs were in the slower group, so the snapshot does not start more slowly than an empty broker, and the third run shows that the spread between runs (the median of the empty broker went from 2.16 to 3.63 s, with a golden build that took 9.65 s instead of 6.65 s) is larger than the difference between the arms. The claim is about 1 s below `up` in every run. Paused, the three warm leases held 854 to 856 MiB together (about 285 MiB each, with 1 MiB of data); the budget of each is 457 MiB. The host was in use during these runs.

**A VM that is nearly full** (the same MySQL 8.4 with 60 tables of 10000 rows and `memory` 1g, and Postgres 16 with the same data, on the VM of 5911 MiB whose budget is 5311 MiB; two runs of one script on 2026-12-28, which agree). Cold starts: `estol up` of the MySQL profile admitted 5 leases (5 x 1024 MiB of 5311 MiB budgeted) and refused the sixth, with `no capacity: a lease of this profile is budgeted 1024 MiB, and the 5 running hold 5120 of the 5311 MiB there are`. The five running leases held 868 to 877 MiB each by `docker stats` (4354 MiB and 4344 MiB together), the VM had 4804 and 4810 MiB in use and 1107 and 1100 MiB available, no container was OOM-killed, and every lease had its data (10000 rows in the first and the last table). The budget of v0.3.0, 457 MiB for this lease, would have admitted min(12, 5311 / 457) = 11 leases, which at 869 MiB each is 9559 MiB in a VM of 5911 MiB; that case was not run, it is arithmetic from the measured holds. The pool: `estol pool fill -n 5` made 4 warm leases and logged `pool of 5 not reached: one more warm lease would leave no room for a lease of this profile`; the four held 859 to 862 MiB each while paused (3440 and 3441 MiB together, 1979 and 1980 MiB of the VM available). One claim got its data. Then two Postgres leases (628 MiB each): the first fitted (4724 of 5311 MiB) and nothing was removed; the second did not fit, so `up` logged `making room: removing the pooled lease ...` and removed the oldest warm lease of the MySQL profile (4328 MiB budgeted afterwards, two warm leases left). Both Postgres leases had their data, no container was OOM-killed, and the host had 49 to 51% of its memory free after the runs. This ran with 5 leases of one kind of data and with two profiles in one state directory; other mixes were not tried. The script is private and not in this repository, so this row cannot be reproduced from it.

Still not measured: the memory of a running lease for the other rows of this section (only MySQL with 10000 rows was measured running, 868 to 877 MiB against 859 to 862 MiB paused); an old-budget VM driven to its OOM limit (arithmetic only, above); several snapshot services in one lease against a full VM; and two checkouts or two users filling pools on one VM.

## Repeating a race, and why a lease is not a load test

Both parts were measured on 2026-12-24 on the dedicated VM (4 CPUs, 6 GiB) with estol v0.2.0 and `postgres:16-alpine`, on a machine that was doing other work (load average about 6).

### A race, tried 480 times

Source: `bench/race.sh`. The example is [`examples/race`](../examples/race): a coupon with one use left, and a transaction that reads `uses_left`, decides, and then writes. `redeem.sql` lacks the lock, `redeem_fixed.sql` has `SELECT ... FOR UPDATE`. One try is a new lease in which pgbench lets two customers redeem the coupon at the same moment. It fails when both get it. 40 tries per cell, 3 rounds.

| round | without the lock, 1 at a time | without the lock, 8 at once | with the lock, 1 at a time | with the lock, 8 at once |
|---|---|---|---|---|
| 1 | 40 of 40 raced, 26.1 s | 40 of 40 raced, 8.3 s | 0 of 40 raced, 23.9 s | 0 of 40 raced, 7.8 s |
| 2 | 40 of 40 raced, 24.3 s | 40 of 40 raced, 8.0 s | 0 of 40 raced, 23.8 s | 0 of 40 raced, 8.1 s |
| 3 | 40 of 40 raced, 23.1 s | 38 of 40 raced, 7.5 s | 0 of 40 raced, 21.8 s | 0 of 40 raced, 7.1 s |

Without the lock the race showed in 238 of 240 tries, with it in 0 of 240. The median for 40 tries without the lock is 24.3 s one after another and 8.0 s with eight at once. An earlier run of the loop in the README showed it in 36 of 40.

What this does and does not say:

- Every try needs the coupon unused, so on one shared database the test can only be tried once before someone resets the data. A new lease per try is what makes the repetition possible, and separate databases are what makes it possible in parallel.
- This race is easy to hit: pgbench connects both customers first and starts them together, and the gap between the read and the write is a round trip. A race in an application will show less often.
- estol does not look for races and does not control the timing. It gives each try the same start. 0 of 240 shows that this lock closes this race under this test, not that the code has none.

### Hard conditions

`args` and `memory` in the profile set them per lease. Checked by hand with `max_connections=8`, `lock_timeout=50ms`, `statement_timeout=500ms`, `fsync=on` and 256 MiB of memory: 20 clients got `FATAL: sorry, too many clients already`, and a second `SELECT ... FOR UPDATE` got `canceling statement due to lock timeout`. `args` replaces all of estol's defaults, not only the ones you name. estol has no setting for a CPU limit, a slow disk or a slow network.

### pgbench: throughput in a lease

Source: `bench/tps.sh`. pgbench's own test at scale 10, 8 clients, 10 s, run inside the container.

| | transactions per second |
|---|---|
| one lease (n=3) | 31,838, 31,990, 32,901 |
| four leases at once, each of them (3 rounds) | 6,047 to 6,906 |
| a plain `postgres:16-alpine` container with its default settings (n=3) | 16,417, 16,605, 17,728 |

A lease alone is about twice as fast as the plain container, because its data directory is in memory and `fsync` and `synchronous_commit` are off. With four leases at once each gets about a fifth of that, because they share four CPUs. So a throughput or latency figure from a lease says little about a production server, in either direction. Use a lease to see what breaks under load. To measure how much a system can serve, use hardware and settings like the real ones, with nothing else running.

## Limits of these measurements

- One machine (Apple M4 Pro, 24 GB), one dedicated VM size (4 CPU, 6 GiB), docker 29.5.2. Linux, Docker Desktop, OrbStack and Intel Macs were not measured.
- One test subject for the comparison: a private Go service with 59 migrations and Postgres plus Redis. Other databases and services were measured only as single-lease timings. For a suite that runs for many minutes, the provisioning figures matter little. They matter for many short runs.
- The groups are the ones named; the other groups of the suite were not run in all arms.
- tmpl and perrun are the benchmark author's implementations of the usual approaches, not a library. A different harness could be cheaper or dearer. The testcontainers library was not run.
- estol's containers have memory limits and the others do not, and compose is stock Postgres. No control that equalises these was run.
- The memory figure of the comparison is the VM's `used` memory increase during a round, sampled every 0.3 s from outside. Test binaries run on the host and are not in it.
- The Postgres lease took 0.30 to 0.44 s (median 0.41 s) to be ready in the services bench, 0.43 to 0.65 s (median 0.45 s) in the lease bench with 59 migrations, and 0.46 to 0.56 s in the comparison. The comparison number is the whole `up` with Redis and the golden check. Two clusters were seen in the first; the cause was not examined.
- The comparison has no drift check at the end (the first arm was not repeated), and n is 5 at most (3 in the heavy run, 2 in the patched run). Do not read differences smaller than the printed ranges.
- Memory peaks were measured with `shared_buffers=128MB`. The current default is 32MB, which in the variants run took 6.4% off the sum of peaks. Nothing was re-measured with the new default except as the `shared_buffers=32MB` rows.
- The restart test is a single run (n=1). The ten-run test has 3 rounds.
- Warm leases: one full run of the script (n=5 per service), on one VM, with the host at a load of 4 to 12 while it ran; the Postgres figures changed between runs by more than the range of one run. A claim was measured on a warm lease that waited about two minutes, not hours. What a warm lease does to a service that depends on the clock was not measured, and Docker Desktop, OrbStack and Linux hosts were not tried.
