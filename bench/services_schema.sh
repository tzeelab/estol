#!/usr/bin/env bash
# A schema and a fixture in the service, three ways, for Postgres and MySQL (60 tables) and Kafka (one topic of records). For each row:
#   load   `estol up` of a profile with no data, then the schema and the fixture (or the topic and its records) loaded in the lease through `docker exec`; time of up + load,
#   snap   `estol golden` (first use: the golden image is removed before each build), then `estol up` of the profile whose golden image holds the data; time of up,
#   claim  `estol pool fill`, the warm lease waits at least POOL_AGE seconds, `estol up` takes it (docs/pool.md); time of up. It needs the golden image of the snap arm.
# Usage: services_schema.sh [N=5]    env: ROWS ("pg1k pg10k my1k my10k kafka100k kafka1m", one process per row), ROW (one row), AB (estol binary, default ./estol), the daemon as in daemon.sh,
#   G (3: golden builds timed), POOL_AGE (125), POOL_BATCH (warm leases made one after the other and waited for together: 3 for Postgres and MySQL, 1 for Kafka),
#   HOST_MIN_FREE (25: the row stops, and exits 1, when memory_pressure reports less than this percentage of memory free; macOS only, there is no check elsewhere),
#   SQL_MEM (memory limit of the Postgres or MySQL service, in both profiles of a row; by default the one estol gives the kind, 768m for Postgres and 512m for MySQL; the row my10k
#   defaults to 1g: at 512m its load stopped with ERROR 1114, "The table t21 is full", and a 512m lease has a tmpfs of 320 MiB, its memory minus 192 MiB; how full it was is not known),
#   TABLES (60), KPORT (41092).
# Rows: pg1k, pg10k: Postgres 16 with TABLES tables of 1000 or 10000 rows; my1k, my10k: the same in MySQL 8.4; kafka100k, kafka1m: apache/kafka:3.9.0 with one topic t0 of 3 partitions and
# 100000 or 1000000 records of 200 bytes. The SQL data is made by schema_gen.py: per table a key, a parent key (a foreign key to t0), a name, an amount, a timestamp, a text payload and two
# secondary indexes, written as INSERT statements of 500 rows in one transaction. N rounds are timed, after a round 0 that is not reported. For Postgres and MySQL the empty database of the
# load arm is itself restored from estol's golden image of an empty schema, which is built in round 0.
# After every `up` and every claim the data is checked, and the check is not in the time: SQL, the number of tables and the rows of t0 and of the last table; Kafka, the sum of the end offsets of t0.
# For Kafka the lease is then used with the Kafka tools in the lease container: a write of 100 records (kafka-producer-perf-test), the first 100 records of partition 0 read back
# (kafka-console-consumer; they are loaded data in the load arm and restored data in the other two), and the new records of the partition that took most of them read back; the end offsets of
# t0 must grow by exactly 100 in sum. The three calls are timed and reported (each includes the start of a JVM); one that does not do what it should is counted as wrong data.
# Kafka runs on a FIXED port, KPORT: estol v0.3.0 and earlier refused `snapshot` for a service whose port it picks (port 0), and examples/kafka.json, which the profile is made from, has one; later builds accept it, and this script keeps the fixed port so that its numbers stay comparable.
# A fixed container port gets a random port on the host, so a client on the host cannot reach the address the broker advertises: the load, the check and the use of the lease run in the lease
# container (`docker exec`), and the golden build's `migrate` command, which runs on the host, loads the broker with `docker exec` into the build container, which it finds by name (there must
# be exactly one build container of a service called kafka on the daemon). The load arm keeps the log directory on a tmpfs at /tmp/kafka-logs (KAFKA_LOG_DIRS, no size set), the snapshot and
# claim arms on the snapshot's tmpfs at /var/lib/kafka/data (the memory of the service minus 192 MiB), so the arms differ in more than where the data comes from.
# Reported: the times above, the golden build, one `pool fill`, the memory a paused warm lease holds (docker stats) against its budget in `estol ls`, the check, and how many claims got a warm
# lease. The first batch of the claim arm is the warm-up for the `pool fill` and memory lines, so with POOL_BATCH=3 they have n=3 for N=5.
# One run at a time per daemon: the timings need a quiet daemon, the Kafka migrate looks for its build container by name, and the cleanup removes every lease and warm lease of the profiles
# bench-schema-<row> and bench-schema-<row>-load (found by their profile label) and their golden images; a build container left by a killed golden build is not removed by it. The three arms
# of a row run one after the other, not interleaved. Needs postgres:16-alpine, mysql:8.4 and apache/kafka:3.9.0 in the daemon (nothing is pulled), perl, python3 and git on the host.
# Exit 0 only when the row ran to the end (no failed `up`, load or golden build, no stop for low host memory), every check found the data it should and, for Kafka, every use of the lease worked,
# every claim got a warm lease and, where it can be told (macOS), the host did not sleep. Exit 2: an unknown row, a bad N, a container of the row's profiles already there, or data that could
# not be made, or a daemon that does not answer. Without ROW the exit is 1 if any row failed.
set -u
export LC_ALL=C; umask 077   # C: awk, perl and uptime print numbers with a point; 077: the profile files are not readable by others
N=${1:-5}; HERE=$(cd "$(dirname "$0")" && pwd)
case $N in ''|*[!0-9]*|0*) echo "N must be a positive number" >&2; exit 2;; esac
if [ -z "${ROW:-}" ]; then   # no ROW: every row of ROWS, one process each; a signal goes on to the row that runs
  rc=0; child=
  trap 'trap "" TERM HUP INT; [ -z "$child" ] || { pkill -TERM -P $child 2>/dev/null; kill -TERM $child 2>/dev/null; wait $child 2>/dev/null; }; exit 143' TERM HUP INT
  for r in ${ROWS:-pg1k pg10k my1k my10k kafka100k kafka1m}; do
    ROW=$r "${BASH:-bash}" "$0" "$N" & child=$!; wait $child; s=$?; child=
    [ $s -eq 143 ] && exit 143; [ $s -eq 0 ] || rc=1
  done; exit $rc
