#!/usr/bin/env bash
# Why a throughput number from a lease is not a load test result: pgbench (scale 10, 8 clients, 10 s) in one lease,
# in PAR leases at once, and in a plain postgres container with the image's own settings.
# Usage: bench/tps.sh   (N=3 PAR=4)
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
. "$HERE/daemon.sh"   # sets AB, the estol binary (default ./estol), and the docker daemon
cd "$HERE/../examples/race"
bench() { docker exec "$1" pgbench -i -s 10 -q -U admin shop >/dev/null 2>&1; docker exec "$1" pgbench -n -c 8 -j 4 -T 10 -U admin shop 2>/dev/null | awk '/^tps/ {printf "%.0f\n", $3}'; }
export -f bench
in_lease() { "$AB" run -- bash -c 'bench "agentbed-$ESTOL_LEASE-db"' 2>/dev/null; }
echo "one lease:"; for _ in $(seq "${N:-3}"); do in_lease; done
for r in $(seq "${N:-3}"); do echo "${PAR:-4} leases at once, round $r:"; for _ in $(seq "${PAR:-4}"); do in_lease & done; wait; done
echo "plain container:"
trap 'docker rm -f -v estol-bench-plain >/dev/null 2>&1' EXIT
for _ in $(seq "${N:-3}"); do
  docker rm -f -v estol-bench-plain >/dev/null 2>&1 || true
  docker run -d --pull never --name estol-bench-plain -e POSTGRES_PASSWORD=x -e POSTGRES_USER=admin -e POSTGRES_DB=shop postgres:16-alpine >/dev/null
  until docker exec estol-bench-plain psql -h 127.0.0.1 -U admin -d shop -c 'select 1' >/dev/null 2>&1; do sleep 0.3; done
  bench estol-bench-plain
done
