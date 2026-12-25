#!/usr/bin/env bash
# Warm leases (estol pool): what a claim saves over a cold `estol up`, and what a warm lease holds while it waits.
# Usage: pool_bench.sh [N=5]      env: AB (estol binary, default ./estol), SERVICES="pg mysql kafka es" (a subset, in any order),
#   OUT=file (keep the raw rows: service, rep, arm, metric, value; without it they go with the temporary directory),
#   AGE=125 (seconds a warm lease waits before it is claimed; a lease under 2 minutes old is a young one, a pool in use has older ones)
# The daemon is picked by daemon.sh, as for the other benches. Needs postgres:16-alpine, mysql:8.4, apache/kafka:3.9.0 and
# docker.elastic.co/elasticsearch/elasticsearch:8.17.0 in it for the services asked for. Needs perl, python3 and git.
# For each service, in batches of B warm leases (B = N for pg and mysql, 3 for kafka, 2 for es: the memory a batch of paused warm leases holds):
#   1. `estol pool fill -n k` for k = 1..B; each call is timed (the cost of ONE refill, which makes the k-th warm lease),
#   2. the cold arm runs B times while they age: `estol up --json`, then a write the service accepts,
#   3. once the youngest is AGE seconds old: docker stats of each warm lease (memory of its paused containers, summed) and its
#      budget in `estol ls`, then the claim arm B times: `estol up --json` (it takes a warm lease), then the same write.
# Both arms time `estol up` and the wait until the first write is accepted (a service that answers a port is not always ready to take
# one: Kafka needs the topic's leader, Elasticsearch its index). The index or topic is made before the write and is not timed.
# `estol ls` is timed right before every claim: one docker listing, the floor of any estol call. The two arms use two state dirs, so
# the cold arm can never take a warm lease. A claim that did not get a warm lease is counted and reported, not hidden.
# Stored names are used for selecting containers: agentbed-<lease>-<service>, label agentbed.v2.lease.
set -u
N=${1:-5}; SERVICES=${SERVICES:-"pg mysql kafka es"}; AGE=${AGE:-125}
HERE=$(cd "$(dirname "$0")" && pwd)
. "$HERE/daemon.sh"
tmp=$(mktemp -d) || exit 2; TSV=$tmp/pool_bench.tsv; : > "$TSV"
S_POOL=$tmp/state-pool; S_COLD=$tmp/state-cold; mkdir -p "$S_POOL" "$S_COLD"
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }  # not python: its start-up time would sit inside every interval
dsec() { python3 -c "print(round($2-$1,3))"; }
E() { local st=$1; shift; ESTOL_STATE="$st" "$AB" "$@"; }
rec() { printf '%s\t%s\t%s\t%s\t%s\n' "$@" >> "$TSV"; }   # service rep arm metric value
cleanup() {
  for p in poolbench-pg poolbench-mysql poolbench-es poolbench-kafka; do
    ids=$(docker ps -aq --filter "label=agentbed.v2.profile=$p" 2>/dev/null); [ -n "$ids" ] && docker rm -f -v $ids >/dev/null 2>&1
  done
  rm -rf "$tmp"
}
trap cleanup EXIT

repo=$tmp/repo; mkdir -p $repo/testdata; cp "$HERE/../testdata/init.sql" "$HERE/../testdata/mysql_init.sql" $repo/testdata/
echo "$(now)" > $repo/testdata/nonce; git -C $repo init -q   # a golden key of its own every run
echo '{"name":"poolbench-pg","services":{"db":{"kind":"postgres","database":"app","init_sql_files":["testdata/init.sql"]}},"key_paths":["testdata"],"env":{"DATABASE_URL":"{db_dsn}"}}' > $tmp/pg.json
echo '{"name":"poolbench-mysql","services":{"db":{"kind":"mysql","database":"app","init_sql_files":["testdata/mysql_init.sql"]}},"key_paths":["testdata"],"env":{"DATABASE_URL":"{db_dsn}"}}' > $tmp/mysql.json
python3 - "$HERE/../examples/kafka.json" "$tmp" <<'PY'
import json, sys
k = json.load(open(sys.argv[1]))
k["name"] = "poolbench-kafka"
json.dump(k, open(sys.argv[2] + "/kafka.json", "w"))
json.dump({"name": "poolbench-es", "services": {"es": {"kind": "generic", "image": "docker.elastic.co/elasticsearch/elasticsearch:8.17.0", "ports": {"http": 9200},
  "memory": "1536m", "ready_timeout": 180, "env": {"discovery.type": "single-node", "xpack.security.enabled": "false", "ES_JAVA_OPTS": "-Xms256m -Xmx512m"},
  "ready_cmd": ["curl", "-sf", "localhost:9200/_cluster/health"]}}}, open(sys.argv[2] + "/es.json", "w"))