fi
. "$HERE/daemon.sh"
G=${G:-3}; AGE=${POOL_AGE:-125}; HOST_MIN_FREE=${HOST_MIN_FREE:-25}; TABLES=${TABLES:-60}; KPORT=${KPORT:-41092}; K=100
case $ROW in
  pg1k) SVC=pg; SIZE=1000; B=${POOL_BATCH:-3};;   pg10k) SVC=pg; SIZE=10000; B=${POOL_BATCH:-3};;
  my1k) SVC=mysql; SIZE=1000; B=${POOL_BATCH:-3};; my10k) SVC=mysql; SIZE=10000; B=${POOL_BATCH:-3}; SQL_MEM=${SQL_MEM:-1g};;
  kafka100k) SVC=kafka; SIZE=100000; B=${POOL_BATCH:-1};; kafka1m) SVC=kafka; SIZE=1000000; B=${POOL_BATCH:-1};;
  *) echo "unknown row $ROW" >&2; exit 2;;
esac
KT=/opt/kafka/bin; P=bench-schema-$ROW
for p in $P $P-load; do   # a container of these profiles is another run or a leftover of one: the cleanup would remove it
  found=$(docker ps -aq --filter "label=agentbed.v2.profile=$p" 2>&1) || { echo "docker does not answer: $found" >&2; exit 2; }
  [ -z "$found" ] || { echo "a container of the profile $p exists: another run, or a leftover of one; remove it first" >&2; exit 2; }
