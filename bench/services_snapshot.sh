#!/usr/bin/env bash
# The snapshot of generic services as estol builds it: MongoDB and Elasticsearch, seeded by a `migrate` command from a
# fixture, then `estol up` (the data is there when it returns) and `estol reset` (the same data back, on the same host
# port). Times are wall clock of the estol command, one lease at a time. Repetition 0 is a warm-up and not reported.
# Usage: services_snapshot.sh [N=3]   env: AB (estol binary, default ./estol), the daemon as in daemon.sh, SVCS ("mongo es"),
#                                     SCALE (1: 400000 MongoDB documents, 25000 Elasticsearch documents), HOST_MIN_FREE (20),
#                                     MONGO_MEM_MIB (1024: memory limit of MongoDB; SCALE=5 needs 2048)
# Each round of the golden build removes the golden image first, so the build time is a first use, not a cache hit.
# Needs mongo:7 and docker.elastic.co/elasticsearch/elasticsearch:8.17.0 in the daemon (nothing is pulled), perl, python3,
# and curl on the host (Elasticsearch is loaded from the host with _bulk; MongoDB through a throwaway mongo:7 container).
set -u
N=${1:-3}; HERE=$(cd "$(dirname "$0")" && pwd)
. "$HERE/daemon.sh"
SVCS=${SVCS:-"mongo es"}; SCALE=${SCALE:-1}; HOST_MIN_FREE=${HOST_MIN_FREE:-20}; MMIB=${MONGO_MEM_MIB:-1024}
tmp=$(mktemp -d) || exit 2
ID=
cleanup() { [ -z "$ID" ] || "$AB" down "$ID" >/dev/null 2>&1; rm -rf "$tmp"; }
trap cleanup EXIT
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }
med() { sort -n | awk '{a[NR]=$1} END {printf "n=%d min=%.2f median=%.2f max=%.2f", NR, a[1], a[int((NR+1)/2)], a[NR]}'; }
host_free() { memory_pressure 2>/dev/null | awk '/free percentage/ {gsub(/%/,"",$5); print $5}'; }
guard() { f=$(host_free); if [ -n "$f" ] && [ "$f" -lt "$HOST_MIN_FREE" ]; then echo "host memory free $f% < $HOST_MIN_FREE%: stopping" >&2; exit 3; fi; }

mongo_files() {
  perl -e 'print "const SCALE = $ARGV[0];\n"' "$SCALE" > fixtures/seed.js
  cat >> fixtures/seed.js <<'EOF'
const d = db.getSiblingDB('app');
for (let c = 0; c < 20; c++) {
  const col = d['c' + c];
  col.createIndex({a: 1}); col.createIndex({b: 1, c: -1}); col.createIndex({d: 1});
  for (let k = 0; k < 4 * SCALE; k++) {
    const batch = [];
    for (let i = 0; i < 5000; i++) { const n = k * 5000 + i; batch.push({a: n, b: 'user' + (n % 1000), c: n * 0.5, d: new Date(1.7e12 + n * 1000), pad: 'x'.repeat(60)}); }
    col.insertMany(batch);
  }
}
EOF
  sed "s/__MEM__/${MMIB}m/" > .estol.json <<'EOF'
{"name":"bench-snap-mongo","services":{"mongo":{"kind":"generic","image":"mongo:7","ports":{"mongo":27017},"memory":"__MEM__","ready_timeout":90,
  "command":["--wiredTigerCacheSizeGB","0.25"],"snapshot":"/data/db"}},
 "migrate":[["sh","-c","docker run -i --rm --pull never --network host mongo:7 mongosh --quiet --port \"$MONGO_PORT\" < fixtures/seed.js"]],
 "key_paths":["fixtures"],"env":{"MONGO_PORT":"{mongo_port}"}}
EOF
}
es_files() {
  python3 - "$SCALE" <<'EOF'
import json, sys
n = 5000 * int(sys.argv[1])
with open("fixtures/bulk.ndjson", "w") as f:
    for x in range(5):
        for i in range(n):
            f.write(json.dumps({"index": {"_index": "idx%d" % x, "_id": i}}) + "\n")
            f.write(json.dumps({"a": i, "b": "user%d" % (i % 1000), "c": i * 0.5, "pad": "x" * 60}) + "\n")
EOF
  cat > .estol.json <<'EOF'
{"name":"bench-snap-es","services":{"es":{"kind":"generic","image":"docker.elastic.co/elasticsearch/elasticsearch:8.17.0","ports":{"http":9200},"memory":"1536m","ready_timeout":180,
  "env":{"discovery.type":"single-node","xpack.security.enabled":"false","ES_JAVA_OPTS":"-Xms256m -Xmx512m"},
  "ready_cmd":["curl","-sf","localhost:9200/_cluster/health?wait_for_status=yellow&timeout=1s"],"snapshot":"/usr/share/elasticsearch/data"}},
 "migrate":[["sh","-c","curl -sf -H 'Content-Type: application/x-ndjson' -XPOST \"localhost:$ES_PORT/_bulk?refresh=true\" --data-binary @fixtures/bulk.ndjson | grep -q '\"errors\":false' && curl -sf -XPOST \"localhost:$ES_PORT/_flush?wait_if_ongoing=true\" >/dev/null"]],
 "key_paths":["fixtures"],"env":{"ES_PORT":"{es_port}"}}
EOF
}
# count NAME: the documents of the first collection / index; empty when it is not there (or not recovered yet)
count() {
  case $svc in
    mongo) docker exec "$1" mongosh --quiet --eval 'db.getSiblingDB("app").c0.countDocuments({})' 2>/dev/null | tail -1 ;;
    es) docker exec "$1" curl -s localhost:9200/idx0/_count | python3 -c 'import json,sys; print(json.load(sys.stdin)["count"])' 2>/dev/null ;;
  esac
}
wipe() {
  case $svc in
    mongo) docker exec "$1" mongosh --quiet --eval 'db.getSiblingDB("app").dropDatabase()' >/dev/null 2>&1 ;;
    es) docker exec "$1" curl -s -XDELETE localhost:9200/idx0 >/dev/null 2>&1 ;;
  esac
}

