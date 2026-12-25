#!/usr/bin/env bash
# The snapshot of generic services as estol builds it: MongoDB and Elasticsearch, seeded by a `migrate` command from a
# fixture, then `estol up` (the data is there when it returns) and `estol reset` (the same data back, on the same host
# port). Times are wall clock of the estol command, one lease at a time. Repetition 0 is a warm-up and not reported.
# Usage: services_snapshot.sh [N=3]   env: AB (estol binary, default ./estol), the daemon as in daemon.sh, SVCS ("mongo es"),
#                                     SCALE (1: 400000 MongoDB documents, 25000 Elasticsearch documents), HOST_MIN_FREE (20),
#                                     MONGO_MEM_MIB (1024: memory limit of MongoDB; SCALE=5 needs 2048),
#                                     ES_MEM_MIB (1536: memory limit of Elasticsearch; SCALE=20 and 80 were run with 3072)
# Each round of the golden build removes the golden image first, so the build time is a first use, not a cache hit.
# Then the claim of a warm lease (docs/pool.md) from the same golden image, the same data and the same check: `estol pool fill`, the lease waits
# POOL_AGE seconds (125), then `estol up --json` takes it. Reported: the time of `up`, the time of `up` plus one count query, the time of one `pool fill`,
# whether the lease returned was one of the warm ones, and the memory a paused warm lease holds (docker stats) against its budget in `estol ls`.
# Env for it: POOL=0 leaves it out, POOL_AGE (125), POOL_BATCH (2: warm leases made at once and waited for together; 1 for a large data set,
# whose paused leases hold hundreds of MiB). One more claim than N is made first and not reported (the warm-up).
# The first batch is the warm-up for the claim, the fill time and the memory: with N+1 <= POOL_BATCH the fill and memory lines print n=0.
# estol uses a state directory of its own for each service (a temporary one), so no pool file of another run or of the machine is touched.
# One run at a time per daemon: the cleanup removes every container of the two profiles `bench-snap-mongo` and `bench-snap-es`.
# Needs mongo:7 and docker.elastic.co/elasticsearch/elasticsearch:8.17.0 in the daemon (nothing is pulled), perl, python3,
# and curl on the host (Elasticsearch is loaded from the host by es_fixture.py; MongoDB through a throwaway mongo:7 container).
set -u
N=${1:-3}; HERE=$(cd "$(dirname "$0")" && pwd)
. "$HERE/daemon.sh"
SVCS=${SVCS:-"mongo es"}; SCALE=${SCALE:-1}; HOST_MIN_FREE=${HOST_MIN_FREE:-20}; MMIB=${MONGO_MEM_MIB:-1024}; EMIB=${ES_MEM_MIB:-1536}
tmp=$(mktemp -d) || exit 2
ID=
cleanup() {
  [ -z "$ID" ] || "$AB" down "$ID" >/dev/null 2>&1
  for p in bench-snap-mongo bench-snap-es; do ids=$(docker ps -aq --filter "label=agentbed.v2.profile=$p" 2>/dev/null); [ -z "$ids" ] || docker rm -f -v $ids >/dev/null 2>&1; done   # warm leases of an interrupted run
  rm -rf "$tmp"
}
trap cleanup EXIT
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }
med() { sort -n | awk '{a[NR]=$1} END {m = (NR % 2) ? a[(NR+1)/2] : (a[NR/2] + a[NR/2+1]) / 2; printf "n=%d min=%.2f median=%.2f max=%.2f", NR, a[1], m, a[NR]}'; }
medl() { if [ $# -eq 0 ]; then printf 'n=0'; else printf '%s\n' "$@" | med; fi; }   # the arguments: bash 3.2 stops on an empty array under set -u, so the caller writes ${a[@]+"${a[@]}"}
host_free() { memory_pressure 2>/dev/null | awk '/free percentage/ {gsub(/%/,"",$5); print $5}'; }
guard() { f=$(host_free); if [ -n "$f" ] && [ "$f" -lt "$HOST_MIN_FREE" ]; then echo "host memory free $f% < $HOST_MIN_FREE%: stopping" >&2; exit 3; fi; }
mem_of() {   # lease id -> MiB of its containers (docker stats)
  docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' 2>/dev/null | awk -v p="agentbed-$1-" 'index($1, p) == 1 {v=$2; if (v ~ /GiB/) {sub(/GiB/,"",v); v*=1024} else if (v ~ /KiB/) {sub(/KiB/,"",v); v/=1024} else sub(/MiB/,"",v); s+=v} END {printf "%.1f\n", s}'
}
budget_of() { "$AB" ls 2>/dev/null | awk -v id="$1" '$1 == id {print $(NF-1)}'; }   # ...MIB STATE: the PORTS column may be empty, so count from the end
round2() { perl -e "printf '%.2f', $2 - $1"; }
sum2() { perl -e "printf '%.2f', ($2 - $1) + ($4 - $3)"; }   # two intervals: the id of the lease is read from the JSON between them and is in neither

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
  cp "$HERE/es_fixture.py" fixtures/ && python3 fixtures/es_fixture.py gen fixtures "$SCALE"
  sed "s/__MEM__/${EMIB}m/" > .estol.json <<'EOF'
{"name":"bench-snap-es","services":{"es":{"kind":"generic","image":"docker.elastic.co/elasticsearch/elasticsearch:8.17.0","ports":{"http":9200},"memory":"__MEM__","ready_timeout":180,
  "env":{"discovery.type":"single-node","xpack.security.enabled":"false","ES_JAVA_OPTS":"-Xms256m -Xmx512m"},
  "ready_cmd":["curl","-sf","localhost:9200/_cluster/health?wait_for_status=yellow&timeout=1s"],"snapshot":"/usr/share/elasticsearch/data"}},
 "migrate":[["sh","-c","python3 fixtures/es_fixture.py load fixtures $ES_PORT"]],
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
  mkdir -p "$tmp/$svc/fixtures" "$tmp/state-$svc"; cd "$tmp/$svc" || exit 2; export ESTOL_STATE="$tmp/state-$svc"   # a state directory per service: the cold rounds of one never see the pool files of another
  case $svc in mongo) mongo_files; want=$((20000 * SCALE));; es) es_files; want=$((5000 * SCALE));; *) echo "unknown service $svc" >&2; exit 2;; esac
  gold=(); tag=
  for r in $(seq 1 "$N"); do
    guard; [ -z "$tag" ] || docker rmi "$tag" >/dev/null 2>&1
    t0=$(now); tag=$("$AB" golden 2>"$tmp/golden.log" | tail -1) || { cat "$tmp/golden.log" >&2; exit 1; }; t1=$(now)
    gold+=("$(perl -e "printf '%.2f', $t1 - $t0")")
  done
  data=$(grep -o '[0-9]* MiB of data in [^ ]* (tmpfs of a lease: [0-9]* MiB)' "$tmp/golden.log" | tail -1)
  ups=(); upc=(); resets=(); bad=0; moved=0
  for r in $(seq 0 "$N"); do
    guard
    t0=$(now); out=$("$AB" up --json 2>/dev/null); t1=$(now)
    ID=$(printf '%s' "$out" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])') || { echo "up failed" >&2; exit 1; }
    c=agentbed-$ID-$svc; tc0=$(now); got=$(count "$c"); tc1=$(now); [ "$got" = "$want" ] || { bad=$((bad+1)); echo "  round $r: after up the count is '$got', want $want"; }
    port0=$(docker port "$c" | head -1)
    wipe "$c"; [ -z "$(count "$c")" ] || [ "$(count "$c")" = 0 ] || { bad=$((bad+1)); echo "  round $r: the data was not removed"; }
    t2=$(now); "$AB" reset "$ID" >/dev/null 2>"$tmp/reset.log" || { cat "$tmp/reset.log" >&2; exit 1; }; t3=$(now)
    got=$(count "$c"); [ "$got" = "$want" ] || { bad=$((bad+1)); echo "  round $r: after reset the count is '$got', want $want"; }
    [ "$(docker port "$c" | head -1)" = "$port0" ] || moved=$((moved+1))
    "$AB" down "$ID" >/dev/null; ID=
    if [ "$r" -gt 0 ]; then ups+=("$(round2 $t0 $t1)"); upc+=("$(sum2 $t0 $t1 $tc0 $tc1)"); resets+=("$(round2 $t2 $t3)"); fi
  done
  echo "-- $svc: ${data:-no size line}; $want documents in the first collection or index"
  echo "   golden build (first use):  $(printf '%s\n' "${gold[@]}" | med)   runs: ${gold[*]}"
  echo "   estol up, data is there:   $(medl ${ups[@]+"${ups[@]}"})   runs: ${ups[*]-}"
  echo "   estol up + one count:      $(medl ${upc[@]+"${upc[@]}"})   runs: ${upc[*]-}"
  echo "   estol reset, same port:    $(printf '%s\n' "${resets[@]}" | med)   runs: ${resets[*]}"
  echo "   wrong counts: $bad, host port changed by reset: $moved"
  if [ "${POOL:-1}" = 1 ]; then
    B=${POOL_BATCH:-2}; AGE=${POOL_AGE:-125}; total=$((N + 1)); made=0
    cl=(); clc=(); fl=(); mm=(); bg=(); fromp=0; nclaims=0; pbad=0
    "$AB" pool drain >/dev/null 2>&1
    while [ "$made" -lt "$total" ]; do
      b=$((total - made)); [ "$b" -gt "$B" ] && b=$B
      guard; members=" "
      for k in $(seq 1 "$b"); do   # `pool fill -n k` tops the pool up to k warm leases: the k-th call makes one
        t0=$(now); line=$("$AB" pool fill -n "$k" 2>"$tmp/fill.log" | tail -1); t1=$(now)
        case "$line" in pool:*) ;; *) echo "  pool fill failed: $line $(tail -1 "$tmp/fill.log")" >&2; exit 1;; esac
        [ "$(echo "$line" | awk '{print NF - 6}')" = "$k" ] || { echo "  pool fill -n $k made another number of warm leases: $line" >&2; exit 1; }   # "pool: N warm lease(s) of PROFILE: ID..."
        [ "$made" -gt 0 ] && fl+=("$(round2 $t0 $t1)")
      done
      members=" $(echo "$line" | awk -v k="$b" '{for (i = NF - k + 1; i <= NF; i++) printf "%s ", $i}')"
      sleep "$AGE"
      if [ "$made" -gt 0 ]; then for id in $members; do mm+=("$(mem_of "$id")"); bg+=("$(budget_of "$id")"); done; fi
      for k in $(seq 1 "$b"); do
        t0=$(now); out=$("$AB" up --json 2>/dev/null); t1=$(now)
        ID=$(printf '%s' "$out" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])') || { echo "claim: up failed" >&2; exit 1; }
        c=agentbed-$ID-$svc; tc0=$(now); got=$(count "$c"); tc1=$(now)
        [ "$got" = "$want" ] || { pbad=$((pbad+1)); echo "  claim: the count is '$got', want $want"; }
        if [ "$((made + k))" -gt 1 ]; then   # the very first claim is the warm-up
          cl+=("$(round2 $t0 $t1)"); clc+=("$(sum2 $t0 $t1 $tc0 $tc1)")
        fi
        nclaims=$((nclaims+1)); case "$members" in *" $ID "*) fromp=$((fromp+1));; esac   # every claim, the warm-up too
        "$AB" down "$ID" >/dev/null 2>&1; ID=
      done
      "$AB" pool drain >/dev/null 2>&1
      made=$((made + b))
    done
    echo "   claim of a warm lease, up: $(medl ${cl[@]+"${cl[@]}"})   runs: ${cl[*]-}"
    echo "   claim + one count:         $(medl ${clc[@]+"${clc[@]}"})   runs: ${clc[*]-}"
    echo "   pool fill (one lease):     $(medl ${fl[@]+"${fl[@]}"})   runs: ${fl[*]-}"
    echo "   warm lease, paused, after ${AGE}s: $(medl ${mm[@]+"${mm[@]}"}) MiB (docker stats; runs: ${mm[*]-})   budget in estol ls: $(medl ${bg[@]+"${bg[@]}"}) MiB"
    echo "   claims that got a warm lease: $fromp of $nclaims (the warm-up claim included); wrong counts after a claim: $pbad"
  fi
  docker rmi "$tag" >/dev/null 2>&1
done
echo "daemon after: $(docker ps -aq | wc -l | tr -d ' ') containers, $(docker volume ls -q | wc -l | tr -d ' ') volumes"