done
if [ $SVC = kafka ] && docker ps -a --format '{{.Names}}' 2>/dev/null | grep -qE '^agentbed-build-[0-9a-f]+-kafka$'; then echo "a build container of a kafka service exists: the migrate command needs to be the only one" >&2; exit 2; fi
if [ $SVC = kafka ]; then WANT=$SIZE; CONT=kafka; else WANT="$TABLES $SIZE $SIZE"; CONT=db; fi
tmp=$(mktemp -d) || exit 2; repo=$tmp/repo; mkdir -p $repo/fx; git -C $repo init -q
PD=$tmp/data.json; PL=$tmp/load.json; S_LOAD=$tmp/s-load; S_SNAP=$tmp/s-snap; S_POOL=$tmp/s-pool; mkdir -p $S_LOAD $S_SNAP $S_POOL
STATUS=0; ABORT=0; SLEPT=0; BAD=0; ID=; UW=0; UR=0; UN=0; UOK=0
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }
sleepsec() { python3 -I -c 'import time; print(round(time.clock_gettime(time.CLOCK_MONOTONIC_RAW) - time.clock_gettime(time.CLOCK_UPTIME_RAW), 1))' 2>/dev/null || echo 0; }   # seconds the host slept (macOS); 0 where the clock does not exist
slept_since() { awk -v a="$1" -v b="$(sleepsec)" 'BEGIN{print (b-a > 0.5) ? 1 : 0}'; }
med() { sort -n | awk '{a[NR]=$1} END {if (NR == 0) {printf "n=0"; exit} m = (NR % 2) ? a[(NR+1)/2] : (a[NR/2] + a[NR/2+1]) / 2; printf "n=%d min=%.2f median=%.2f max=%.2f", NR, a[1], m, a[NR]}'; }
medl() { if [ $# -eq 0 ]; then printf 'n=0'; else printf '%s\n' "$@" | awk NF | med; fi; }   # the arguments: bash 3.2 stops on an empty array under set -u, so the caller writes ${a[@]+"${a[@]}"}
round2() { perl -e "printf '%.2f', $2 - $1"; }
sum2() { perl -e "printf '%.2f', ($2 - $1) + ($4 - $3)"; }   # two intervals: what lies between them (reading the id of the lease) is in neither
E() { local st=$1; shift; ESTOL_STATE="$st" "$AB" "$@"; }
host_free() { memory_pressure 2>/dev/null | awk '/free percentage/ {gsub(/%/,"",$5); print $5}'; }
loadavg() { uptime | sed 's/.*load averages*: *//' | awk '{gsub(/,/,""); print $1}'; }
guard() { local f; f=$(host_free); if [ -n "$f" ] && [ "$f" -lt "$HOST_MIN_FREE" ]; then echo "host memory free $f% < $HOST_MIN_FREE%: stopping" >&2; ABORT=1; STATUS=1; return 1; fi; return 0; }
cleanup() {
  trap '' TERM HUP INT   # a second signal must not stop the removal half way
  [ -z "$ID" ] || E $S_SNAP down "$ID" >/dev/null 2>&1
  for p in $P $P-load; do ids=$(docker ps -aq --filter "label=agentbed.v2.profile=$p" 2>/dev/null); [ -z "$ids" ] || docker rm -f -v $ids >/dev/null 2>&1; done
  for t in $(docker images --format '{{.Repository}}:{{.Tag}}' 2>/dev/null | grep -E "^agentbed-golden/$P(-load)?/"); do docker rmi "$t" >/dev/null 2>&1; done
  rm -rf "$tmp"
}
trap 'exit 143' TERM HUP INT
trap cleanup EXIT
mem_of() {   # lease id -> MiB of its containers (docker stats)
  docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' 2>/dev/null | awk -v p="agentbed-$1-" 'index($1, p) == 1 {v=$2; if (v ~ /GiB/) {sub(/GiB/,"",v); v*=1024} else if (v ~ /KiB/) {sub(/KiB/,"",v); v/=1024} else sub(/MiB/,"",v); s+=v} END {printf "%.1f", s}'; }
budget_of() { E $S_POOL ls 2>/dev/null | awk -v id="$1" '$1 == id {print $(NF-1)}'; }   # ...MIB STATE: the PORTS column may be empty, so count from the end
id_of() { python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])' 2>/dev/null; }

# ---- the data and the profiles
MEMJ=; [ -z "${SQL_MEM:-}" ] || MEMJ=',"memory":"'$SQL_MEM'"'
case $SVC in
  pg|mysql) KIND=postgres; [ $SVC = mysql ] && KIND=mysql
      python3 -I "$HERE/schema_gen.py" $SVC $repo/fx $TABLES $SIZE || exit 2
      echo '{"name":"'$P'","services":{"db":{"kind":"'$KIND'","database":"app"'"$MEMJ"',"init_sql_files":["fx/schema.sql","fx/fixture.sql"]}},"key_paths":["fx"],"env":{"DATABASE_URL":"{db_dsn}"}}' > $PD
      echo '{"name":"'$P'-load","services":{"db":{"kind":"'$KIND'","database":"app"'"$MEMJ"'}},"env":{"DATABASE_URL":"{db_dsn}"}}' > $PL;;
  kafka) python3 -I - "$HERE/../examples/kafka.json" "$PD" "$PL" "$P" "$KPORT" "$SIZE" <<'PY' || exit 2