PY
svc_key() { case $1 in pg|mysql) echo db;; kafka) echo kafka;; es) echo es;; esac; }
batch_size() { case $1 in pg|mysql) echo "$N";; kafka) echo 3;; es) echo 2;; esac; }   # warm leases made at once: what a batch of paused ones holds in the VM
write_try() {   # svc lease-id port errfile: one attempt, 0 = accepted
  case $1 in
    pg)    docker exec "agentbed-$2-db" psql -U admin -d app -v ON_ERROR_STOP=1 -qc "create table if not exists w(i int); insert into w values (1)" >/dev/null 2>"$4" ;;
    mysql) docker exec -e MYSQL_PWD=root "agentbed-$2-db" mysql -uroot app -e "create table if not exists w(i int); insert into w values (1)" >/dev/null 2>"$4" ;;
    es)    python3 -I "$HERE/pool_probe.py" es-write "$3" 2>"$4" ;;
    kafka) python3 -I "$HERE/pool_probe.py" kafka-write "$3" 2>"$4" ;;
  esac
}
prepare() { local n=0; case $1 in es|kafka) until python3 -I "$HERE/pool_probe.py" $1-prepare "$2" 2>/dev/null; do n=$((n+1)); [ $n -gt 400 ] && return 1; sleep 0.25; done;; esac; return 0; }
write_loop() {  # svc id port errfile -> echoes the failed attempts; returns 1 after about 90 s
  local n=0 t0; t0=$(now)
  until write_try "$1" "$2" "$3" "$4"; do n=$((n+1)); [ "$(python3 -c "print($(now)-$t0 > 90)")" = True ] && { echo $n; return 1; }; sleep 0.05; done; echo $n
}
# arm STATE SVC OUT: `estol up` (timed), prepare (not), first accepted write (timed). OUT: "id up_s write_s attempts" or "FAIL-reason"
arm() {
  local st=$1 svc=$2 out=$3 s e j id port att w0 w1
  s=$(now); j=$(cd $repo && E $st up --json --profile $tmp/$svc.json 2>"$out.err"); e=$(now)
  id=$(printf '%s' "$j" | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])' 2>/dev/null); [ -n "$id" ] || { echo "FAIL-up $(tail -1 "$out.err" | cut -c1-160)" > "$out"; return 1; }
  port=$(printf '%s' "$j" | python3 -c 'import json,sys;print(json.load(sys.stdin)["services"][sys.argv[1]]["addr"].rsplit(":", 1)[1])' "$(svc_key $svc)" 2>/dev/null)
  prepare $svc "$port" || { echo "$id FAIL-prepare" > "$out"; E $st down $id >/dev/null 2>&1; return 1; }
  w0=$(now); att=$(write_loop $svc "$id" "$port" "$out.werr") || { echo "$id FAIL-write" > "$out"; E $st down $id >/dev/null 2>&1; return 1; }; w1=$(now)
  echo "$id $(dsec $s $e) $(dsec $w0 $w1) $att" > "$out"
}
fail_of() { grep -q FAIL "$1" 2>/dev/null; }
loads() { echo "load 1 min: host $( (sysctl -n vm.loadavg 2>/dev/null || cat /proc/loadavg) | tr -d '{}' | awk '{print $1}'), VM $(docker run --rm --pull never --entrypoint cat alpine:latest /proc/loadavg 2>/dev/null | awk '{print $1}')"; }
mem_of() {   # lease id -> MiB of its containers (docker stats), and its budget (the MIB column of `estol ls`)
  docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' 2>/dev/null | awk -v p="agentbed-$1-" 'index($1, p) == 1 {v=$2; if (v ~ /GiB/) {sub(/GiB/,"",v); v*=1024} else if (v ~ /KiB/) {sub(/KiB/,"",v); v/=1024} else sub(/MiB/,"",v); s+=v} END {printf "%.1f\n", s}'
}
budget_of() {
  E $S_POOL ls 2>/dev/null | awk -v id="$1" '$1 == id {print $(NF-1)}'   # ...MIB STATE: the PORTS column may be empty, so count from the end
}

