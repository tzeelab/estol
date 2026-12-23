#!/usr/bin/env bash
# What it costs to fill MongoDB and Elasticsearch with data in every lease, and what a snapshot of that data could save.
# Usage: services_seed.sh [N=3]     env: AB (estol binary, default ./estol), the daemon as in daemon.sh, HOST_MIN_FREE (20),
#                                   SVCS ("mongo es"), MONGO_MEM_MIB (1024: memory limit of the MongoDB container, tmpfs = that minus 192),
#                                   SCALE (1: the number of documents is multiplied by it; 1 = 400000 in MongoDB, 25000 in Elasticsearch)
# Per service, n rounds (+1 warm-up, not reported), one container at a time:
#   up      `estol up` of an empty lease (as in services_baseline.sh), seconds until ready;
#   seed    the data load on that lease: MongoDB 20 collections x 20000 documents with 3 indexes each (mongosh in the container);
#           Elasticsearch 5 indexes with a mapping x 5000 documents, `_bulk` and `_refresh` (curl from the host);
#   size    the data as the service reports it, and the memory of the container after the load (docker stats, 5 s later);
#   restore the time to a lease that already holds that data, as a snapshot (the golden-image scheme estol uses for Postgres and
#           MySQL) would give it: a container whose tmpfs data directory is filled by `cp -a /golden/. DATA/` from an image
#           built once from the seeded data directory. This is an emulation made here, not an estol feature.
#           "ready" is estol's probe; "with data" adds one query that returns the seeded count (MongoDB: a `countDocuments`
#           through mongosh; Elasticsearch: the cluster is green and `_count` answers).
# The one-off cost of building the golden image (seed + stop + copy + commit) is printed too. The sizes of the data are chosen
# here and are not those of any real test suite. Needs mongo:7 and docker.elastic.co/elasticsearch/elasticsearch:8.17.0 in the
# daemon (nothing is pulled), perl, python3, curl.
set -u
N=${1:-3}; SCALE=${SCALE:-1}; SVCS=${SVCS:-mongo es}; MMIB=${MONGO_MEM_MIB:-1024}; HERE=$(cd "$(dirname "$0")" && pwd)
. "$HERE/daemon.sh"
HOST_MIN_FREE=${HOST_MIN_FREE:-20}
tmp=$(mktemp -d) || exit 2
P=bench-seed-$$
cleanup() {
  ids=$(docker ps -a --filter "name=^${P}" -q); [ -z "$ids" ] || docker rm -f -v $ids >/dev/null 2>&1
  docker volume rm -f ${P}-mongo ${P}-es >/dev/null 2>&1; docker rmi -f ${P}/mongo:g ${P}/es:g >/dev/null 2>&1; rm -rf "$tmp"
}
trap cleanup EXIT
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }
dt() { python3 -c "print(round($2-$1,2))"; }
med() { sort -n | awk '{a[NR]=$1} END {printf "n=%d min=%.2f median=%.2f max=%.2f", NR, a[1], a[int((NR+1)/2)], a[NR]}'; }
host_free() { memory_pressure 2>/dev/null | awk '/free percentage/ {gsub(/%/,"",$5); print $5}'; }
guard() { local hf; hf=$(host_free); if [ -n "$hf" ] && [ "$hf" -lt "$HOST_MIN_FREE" ]; then echo "  ABORT: host free memory ${hf}% < ${HOST_MIN_FREE}%"; exit 3; fi; }
tcp_probe() {  # estol's tcpProbe: accepts and stays open 200 ms (docker's proxy accepts before the service listens)
  perl -MIO::Socket::INET -MIO::Select -e '
    my $s = IO::Socket::INET->new(PeerAddr => "127.0.0.1:$ARGV[0]", Timeout => 1) or exit 1;
    exit 0 unless IO::Select->new($s)->can_read(0.2);
    my $n = sysread($s, my $b, 1); exit(defined $n && $n > 0 ? 0 : 1)' "$1"
}
poll() {  # poll CMD...: estol's schedule, up to 180 s
  local t0 el; t0=$(now)
  while :; do
    "$@" && return 0
    if [ -n "${WATCH:-}" ] && [ "$(docker inspect -f '{{.State.Running}}' "$WATCH" 2>/dev/null)" != true ]; then echo "  (container $WATCH stopped: $(docker logs "$WATCH" 2>&1 | tail -2 | tr '\n' ' ' | cut -c1-200))"; return 1; fi
    el=$(perl -MTime::HiRes=time -e "printf '%.2f', time-$t0")
    if awk "BEGIN{exit !($el < 1)}"; then sleep 0.05; elif awk "BEGIN{exit !($el < 5)}"; then sleep 0.25
    elif awk "BEGIN{exit !($el > 180)}"; then return 1; else sleep 0.5; fi
  done
}
mem_of() { sleep 5; docker stats --no-stream --format '{{.MemUsage}}' "$1" | sed 's/ \/.*//'; }
hostport() { docker port "$1" "$2/tcp" | head -1 | sed 's/.*://'; }