import json, sys
ex, pd, pl, name, port, size = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4], int(sys.argv[5]), int(sys.argv[6])
svc = json.load(open(ex))["services"]["kafka"]
svc["ports"] = {"main": port}   # a fixed port, as in the numbers published with v0.3.0, which refused a snapshot for a port that estol picks
svc["env"].update({"KAFKA_LISTENERS": "PLAINTEXT://:%d,CONTROLLER://:9093" % port, "KAFKA_ADVERTISED_LISTENERS": "PLAINTEXT://127.0.0.1:%d" % port})
svc["ready_cmd"] = ["/opt/kafka/bin/kafka-broker-api-versions.sh", "--bootstrap-server", "localhost:%d" % port]
load = {"name": name + "-load", "services": {"kafka": dict(svc, tmpfs=["/tmp/kafka-logs"], env=dict(svc["env"], KAFKA_LOG_DIRS="/tmp/kafka-logs"))}}
dsvc = dict(svc, snapshot="/var/lib/kafka/data", env=dict(svc["env"], KAFKA_LOG_DIRS="/var/lib/kafka/data"))
# the migrate command loads the broker from inside its build container (named agentbed-build-<key>-kafka, the only one)
cmd = ("c=$(docker ps --format '{{.Names}}' | grep -E '^agentbed-build-[0-9a-f]+-kafka$'); [ $(printf '%%s\\n' \"$c\" | wc -l) -eq 1 ] && [ -n \"$c\" ] || { echo 'migrate: want exactly one build container of a kafka service' >&2; exit 1; }; "
       "docker exec $c sh -c '/opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:%d --create --topic t0 --partitions 3 && "
       "/opt/kafka/bin/kafka-producer-perf-test.sh --topic t0 --num-records %d --record-size 200 --throughput -1 --producer-props bootstrap.servers=localhost:%d'") % (port, size, port)
json.dump(load, open(pl, "w"))
json.dump({"name": name, "services": {"kafka": dsvc}, "key_paths": ["fx"], "migrate": [["sh", "-c", cmd]]}, open(pd, "w"))
PY
      ;;
esac
now > $repo/fx/nonce   # a golden key of its own every run

