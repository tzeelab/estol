#!/usr/bin/env bash
# Cost of each kind of service: golden build time, lease ready time (serial, n times), idle memory and data directory size.
# Usage: services_bench.sh [N=5]      env: AB (estol binary, default ./estol), EXT=1 (also kafka, rabbitmq, mongo, elasticsearch)
# Needs postgres:16-alpine, mysql:8.4, redis:7-alpine and memcached:alpine in the daemon (daemon.sh picks it, as the other
# benches); with EXT=1 also apache/kafka:3.9.0, rabbitmq:alpine, mongo:7 and docker.elastic.co/elasticsearch/elasticsearch:8.17.0.
# It makes a throw-away git repository in a temporary directory and takes the SQL files from ../testdata.
# The memory lines select containers named agentbed-<lease>-<service> (the stored name prefix). Needs perl, python3 and git.
set -u
N=${1:-5}; HERE=$(cd "$(dirname "$0")" && pwd)
. "$HERE/daemon.sh"
tmp=$(mktemp -d) || exit 2; trap 'rm -rf "$tmp"' EXIT
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }  # not python: its start-up time would sit inside every interval
med() { sort -n | awk '{a[NR]=$1} END {m = (NR % 2) ? a[(NR+1)/2] : (a[NR/2] + a[NR/2+1]) / 2; printf "n=%d min=%.2f median=%.2f max=%.2f", NR, a[1], m, a[NR]}'; }
repo=$tmp/repo; mkdir -p $repo/testdata; cp "$HERE/../testdata/init.sql" "$HERE/../testdata/mysql_init.sql" $repo/testdata/
echo "$(now)" > $repo/testdata/nonce   # a golden key of its own every run, so the build is timed
git -C $repo init -q
PG='"pg":{"kind":"postgres","init_sql_files":["testdata/init.sql"]}'
MY='"db":{"kind":"mysql","init_sql_files":["testdata/mysql_init.sql"]}'
RD='"cache":{"kind":"redis"}'
MC='"mc":{"kind":"generic","image":"memcached:alpine","ports":{"main":11211},"command":["-m","16"]}'
echo '{"name":"bench-pg","services":{'$PG'},"key_paths":["testdata"]}' > $tmp/pg.json
echo '{"name":"bench-mysql","services":{'$MY'},"key_paths":["testdata"]}' > $tmp/mysql.json
echo '{"name":"bench-redis","services":{'$RD'}}' > $tmp/redis.json
echo '{"name":"bench-memcached","services":{'$MC'}}' > $tmp/memcached.json
echo '{"name":"bench-all","services":{'$PG,$MY,$RD,$MC'},"key_paths":["testdata"]}' > $tmp/all.json
echo "# $(date -u +%FT%TZ) serial n=$N; daemon ${ESTOL_DOCKER_HOST:-current context}; $($AB doctor 2>/dev/null | head -1)"
cd $repo
for k in pg mysql redis memcached all; do
  P=$tmp/$k.json
  echo "--- $k: $(python3 -c 'import json,sys;print(" + ".join("%s (%s)" % (n, s["kind"]) for n, s in json.load(open(sys.argv[1]))["services"].items()))' $P)"
  t0=$(now); "$AB" golden --profile $P >/dev/null 2>$tmp/golden.err || { echo "  golden FAILED: $(tail -3 $tmp/golden.err)"; continue; }
  python3 -c "print('  golden build (or find): %.1f s' % ($(now)-$t0))"
  for i in $(seq 1 "$N"); do
    s=$(now); id=$("$AB" up --profile $P --json 2>/dev/null | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])'); e=$(now)
    python3 -c "print(round($e-$s,2))" >> $tmp/serial; "$AB" down "$id" >/dev/null
  done
  echo "  lease up, serial: $(med < $tmp/serial) s"; rm -f $tmp/serial
  id=$("$AB" up --profile $P --json 2>/dev/null | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])'); sleep 5
  docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' | grep "^agentbed-$id-" | sed "s/agentbed-$id-/  idle memory of /; s/ \/ .*//"
  for c in $(docker ps --filter "name=agentbed-$id-" --format '{{.Names}}'); do
    case $c in *-pg) d=/var/lib/postgresql/data;; *-db) d=/var/lib/mysql;; *) continue;; esac
    echo "  data dir of ${c#agentbed-$id-}: $(docker exec $c df -m $d | tail -1 | awk '{print $3 " MiB used of " $2 " MiB tmpfs"}')"
  done
  "$AB" down "$id" >/dev/null
done
if [ -n "${EXT:-}" ]; then # EXT=1: messaging, document and search services, as generic services (images must be present)
  kafka=$(python3 -c 'import json,sys;print(json.dumps(json.load(open(sys.argv[1]))["services"]["kafka"]))' "$HERE/../examples/kafka.json")
  echo '{"name":"bench-kafka","services":{"kafka":'"$kafka"'}}' > $tmp/kafka.json
  echo '{"name":"bench-rabbitmq","services":{"mq":{"kind":"generic","image":"rabbitmq:alpine","ports":{"amqp":5672},"memory":"512m","ready_timeout":120}}}' > $tmp/rabbitmq.json
  echo '{"name":"bench-mongo","services":{"mongo":{"kind":"generic","image":"mongo:7","ports":{"mongo":27017},"memory":"1g","ready_timeout":90,"command":["--wiredTigerCacheSizeGB","0.25"]}}}' > $tmp/mongo.json
  echo '{"name":"bench-es","services":{"es":{"kind":"generic","image":"docker.elastic.co/elasticsearch/elasticsearch:8.17.0","ports":{"http":9200},"memory":"1536m","ready_timeout":180,"env":{"discovery.type":"single-node","xpack.security.enabled":"false","ES_JAVA_OPTS":"-Xms256m -Xmx512m"},"ready_cmd":["curl","-sf","localhost:9200/_cluster/health"]}}}' > $tmp/es.json
  for k in kafka rabbitmq mongo es; do
    P=$tmp/$k.json
    echo "--- $k (generic)"
    for i in $(seq 1 "$N"); do
      s=$(now); id=$("$AB" up --profile $P --json 2>$tmp/up.err | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])' 2>/dev/null); e=$(now)
      if [ -z "$id" ]; then echo "  up FAILED: $(tail -3 $tmp/up.err)"; break; fi
      python3 -c "print(round($e-$s,2))" >> $tmp/serial
      if [ "$i" = "$N" ]; then sleep 5; docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' | grep "^agentbed-$id-" | sed "s/agentbed-$id-/  idle memory of /; s/ \/ .*//"; fi
      "$AB" down "$id" >/dev/null
    done
    [ -s $tmp/serial ] && echo "  lease up, serial: $(med < $tmp/serial) s"; rm -f $tmp/serial
  done
fi
echo "--- end: $("$AB" ls | tail -1)"