MONGO_IMG=mongo:7; ES_IMG=docker.elastic.co/elasticsearch/elasticsearch:8.17.0
MUID=$(docker run --rm --pull never --entrypoint id $MONGO_IMG -u mongodb); MGID=$(docker run --rm --pull never --entrypoint id $MONGO_IMG -g mongodb)
echo '{"name":"bench-mongo","services":{"mongo":{"kind":"generic","image":"'$MONGO_IMG'","ports":{"mongo":27017},"memory":"'$MMIB'm","ready_timeout":90,"command":["--wiredTigerCacheSizeGB","0.25"]}}}' > $tmp/mongo.json
echo '{"name":"bench-es","services":{"es":{"kind":"generic","image":"'$ES_IMG'","ports":{"http":9200},"memory":"1536m","ready_timeout":180,"env":{"discovery.type":"single-node","xpack.security.enabled":"false","ES_JAVA_OPTS":"-Xms256m -Xmx512m"},"ready_cmd":["curl","-sf","localhost:9200/_cluster/health"]}}}' > $tmp/es.json

# ---- the data
cat > $tmp/seed.js <<'EOF'
const SCALE = __SCALE__;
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
const s = d.stats(); print(Math.round(s.dataSize / 1048576) + ' ' + Math.round(s.indexSize / 1048576));
EOF
perl -pi -e "s/__SCALE__/$SCALE/" $tmp/seed.js
python3 - $tmp $SCALE <<'EOF'
import json, sys
for x in range(5):
    with open(f"{sys.argv[1]}/bulk{x}.ndjson", "w") as f:
        for n in range(5000 * int(sys.argv[2])):
            f.write('{"index":{}}\n')
            f.write(json.dumps({"id": n, "user": f"user{n % 1000}", "title": f"title {n} of the quick brown fox", "price": n * 0.5,
                                "created": "2025-01-01T00:00:00Z", "tags": ["a", f"t{n % 7}"], "body": "lorem ipsum dolor sit amet " * 4}) + "\n")
json.dump({"settings": {"number_of_shards": 1, "number_of_replicas": 0}, "mappings": {"properties": {"id": {"type": "integer"},
  "user": {"type": "keyword"}, "title": {"type": "text"}, "price": {"type": "float"}, "created": {"type": "date"},
  "tags": {"type": "keyword"}, "body": {"type": "text"}}}}, open(f"{sys.argv[1]}/mapping.json", "w"))
EOF