check() {  # container -> the data found, empty when it cannot be read
  case $SVC in
    pg) docker exec "$1" psql -U admin -d app -Atq -c "select (select count(*) from information_schema.tables where table_schema='public') || ' ' || (select count(*) from t0) || ' ' || (select count(*) from t$((TABLES-1)))" 2>/dev/null;;
    mysql) docker exec -e MYSQL_PWD=root "$1" mysql -uroot app -Nse "select concat((select count(*) from information_schema.tables where table_schema='app'),' ',(select count(*) from t0),' ',(select count(*) from t$((TABLES-1))))" 2>/dev/null;;
    kafka) local n=0 s   # the broker may need a moment to answer for all 3 partitions
      while [ $n -lt 40 ]; do
        s=$(docker exec "$1" $KT/kafka-get-offsets.sh --bootstrap-server localhost:$KPORT --topic t0 2>/dev/null | awk -F: 'NF==3 {s+=$3; k++} END {if (k==3) print s}')
        [ -n "$s" ] && { echo "$s"; return; }; n=$((n+1)); sleep 0.5
      done;;
  esac
}
load_data() {  # container -> 0 when loaded
  case $SVC in
    pg) docker exec -i "$1" psql -U admin -d app -v ON_ERROR_STOP=1 -q < $repo/fx/schema.sql >/dev/null 2>$tmp/load.err && docker exec -i "$1" psql -U admin -d app -v ON_ERROR_STOP=1 -q < $repo/fx/fixture.sql >/dev/null 2>>$tmp/load.err;;
    mysql) docker exec -i -e MYSQL_PWD=root "$1" mysql -uroot app < $repo/fx/schema.sql >/dev/null 2>$tmp/load.err && docker exec -i -e MYSQL_PWD=root "$1" mysql -uroot app < $repo/fx/fixture.sql >/dev/null 2>>$tmp/load.err;;
    kafka) docker exec "$1" sh -c "$KT/kafka-topics.sh --bootstrap-server localhost:$KPORT --create --topic t0 --partitions 3 && $KT/kafka-producer-perf-test.sh --topic t0 --num-records $SIZE --record-size 200 --throughput -1 --producer-props bootstrap.servers=localhost:$KPORT" >$tmp/load.out 2>$tmp/load.err;;
  esac
}
offsets() { docker exec "$1" $KT/kafka-get-offsets.sh --bootstrap-server localhost:$KPORT --topic t0 2>/dev/null | sort; }   # lines t0:PARTITION:END
use_kafka() {  # container -> "write read_old read_new" in seconds, then "ok" or what went wrong
  local c=$1 t0 t1 t2 t3 t4 inc part from cnt r1 r2 why=
  offsets $c > $tmp/off.before
  t0=$(now); docker exec $c $KT/kafka-producer-perf-test.sh --topic t0 --num-records $K --record-size 200 --throughput -1 --producer-props bootstrap.servers=localhost:$KPORT >/dev/null 2>&1 || why="write failed"; t1=$(now)
  offsets $c > $tmp/off.after
  [ "$(wc -l < $tmp/off.before | tr -d ' ')" = 3 ] && [ "$(wc -l < $tmp/off.after | tr -d ' ')" = 3 ] || why="${why:+$why; }end offsets unreadable"
  set -- $(awk -F: 'FILENAME == ARGV[1] {b[$2]=$3; next} {d=$3-b[$2]; s+=d; if (d > m) {m = d; p = $2; o = b[$2]}} END {print s+0, p+0, o+0, m+0}' $tmp/off.before $tmp/off.after)
  inc=$1; part=$2; from=$3; cnt=$4
  [ "$inc" = "$K" ] || why="${why:+$why; }end offsets grew by $inc, want $K"
  t2=$(now); r1=$(docker exec $c $KT/kafka-console-consumer.sh --bootstrap-server localhost:$KPORT --topic t0 --partition 0 --offset 0 --max-messages $K --timeout-ms 20000 2>/dev/null | wc -l | tr -d ' '); t3=$(now)
  [ "$r1" = "$K" ] || why="${why:+$why; }read $r1 of the first $K records"
  r2=0; [ "$cnt" -gt 0 ] && r2=$(docker exec $c $KT/kafka-console-consumer.sh --bootstrap-server localhost:$KPORT --topic t0 --partition $part --offset $from --max-messages $cnt --timeout-ms 20000 2>/dev/null | wc -l | tr -d ' '); t4=$(now)
  { [ "$cnt" -gt 0 ] && [ "$r2" = "$cnt" ]; } || why="${why:+$why; }read $r2 of the $cnt new records of partition $part"
  echo "$(round2 $t0 $t1) $(round2 $t2 $t3) $(round2 $t3 $t4) ${why:-ok}"
}
use_one() {  # container: uses the lease and counts what went wrong; the times are left in UW UR UN, UOK=1 when everything worked
  local u; u=$(use_kafka "$1"); set -- $u
  UW=${1:-0}; UR=${2:-0}; UN=${3:-0}; UOK=0
  if [ "${4:-}" = ok ]; then UOK=1; else nbad=$((nbad+1)); echo "  $ARM round $RND: the use of the lease went wrong: ${u#* * * }"; fi
}

echo "== estol schema and fixture, row $ROW $(date -u +%FT%TZ), n=$N, G=$G, age=${AGE}s, batch=$B, binary $("$AB" version | head -1), sql memory ${SQL_MEM:-default}, host free $(host_free)%, load $(loadavg)"
cd $repo || exit 2
SLEEP_ROW0=$(sleepsec)

