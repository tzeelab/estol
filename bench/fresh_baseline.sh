#!/usr/bin/env bash
# Baseline for the lease numbers: what a test run pays when it starts a fresh container itself (what testcontainers or a
# compose file does): `docker run` of the stock image until the server answers, no migrations yet. Same daemon as estol.
# Usage: fresh_baseline.sh [N=5]    Needs postgres:16-alpine, mysql:8.4 and redis:7-alpine in the daemon (daemon.sh picks it).
# Needs perl (for the clock) and python3.
set -u
N=${1:-5}; HERE=$(cd "$(dirname "$0")" && pwd)
. "$HERE/daemon.sh"
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }  # not python: its start-up time would sit inside every interval
med() { sort -n | awk '{a[NR]=$1} END {m = (NR % 2) ? a[(NR+1)/2] : (a[NR/2] + a[NR/2+1]) / 2; printf "n=%d min=%.2f median=%.2f max=%.2f", NR, a[1], m, a[NR]}'; }
tmp=$(mktemp -d) || exit 2; trap 'docker rm -fv estol-fresh >/dev/null 2>&1; rm -rf "$tmp"' EXIT
echo "# $(date -u +%FT%TZ) fresh container to ready, serial n=$N; daemon ${ESTOL_DOCKER_HOST:-current context}"
probe() { # name, then the readiness command
  local name=$1; shift
  for i in $(seq 1 "$N"); do
    docker rm -fv estol-fresh >/dev/null 2>&1
    s=$(now)
    case $name in
      postgres) docker run -d --name estol-fresh --memory 768m -e POSTGRES_PASSWORD=admin -e POSTGRES_USER=admin -p 127.0.0.1::5432 postgres:16-alpine >/dev/null
                until docker exec estol-fresh pg_isready -h 127.0.0.1 -U admin >/dev/null 2>&1; do sleep 0.05; done;;
      mysql)    docker run -d --name estol-fresh --memory 512m -e MYSQL_ROOT_PASSWORD=root -p 127.0.0.1::3306 mysql:8.4 >/dev/null
                until docker exec -e MYSQL_PWD=root estol-fresh mysql --protocol=tcp -h127.0.0.1 -uroot -e 'select 1' >/dev/null 2>&1; do sleep 0.05; done;;
      redis)    docker run -d --name estol-fresh --memory 128m -p 127.0.0.1::6379 redis:7-alpine >/dev/null
                until docker exec estol-fresh redis-cli ping 2>/dev/null | grep -q PONG; do sleep 0.05; done;;
    esac
    e=$(now); python3 -c "print(round($e-$s,2))" >> $tmp/t
  done
  echo "  $name fresh, to ready: $(med < $tmp/t) s"; rm -f $tmp/t
}
for k in postgres mysql redis; do probe $k; done
docker rm -fv estol-fresh >/dev/null 2>&1
echo "--- end: containers named estol-fresh: $(docker ps -aq --filter name=estol-fresh | wc -l | tr -d ' ')"