mongo_seed() {  # mongo_seed CONTAINER -> prints "data MiB, index MiB"
  docker exec "$1" mongosh --quiet --eval "$(cat $tmp/seed.js)" | tail -1
}
mongo_count() {  # prints the count, or fails
  local o; o=$(docker exec "$1" mongosh --quiet --eval 'db.getSiblingDB("app").c0.countDocuments()' 2>/dev/null | tail -1)
  case $o in ''|*[!0-9]*) return 1 ;; esac; echo "$o"
}
mongo_wait_count() { n=$(mongo_count "$1"); }  # sets n, for poll
es_ready() { docker exec "$1" curl -sf localhost:9200/_cluster/health >/dev/null 2>&1; }
es_seed() {  # es_seed HOSTPORT
  local u=127.0.0.1:$1 x
  for x in 0 1 2 3 4; do
    curl -sf -XPUT -H 'Content-Type: application/json' $u/idx$x --data-binary @$tmp/mapping.json >/dev/null || return 1
    curl -sf -XPOST -H 'Content-Type: application/x-ndjson' $u/idx$x/_bulk --data-binary @$tmp/bulk$x.ndjson | python3 -c 'import json,sys; sys.exit(1 if json.load(sys.stdin)["errors"] else 0)' || return 1
  done
  curl -sf -XPOST $u/_refresh >/dev/null
}
es_count() { curl -sf "127.0.0.1:$1/idx0/_count" | python3 -c 'import json,sys; print(json.load(sys.stdin)["count"])'; }