bench_one() {
  local svc=$1 B done=0 b k s e line members rep out id u w a t
  B=$(batch_size $svc)
  (cd $repo && E $S_POOL golden --profile $tmp/$svc.json >/dev/null 2>&1) || { echo "  golden FAILED"; return 1; }
  while [ $done -lt $N ]; do
    b=$((N - done)); [ $b -gt $B ] && b=$B
    echo "  batch of $b from rep $((done+1)): $(loads)"
    for k in $(seq 1 $b); do
      s=$(now); line=$(cd $repo && E $S_POOL pool fill -n $k --profile $tmp/$svc.json 2>&1 | tail -1); e=$(now)
      case "$line" in pool:*) ;; *) echo "  fill failed: $line"; return 1;; esac
      [ "$(echo "$line" | awk '{print NF - 6}')" = "$k" ] || { echo "  fill -n $k made another number of warm leases: $line"; return 1; }   # "pool: N warm lease(s) of PROFILE: ID..."
      rec $svc $((done+k)) pool fill_s $(dsec $s $e)
    done
    members=" $(echo "$line" | awk -v k=$b '{for (i = NF - k + 1; i <= NF; i++) print $i}' | tr '\n' ' ')"; t=$(now)
    for k in $(seq 1 $b); do   # the cold arm runs while the warm leases age
      out=$tmp/cold.$k; arm $S_COLD $svc $out; rep=$((done+k))
      if fail_of $out; then rec $svc $rep cold fail "$(cat $out)"; else
        read -r id u w a < $out
        rec $svc $rep cold up_s $u; rec $svc $rep cold write_s $w; rec $svc $rep cold attempts $a; rec $svc $rep cold total $(python3 -c "print(round($u+$w,3))")
        E $S_COLD down $id >/dev/null 2>&1
      fi
    done
    s=$(python3 -c "print(round(max(0, $AGE - ($(now) - $t)), 1))"); echo "  warm leases made, aging: $s s more"; sleep $s
    for id in $members; do rec $svc $((done+1)) warm mem_mib "$(mem_of $id)"; rec $svc $((done+1)) warm budget_mib "$(budget_of $id)"; done
    for k in $(seq 1 $b); do
      rep=$((done+k)); out=$tmp/claim.$k
      s=$(now); E $S_POOL ls >/dev/null 2>&1; e=$(now); rec $svc $rep ls ls_s $(dsec $s $e)
      arm $S_POOL $svc $out
      if fail_of $out; then rec $svc $rep claim fail "$(cat $out)"; continue; fi
      read -r id u w a < $out
      case "$members" in *" $id "*) rec $svc $rep claim from_pool 1;; *) rec $svc $rep claim from_pool 0;; esac
      rec $svc $rep claim up_s $u; rec $svc $rep claim write_s $w; rec $svc $rep claim attempts $a; rec $svc $rep claim total $(python3 -c "print(round($u+$w,3))")
      E $S_POOL down $id >/dev/null 2>&1
    done
    (cd $repo && E $S_POOL pool drain --profile $tmp/$svc.json >/dev/null 2>&1)
    done=$((done + b))
  done
}

echo "# $(date -u +%FT%TZ) n=$N services='$SERVICES' age=${AGE}s daemon ${ESTOL_DOCKER_HOST:-current context}; $($AB doctor 2>/dev/null | head -1)"
for s in $SERVICES; do echo "--- $s"; bench_one $s || echo "  $s stopped"; done
[ -n "${OUT:-}" ] && { cp "$TSV" "$OUT" || echo "could not write $OUT"; }
python3 - "$TSV" "$N" <<'PY'
import collections, statistics as st, sys
D = collections.defaultdict(list)
for line in open(sys.argv[1]):
    f = line.rstrip("\n").split("\t")
    if len(f) != 5: continue
    try: D[tuple(f[:4])].append(float(f[4]))
    except ValueError: D[tuple(f[:4])].append(f[4])
nums_of = lambda svc, arm, met: [x for k, v in D.items() if k[0] == svc and k[2] == arm and k[3] == met for x in v if isinstance(x, float)]
print("\nservice: metric (seconds unless MiB)")
for svc in dict.fromkeys(k[0] for k in D):
    for arm, met in (("cold", "total"), ("claim", "total"), ("cold", "up_s"), ("claim", "up_s"), ("cold", "write_s"), ("claim", "write_s"), ("ls", "ls_s"), ("pool", "fill_s"), ("warm", "mem_mib"), ("warm", "budget_mib")):
        vals = nums_of(svc, arm, met)
        if vals:
            d = 1 if met.endswith("mib") else 3
            print("%s %s %s: n=%d median %.*f [%.*f-%.*f]" % (svc, arm, met, len(vals), d, st.median(vals), d, min(vals), d, max(vals)))
    c, w, fp = nums_of(svc, "claim", "total"), nums_of(svc, "cold", "total"), nums_of(svc, "claim", "from_pool")
    fails = [x for kk, v in D.items() if kk[0] == svc and kk[3] == "fail" for x in v]
    print("%s claims that got a warm lease: %d of %d; failures: %s" % (svc, sum(1 for x in fp if x == 1.0), len(fp), fails or "none"))
    if c and w: print("%s claim / cold (medians of the totals): %.3f" % (svc, st.median(c) / st.median(w)))
    mem, bud = nums_of(svc, "warm", "mem_mib"), nums_of(svc, "warm", "budget_mib")
    if mem and bud and st.median(bud): print("%s a warm lease holds %.0f%% of the %.0f MiB it is budgeted (docker stats, medians)" % (svc, 100 * st.median(mem) / st.median(bud), st.median(bud)))
PY
echo "--- end: $("$AB" ls | tail -1)"