# ---- arm load
echo "-- $ROW"
ups=(); lds=(); tots=(); chs=(); wl=(); rl=(); nl=(); nbad=0; ARM=load
for RND in $(seq 0 "$N"); do
  guard || break
  z=$(sleepsec); t0=$(now); out=$(E $S_LOAD up --json --profile $PL 2>$tmp/up.err); t1=$(now); ID=$(printf '%s' "$out" | id_of); t1b=$(now)   # t1..t1b: the id is read in neither interval
  [ -n "$ID" ] || { echo "load: up failed: $(tail -1 $tmp/up.err)" >&2; STATUS=1; break; }
  c=agentbed-$ID-$CONT
  load_data "$c" || { echo "load: the load failed: $(tail -2 $tmp/load.err | tr '\n' ' ')" >&2; STATUS=1; E $S_LOAD down $ID >/dev/null 2>&1; ID=; break; }
  t2=$(now); tc0=$(now); got=$(check "$c"); tc1=$(now)
  [ "$got" = "$WANT" ] || { nbad=$((nbad+1)); echo "  load round $RND: check found '$got', want '$WANT'"; }
  [ $SVC = kafka ] && use_one "$c"
  E $S_LOAD down $ID >/dev/null 2>&1; ID=
  if [ "$(slept_since $z)" = 1 ]; then SLEPT=$((SLEPT+1)); echo "  load round $RND: THE HOST SLEPT"; continue; fi
  if [ "$RND" -gt 0 ]; then ups+=("$(round2 $t0 $t1)"); lds+=("$(round2 $t1b $t2)"); tots+=("$(sum2 $t0 $t1 $t1b $t2)"); chs+=("$(round2 $tc0 $tc1)"); [ $SVC = kafka ] && [ "$UOK" = 1 ] && { wl+=("$UW"); rl+=("$UR"); nl+=("$UN"); }; fi
done
echo "   load arm: estol up, no data:        $(medl ${ups[@]+"${ups[@]}"})   runs: ${ups[*]-}"
echo "             the load:                 $(medl ${lds[@]+"${lds[@]}"})   runs: ${lds[*]-}"
echo "             up + load:                $(medl ${tots[@]+"${tots[@]}"})   runs: ${tots[*]-}"
echo "             the check (not in it):    $(medl ${chs[@]+"${chs[@]}"})   runs: ${chs[*]-}"
if [ $SVC = kafka ]; then
  echo "             write of $K records:      $(medl ${wl[@]+"${wl[@]}"})   runs: ${wl[*]-}"
  echo "             read the first $K:        $(medl ${rl[@]+"${rl[@]}"})   runs: ${rl[*]-}"
  echo "             read the new records:     $(medl ${nl[@]+"${nl[@]}"})   runs: ${nl[*]-}"
fi
echo "             wrong data: $nbad"
BAD=$((BAD+nbad))

# ---- arm snap: golden builds, then up
gold=(); [ "$ABORT" = 1 ] || for g in $(seq 1 "$G"); do
  guard || break
  for t in $(docker images --format '{{.Repository}}:{{.Tag}}' | grep -E "^agentbed-golden/$P/"); do docker rmi "$t" >/dev/null 2>&1; done
  z=$(sleepsec); t0=$(now); E $S_SNAP golden --profile $PD >$tmp/golden.out 2>$tmp/golden.log; rc=$?; t1=$(now)
  [ $rc -eq 0 ] || { echo "snap: golden build failed: $(tail -3 $tmp/golden.log | tr '\n' ' ')" >&2; STATUS=1; break; }
  grep -q 'golden image(s) built in' $tmp/golden.log || { echo "snap: no golden build happened (a cache hit?)" >&2; STATUS=1; break; }
  if [ "$(slept_since $z)" = 1 ]; then SLEPT=$((SLEPT+1)); echo "  golden $g: THE HOST SLEPT"; continue; fi
  gold+=("$(round2 $t0 $t1)")