echo "== estol snapshot of generic services $(date -u +%FT%TZ), n=$N, SCALE=$SCALE, binary $("$AB" version), host free $(host_free)%"
for svc in $SVCS; do
  mkdir -p "$tmp/$svc/fixtures"; cd "$tmp/$svc" || exit 2
  case $svc in mongo) mongo_files; want=$((20000 * SCALE));; es) es_files; want=$((5000 * SCALE));; *) echo "unknown service $svc" >&2; exit 2;; esac
  gold=(); tag=
  for r in $(seq 1 "$N"); do
    guard; [ -z "$tag" ] || docker rmi "$tag" >/dev/null 2>&1
    t0=$(now); tag=$("$AB" golden 2>"$tmp/golden.log" | tail -1) || { cat "$tmp/golden.log" >&2; exit 1; }; t1=$(now)
    gold+=("$(perl -e "printf '%.2f', $t1 - $t0")")
  done
  data=$(grep -o '[0-9]* MiB of data in [^ ]* (tmpfs of a lease: [0-9]* MiB)' "$tmp/golden.log" | tail -1)
  ups=(); resets=(); bad=0; moved=0
  for r in $(seq 0 "$N"); do
    guard
    t0=$(now); out=$("$AB" up --json 2>/dev/null); t1=$(now)
    ID=$(printf '%s' "$out" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])') || { echo "up failed" >&2; exit 1; }
    c=agentbed-$ID-$svc; got=$(count "$c"); [ "$got" = "$want" ] || { bad=$((bad+1)); echo "  round $r: after up the count is '$got', want $want"; }
    port0=$(docker port "$c" | head -1)
    wipe "$c"; [ -z "$(count "$c")" ] || [ "$(count "$c")" = 0 ] || { bad=$((bad+1)); echo "  round $r: the data was not removed"; }
    t2=$(now); "$AB" reset "$ID" >/dev/null 2>"$tmp/reset.log" || { cat "$tmp/reset.log" >&2; exit 1; }; t3=$(now)
    got=$(count "$c"); [ "$got" = "$want" ] || { bad=$((bad+1)); echo "  round $r: after reset the count is '$got', want $want"; }
    [ "$(docker port "$c" | head -1)" = "$port0" ] || moved=$((moved+1))
    "$AB" down "$ID" >/dev/null; ID=
    if [ "$r" -gt 0 ]; then ups+=("$(perl -e "printf '%.2f', $t1 - $t0")"); resets+=("$(perl -e "printf '%.2f', $t3 - $t2")"); fi
  done
  echo "-- $svc: ${data:-no size line}; $want documents in the first collection or index"
  echo "   golden build (first use):  $(printf '%s\n' "${gold[@]}" | med)   runs: ${gold[*]}"
  echo "   estol up, data is there:   $(printf '%s\n' "${ups[@]}" | med)   runs: ${ups[*]}"
  echo "   estol reset, same port:    $(printf '%s\n' "${resets[@]}" | med)   runs: ${resets[*]}"
  echo "   wrong counts: $bad, host port changed by reset: $moved"
  docker rmi "$tag" >/dev/null 2>&1
done
echo "daemon after: $(docker ps -aq | wc -l | tr -d ' ') containers, $(docker volume ls -q | wc -l | tr -d ' ') volumes"