for svc in $SVCS; do
  echo "--- $svc (SCALE=$SCALE$([ $svc = mongo ] && echo ", memory limit ${MMIB} MiB"))"
  : > $tmp/$svc.up; : > $tmp/$svc.seed; : > $tmp/$svc.rr; : > $tmp/$svc.rd; : > $tmp/$svc.q
  # golden image: seed on a disk volume, stop cleanly, copy the data directory into an image layer (not a VOLUME path)
  guard; g0=$(now)
  case $svc in
    mongo) docker run -d --pull never --name $P-gb --memory ${MMIB}m -v $P-mongo:/data/db $MONGO_IMG --wiredTigerCacheSizeGB 0.25 >/dev/null
           poll docker exec $P-gb mongosh --quiet --eval 'db.runCommand({ping:1})' >/dev/null 2>&1 || { echo "  golden build: not ready"; exit 1; }
           mongo_seed $P-gb >/dev/null; docker stop -t 60 $P-gb >/dev/null
           docker run --name $P-gc --pull never --user 0 -v $P-mongo:/src --entrypoint sh $MONGO_IMG -c 'mkdir -p /golden && cp -a /src/. /golden/ && rm -rf /golden/.mongodb' >/dev/null
           docker commit $P-gc $P/mongo:g >/dev/null ;;
    es)    docker run -d --pull never --name $P-gb --memory 1536m -v $P-es:/usr/share/elasticsearch/data -p 127.0.0.1::9200 \
             -e discovery.type=single-node -e xpack.security.enabled=false -e 'ES_JAVA_OPTS=-Xms256m -Xmx512m' $ES_IMG >/dev/null
           poll es_ready $P-gb || { echo "  golden build: not ready"; exit 1; }
           es_seed $(hostport $P-gb 9200) || { echo "  golden build: seed failed"; exit 1; }
           docker stop -t 60 $P-gb >/dev/null
           docker run --name $P-gc --pull never --user 0 -v $P-es:/src --entrypoint sh $ES_IMG -c 'mkdir -p /golden && cp -a /src/. /golden/ && rm -rf /golden/.mongodb' >/dev/null
           docker commit $P-gc $P/es:g >/dev/null ;;
  esac
  docker rm -f -v $P-gb $P-gc >/dev/null 2>&1; g1=$(now)
  echo "  golden image built once (start, seed, clean stop, copy, commit): $(dt $g0 $g1) s"

  for i in $(seq 0 "$N"); do
    guard
    # an empty lease, then the load
    s=$(now); id=$("$AB" up --profile $tmp/$svc.json --json 2>$tmp/up.err | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])' 2>/dev/null); e=$(now)
    [ -n "$id" ] || { echo "  estol up FAILED: $(tail -2 $tmp/up.err)"; exit 1; }
    c=agentbed-$id-$svc; up=$(dt $s $e)
    case $svc in
      mongo) q0=$(now); mongo_count $c >/dev/null; q1=$(now); s=$(now); sz=$(mongo_seed $c); e=$(now) ;;
      es)    q0=0; q1=0; s=$(now); es_seed $(hostport $c 9200) || echo "  seed FAILED"; e=$(now)
             sz=$(curl -sf "127.0.0.1:$(hostport $c 9200)/_cat/indices?h=docs.count,store.size&bytes=kb" | awk '{d+=$1; t+=$2} END {printf "%d docs, %.1f MiB (store)", d, t/1024}') ;;
    esac
    sd=$(dt $s $e); m=$(mem_of $c); "$AB" down "$id" >/dev/null
    # a lease that starts with the data
    r=$P-r; WATCH=$r
    s=$(now)
    case $svc in
      mongo) docker run -d --pull never --name $r --memory ${MMIB}m --pids-limit 512 -p 127.0.0.1::27017 --user mongodb \
               --tmpfs /data/db:rw,uid=$MUID,gid=$MGID,mode=700,size=$((MMIB-192))m --tmpfs /data/configdb:rw,size=$((MMIB-192))m --entrypoint sh $P/mongo:g \
               -c 'cp -a /golden/. /data/db/ && exec mongod --bind_ip_all --wiredTigerCacheSizeGB 0.25' >/dev/null
             hp=$(hostport $r 27017); poll tcp_probe $hp; e1=$(now)
             n=; poll mongo_wait_count $r; e2=$(now) ;;
      es)    docker run -d --pull never --name $r --memory 1536m --pids-limit 512 -p 127.0.0.1::9200 --user 1000:0 \
               --tmpfs /usr/share/elasticsearch/data:rw,uid=1000,gid=0,mode=770,size=1344m \
               -e discovery.type=single-node -e xpack.security.enabled=false -e 'ES_JAVA_OPTS=-Xms256m -Xmx512m' \
               --entrypoint sh $P/es:g -c 'cp -a /golden/. /usr/share/elasticsearch/data/ && exec /bin/tini -- /usr/local/bin/docker-entrypoint.sh eswrapper' >/dev/null
             hp=$(hostport $r 9200); poll es_ready $r; e1=$(now)
             curl -sf "127.0.0.1:$hp/_cluster/health?wait_for_status=green&timeout=60s" >/dev/null; n=$(es_count $hp); e2=$(now) ;;
    esac
    rr=$(dt $s $e1); rd=$(dt $s $e2); rm=$(mem_of $r); docker rm -f -v $r >/dev/null; WATCH=
    ok=$([ "$n" = $((20000 * SCALE)) ] || [ "$n" = $((5000 * SCALE)) ] && echo ok || echo "WRONG COUNT '$n'")
    if [ "$i" -eq 0 ]; then echo "  (warm-up round: up $up s, seed $sd s, restore $rr s)"; continue; fi
    echo "  round $i: empty up $up s | seed $sd s, data+index: $sz, memory after seed $m | restore ready $rr s, with data $rd s ($ok), memory $rm"
    echo $up >> $tmp/$svc.up; echo $sd >> $tmp/$svc.seed; echo $rr >> $tmp/$svc.rr; echo $rd >> $tmp/$svc.rd
    [ "$q1" != 0 ] && echo $(dt $q0 $q1) >> $tmp/$svc.q
  done
  printf '  empty lease up        %s s\n  seed (the load)       %s s\n  restore, ready        %s s\n  restore, with data    %s s\n' "$(med < $tmp/$svc.up)" "$(med < $tmp/$svc.seed)" "$(med < $tmp/$svc.rr)" "$(med < $tmp/$svc.rd)"
  [ -s $tmp/$svc.q ] && echo "  (one mongosh query on an empty lease, the cost inside 'with data': $(med < $tmp/$svc.q) s)"
done
echo "--- end: $("$AB" ls | tail -1); containers left of this run: $(docker ps -a --filter "name=^${P}" -q | wc -l | tr -d ' ')"