done
data=$(grep -o '[0-9]* MiB of data in [^ ]* (tmpfs of a lease: [0-9]* MiB)' $tmp/golden.log | tail -1)
echo "   golden build (first use):           $(medl ${gold[@]+"${gold[@]}"})   runs: ${gold[*]-}"
echo "             ${data:-no size line}; image: $(docker images --format '{{.Repository}}:{{.Tag}} {{.Size}}' | grep -E "^agentbed-golden/$P/" | tr '\n' ' ')"
ups=(); chs=(); wl=(); rl=(); nl=(); nbad=0; ARM=snap
if [ "$STATUS" = 0 ] && [ "$ABORT" = 0 ]; then for RND in $(seq 0 "$N"); do
  guard || break
  z=$(sleepsec); t0=$(now); out=$(E $S_SNAP up --json --profile $PD 2>$tmp/up.err); t1=$(now); ID=$(printf '%s' "$out" | id_of)
  [ -n "$ID" ] || { echo "snap: up failed: $(tail -1 $tmp/up.err)" >&2; STATUS=1; break; }
  c=agentbed-$ID-$CONT; tc0=$(now); got=$(check "$c"); tc1=$(now)
  [ "$got" = "$WANT" ] || { nbad=$((nbad+1)); echo "  snap round $RND: check found '$got', want '$WANT'"; }
  [ $SVC = kafka ] && use_one "$c"
  E $S_SNAP down $ID >/dev/null 2>&1; ID=
  if [ "$(slept_since $z)" = 1 ]; then SLEPT=$((SLEPT+1)); echo "  snap round $RND: THE HOST SLEPT"; continue; fi
  if [ "$RND" -gt 0 ]; then ups+=("$(round2 $t0 $t1)"); chs+=("$(round2 $tc0 $tc1)"); [ $SVC = kafka ] && [ "$UOK" = 1 ] && { wl+=("$UW"); rl+=("$UR"); nl+=("$UN"); }; fi
done; fi
echo "   snapshot arm: estol up:             $(medl ${ups[@]+"${ups[@]}"})   runs: ${ups[*]-}"
echo "             the check (not in it):    $(medl ${chs[@]+"${chs[@]}"})   runs: ${chs[*]-}"
if [ $SVC = kafka ]; then
  echo "             write of $K records:      $(medl ${wl[@]+"${wl[@]}"})   runs: ${wl[*]-}"
  echo "             read the first $K:        $(medl ${rl[@]+"${rl[@]}"})   runs: ${rl[*]-}"
  echo "             read the new records:     $(medl ${nl[@]+"${nl[@]}"})   runs: ${nl[*]-}"
fi
echo "             wrong data: $nbad"
BAD=$((BAD+nbad))

# ---- arm claim
cl=(); chs=(); fl=(); mm=(); bg=(); wl=(); rl=(); nl=(); fromp=0; nclaims=0; nbad=0; total=$((N + 1)); made=0; ARM=claim
if [ "$STATUS" = 0 ] && [ "$ABORT" = 0 ]; then
  E $S_POOL pool drain --profile $PD >/dev/null 2>&1
  while [ "$made" -lt "$total" ]; do
    b=$((total - made)); [ "$b" -gt "$B" ] && b=$B
    guard || break
    z=$(sleepsec); members=" "; line=
    for k in $(seq 1 "$b"); do   # `pool fill -n k` tops the pool up to k warm leases: the k-th call makes one
      t0=$(now); line=$(E $S_POOL pool fill -n "$k" --profile $PD 2>$tmp/fill.log | tail -1); t1=$(now)
      case "$line" in pool:*) ;; *) echo "claim: pool fill failed: $line $(tail -1 $tmp/fill.log)" >&2; STATUS=1; break 2;; esac
      [ "$(echo "$line" | awk '{print NF - 6}')" = "$k" ] || { echo "claim: pool fill -n $k made another number of warm leases: $line" >&2; STATUS=1; break 2; }   # "pool: N warm lease(s) of PROFILE: ID..."
      [ "$made" -gt 0 ] && fl+=("$(round2 $t0 $t1)")
    done
    members=" $(echo "$line" | awk -v k="$b" '{for (i = NF - k + 1; i <= NF; i++) printf "%s ", $i}')"
    sleep "$AGE" & wait $!   # a signal ends the wait at once
    if [ "$made" -gt 0 ]; then for id in $members; do mm+=("$(mem_of "$id")"); bg+=("$(budget_of "$id")"); done; fi
    for k in $(seq 1 "$b"); do
      RND=$((made + k - 1))   # the very first claim (round 0) is the warm-up
      t0=$(now); out=$(E $S_POOL up --json --profile $PD 2>$tmp/up.err); t1=$(now); ID=$(printf '%s' "$out" | id_of)
      [ -n "$ID" ] || { echo "claim: up failed: $(tail -1 $tmp/up.err)" >&2; STATUS=1; break 2; }
      c=agentbed-$ID-$CONT; tc0=$(now); got=$(check "$c"); tc1=$(now)
      [ "$got" = "$WANT" ] || { nbad=$((nbad+1)); echo "  claim: check found '$got', want '$WANT'"; }
      [ $SVC = kafka ] && use_one "$c"
      nclaims=$((nclaims+1)); case "$members" in *" $ID "*) fromp=$((fromp+1));; esac   # every claim, the warm-up too
      E $S_POOL down $ID >/dev/null 2>&1; ID=
      if [ "$RND" -gt 0 ]; then cl+=("$(round2 $t0 $t1)"); chs+=("$(round2 $tc0 $tc1)"); [ $SVC = kafka ] && [ "$UOK" = 1 ] && { wl+=("$UW"); rl+=("$UR"); nl+=("$UN"); }; fi
    done
    E $S_POOL pool drain --profile $PD >/dev/null 2>&1
    if [ "$(slept_since $z)" = 1 ]; then SLEPT=$((SLEPT+1)); echo "  claim batch from $((made+1)): THE HOST SLEPT"; fi
    made=$((made + b))
  done
fi
echo "   claim arm: estol up, a warm lease:  $(medl ${cl[@]+"${cl[@]}"})   runs: ${cl[*]-}"
echo "             the check (not in it):    $(medl ${chs[@]+"${chs[@]}"})   runs: ${chs[*]-}"
echo "             pool fill (one lease):    $(medl ${fl[@]+"${fl[@]}"})   runs: ${fl[*]-}"
echo "             warm lease, paused, after ${AGE}s: $(medl ${mm[@]+"${mm[@]}"}) MiB (docker stats; runs: ${mm[*]-})   budget in estol ls: $(medl ${bg[@]+"${bg[@]}"}) MiB"
if [ $SVC = kafka ]; then
  echo "             write of $K records:      $(medl ${wl[@]+"${wl[@]}"})   runs: ${wl[*]-}"
  echo "             read the first $K:        $(medl ${rl[@]+"${rl[@]}"})   runs: ${rl[*]-}"
  echo "             read the new records:     $(medl ${nl[@]+"${nl[@]}"})   runs: ${nl[*]-}"
fi
echo "             claims that got a warm lease: $fromp of $nclaims (the warm-up claim included); wrong data: $nbad"
BAD=$((BAD+nbad))
[ "$fromp" = "$nclaims" ] && [ "$nclaims" = "$total" ] || { echo "claim: not every claim got a warm lease, or not every claim was made" >&2; STATUS=1; }

SL=$(awk -v a="$SLEEP_ROW0" -v b="$(sleepsec)" 'BEGIN{print b-a}')
if awk -v x="$SL" 'BEGIN{exit !(x>0.5)}'; then SLEPT=$((SLEPT+1)); echo "THE HOST SLEPT ${SL} s during this row"; fi
[ "$SLEPT" = 0 ] && [ "$BAD" = 0 ] && [ "$ABORT" = 0 ] || STATUS=1
echo "   row $ROW: $([ $STATUS = 0 ] && echo ok || echo FAILED) (wrong data $BAD, rounds with a sleep $SLEPT, host slept ${SL} s), load average at the end $(loadavg)"
echo "daemon after: $(docker ps -aq | wc -l | tr -d ' ') containers, $(docker volume ls -q | wc -l | tr -d ' ') volumes (all, not only of this row)"
exit $STATUS
