#!/usr/bin/env bash
# Kafka with a snapshot on a port estol picks (port 0), as shipped in examples/kafka-snapshot, against the empty broker of examples/kafka.json (port 0 too).
# Usage: kafka_snapshot.sh [N=5]    env: AB (estol binary, default ./estol), the daemon as in daemon.sh, POOL_AGE (125: seconds the warm leases wait), CLAIMS (3), HOST_MIN_FREE (25).
# Rounds: a round 0 that is not reported, then N; in every round, one after the other, `estol up` of the empty broker (time) and `estol up` of the snapshot (time).
# After the snapshot `up` the data is read twice, not timed: with a client container of the broker's image on the daemon's host network (kafka-get-offsets of the topic
# `events` must print events:0:1000), and from the host that runs this script with bench/kafka_probe.py, a raw-protocol probe (Metadata and ListOffsets, not a Kafka client)
# that connects to the address the broker advertises. Both must succeed in every round. Then `estol pool fill -n CLAIMS` (time), the warm leases wait POOL_AGE seconds,
# and CLAIMS claims follow (`estol up`, time), each read back both ways. The golden build is timed once.
# Reported: median [min..max] of each timed column, how many `up` of Kafka took more than 3 s (the broker starts in one of two modes, a start of about 2.3 s or of about 3.3 s),
# the golden build, the memory of the paused warm leases (docker stats) against their budget in `estol ls`, the number of failed checks, and whether the host slept (macOS: the
# time read before and after each timed call; a call that slept is reported and not counted). Stops with exit 1 when memory_pressure reports less than HOST_MIN_FREE percent free
# (macOS only) or a container of a profile other than kafka-app and kafka-snapshot appears. Exit 0 only when every start worked, every check found the data, every claim was a lease the fill made, and nothing slept.
# One run at a time per daemon. Needs apache/kafka:3.9.0 in the daemon (nothing is pulled), python3, perl and git on the host.
set -u
export LC_ALL=C; umask 077
N=${1:-5}; HERE=$(cd "$(dirname "$0")" && pwd)
case $N in ''|*[!0-9]*|0*) echo "N must be a positive number" >&2; exit 2;; esac
. "$HERE/daemon.sh"
AGE=${POOL_AGE:-125}; NCLAIM=${CLAIMS:-3}; case $NCLAIM in ''|*[!0-9]*|0*) echo "CLAIMS must be a positive number" >&2; exit 2;; esac; HOST_MIN_FREE=${HOST_MIN_FREE:-25}; IMG=apache/kafka:3.9.0
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }
sleepsec() { python3 -I -c 'import time; print(round(time.clock_gettime(time.CLOCK_MONOTONIC_RAW) - time.clock_gettime(time.CLOCK_UPTIME_RAW), 1))' 2>/dev/null || echo 0; }   # seconds the host slept (macOS); 0 where the clock does not exist
slept_since() { awk -v a="$1" -v b="$(sleepsec)" 'BEGIN{print (b-a > 0.5) ? 1 : 0}'; }
host_free() { memory_pressure 2>/dev/null | awk '/free percentage/ {gsub(/%/,"",$5); print $5}'; }
med() { awk 'NF' | sort -n | awk '{a[NR]=$1} END {if (NR == 0) {printf "n=0"; exit} m = (NR % 2) ? a[(NR+1)/2] : (a[NR/2] + a[NR/2+1]) / 2; printf "n=%d median=%.2f [%.2f..%.2f]", NR, m, a[1], a[NR]}'; }
docker image inspect $IMG >/dev/null 2>&1 || { echo "$IMG is not in the daemon (nothing is pulled)" >&2; exit 2; }
for p in kafka-app kafka-snapshot; do
  found=$(docker ps -aq --filter "label=agentbed.v2.profile=$p" 2>&1) || { echo "docker does not answer: $found" >&2; exit 2; }
  [ -z "$found" ] || { echo "a container of the profile $p exists: another run, or a leftover of one; remove it first" >&2; exit 2; }
done
GOLD0=$(docker images --format '{{.Repository}}:{{.Tag}}' 2>/dev/null | grep -E "^agentbed-golden/kafka-snapshot/" | sort)   # golden images that are not of this run stay
tmp=$(mktemp -d) || exit 2; mkdir -p $tmp/es $tmp/ss $tmp/st-e $tmp/st-s $tmp/st-p
cp "$HERE/../examples/kafka.json" $tmp/es/.estol.json; git -C $tmp/es init -q
cp -R "$HERE/../examples/kafka-snapshot/." $tmp/ss/; git -C $tmp/ss init -q; date +%s > $tmp/ss/fixtures/nonce   # a golden key of its own every run
EE() { (cd $tmp/es && ESTOL_STATE=$tmp/st-e "$AB" "$@"); }; ES_() { (cd $tmp/ss && ESTOL_STATE=$tmp/st-s "$AB" "$@"); }; EP() { (cd $tmp/ss && ESTOL_STATE=$tmp/st-p "$AB" "$@"); }
IDS=
cleanup() {
  trap '' TERM HUP INT
  for i in $IDS; do ES_ down $i >/dev/null 2>&1; EE down $i >/dev/null 2>&1; EP down $i >/dev/null 2>&1; done
  EP pool drain >/dev/null 2>&1
  for p in kafka-app kafka-snapshot; do ids=$(docker ps -aq --filter "label=agentbed.v2.profile=$p" 2>/dev/null); [ -z "$ids" ] || docker rm -f -v $ids >/dev/null 2>&1; done
  for t in $(docker images --format '{{.Repository}}:{{.Tag}}' 2>/dev/null | grep -E "^agentbed-golden/kafka-snapshot/" | sort | comm -13 <(printf '%s\n' "$GOLD0") -); do docker rmi "$t" >/dev/null 2>&1; done
  rm -rf "$tmp"
}
trap 'exit 143' TERM HUP INT; trap cleanup EXIT
STATUS=0; BADCHK=0; SLEPT=0; FAILCLAIM=0; FAILUP=0
echo "== estol kafka snapshot on a port estol picks $(date -u +%FT%TZ), n=$N, pool age ${AGE}s, claims $NCLAIM, binary $("$AB" version | head -1), host free $(host_free)%"
mine() { docker ps -a --format '{{.Names}} {{.Label "agentbed.v2.profile"}}' | awk '$1 ~ /^agentbed-/ && $2 != "kafka-app" && $2 != "kafka-snapshot" && $1 !~ /^agentbed-build-/' | head -3; }
guard() { local f x; f=$(host_free); if [ -n "$f" ] && [ "$f" -lt "$HOST_MIN_FREE" ]; then echo "host memory free $f% < $HOST_MIN_FREE%: stopping"; STATUS=1; return 1; fi
  x=$(mine); [ -z "$x" ] || { echo "a container that is not of this run: $x"; STATUS=1; return 1; }; return 0; }
idof() { python3 -I -c 'import json,sys; r=json.load(sys.stdin); print(r["id"], r["services"]["kafka"]["addr"])'; }
check() {  # addr id: read the data two ways; 0 when both are right
  local addr=$1 id=$2 k1 k2 bad=0
  k1=$(docker run --rm --pull never --network host $IMG /opt/kafka/bin/kafka-get-offsets.sh --bootstrap-server $addr --topic events 2>/dev/null | tr -d '\r')
  k2=$(python3 -I "$HERE/kafka_probe.py" $addr events 2>&1 | tr '\n' ' ')
  [ "$k1" = "events:0:1000" ] || { echo "  CHECK client container: lease $id: '$k1'"; bad=1; }
  case "$k2" in "advertised $addr events:0:1000 ") ;; *) echo "  CHECK host probe: lease $id: '$k2'"; bad=1;; esac
  [ $bad = 0 ] || BADCHK=$((BADCHK+1)); return $bad
}
timed_up() {  # EE | ES_ | EP: prints "seconds id address slept"
  local fn=$1 z t0 t1 o
  z=$(sleepsec); t0=$(now); o=$($fn up --json 2>$tmp/up.err); t1=$(now)
  printf '%s %s %s\n' "$(perl -e "printf '%.2f', $t1 - $t0")" "$(echo "$o" | idof 2>/dev/null || echo "NONE NONE")" "$(slept_since "$z")"
}
z=$(sleepsec); t0=$(now); ES_ golden >$tmp/g.out 2>$tmp/g.log || { echo "the golden build failed: $(tail -3 $tmp/g.log | tr '\n' ' ')" >&2; exit 1; }; t1=$(now)
echo "golden build, once: $(perl -e "printf '%.2f', $t1 - $t0") s; $(grep -o '[0-9]* MiB of data in [^ ]*' $tmp/g.log | tail -1)"
AE=(); AS=(); AP=(); FP=
echo "-- rounds (round 0 is the warm-up and is not reported)"
for r in $(seq 0 $N); do
  guard || break
  set -- $(timed_up EE); es=$1; id=$2; sl=$4; IDS="$id"; EE down $id >/dev/null 2>&1; IDS=
  [ "$id" != NONE ] || { echo "  the empty broker did not start: $(tail -2 $tmp/up.err | tr '\n' ' ')"; FAILUP=$((FAILUP+1)); }
  set -- $(timed_up ES_); ss=$1; sid=$2; saddr=$3; ssl=$4; IDS="$sid"
  [ "$sid" != NONE ] || { echo "  the snapshot lease did not start: $(tail -2 $tmp/up.err | tr '\n' ' ')"; FAILUP=$((FAILUP+1)); }
  echo "round $r: empty broker up $es s (slept $sl); snapshot up $ss s (slept $ssl); lease $sid at $saddr"
  if [ "$ssl" = 1 ] || [ "$sl" = 1 ]; then SLEPT=$((SLEPT+1)); elif [ $r -gt 0 ] && [ "$id" != NONE ] && [ "$sid" != NONE ]; then AE+=($es); AS+=($ss); fi
  check $saddr $sid
  [ $r -ne 1 ] || FP=$(ES_ ls 2>/dev/null | awk -v id=$sid '$1 == id {print $(NF-1)}')   # MIB column: the PORTS column may be empty, so count from the end
  ES_ down $sid >/dev/null 2>&1; IDS=
done
if [ $STATUS = 0 ]; then
  echo "-- pool: fill -n $NCLAIM, then wait ${AGE}s"
  z=$(sleepsec); t0=$(now); EP pool fill -n $NCLAIM >$tmp/fill.out 2>$tmp/fill.log; fillrc=$?; t1=$(now)
  echo "pool fill -n $NCLAIM: $(perl -e "printf '%.2f', $t1 - $t0") s, exit $fillrc; $(tail -1 $tmp/fill.out | tr '\n' ' '); slept $(slept_since "$z")"
  [ $fillrc = 0 ] && [ "$(tail -1 $tmp/fill.out | grep -o '^pool: [0-9]*' | grep -o '[0-9]*')" = "$NCLAIM" ] || { echo "the fill did not make $NCLAIM warm leases: $(tail -2 $tmp/fill.log | tr '\n' ' ')"; FAILUP=$((FAILUP+1)); }
  z=$(sleepsec); sleep $AGE; [ "$(slept_since "$z")" = 0 ] || { echo "the host slept during the wait"; SLEPT=$((SLEPT+1)); }
  echo "paused warm leases: $(docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' | awk '$1 ~ /^agentbed-/ && $1 !~ /build/ {v=$2; if (v ~ /GiB/) {sub(/GiB/,"",v); v*=1024} else sub(/MiB/,"",v); s+=v} END {printf "%.1f MiB in total", s}'); budgets in estol ls: $(EP ls 2>/dev/null | awk 'NR>1 && $1 ~ /^[0-9a-f]{8}$/ {printf "%s ", $(NF-1)}')MiB"
  for c in $(seq 1 $NCLAIM); do
    guard || break
    set -- $(timed_up EP); cs=$1; cid=$2; caddr=$3; csl=$4; IDS="$IDS $cid"
    echo "claim $c: up $cs s (slept $csl); lease $cid at $caddr"
    if [ "$csl" = 1 ]; then SLEPT=$((SLEPT+1)); else AP+=($cs); fi
    case " $(tail -1 $tmp/fill.out) " in *" $cid "*) ;; *) echo "  claim $c is not a lease the fill made"; FAILCLAIM=$((FAILCLAIM+1));; esac
    check $caddr $cid; EP down $cid >/dev/null 2>&1
  done; IDS=
fi
echo
echo "empty broker, up (examples/kafka.json):         $(printf '%s\n' ${AE[@]+"${AE[@]}"} | med); more than 3 s: $(printf '%s\n' ${AE[@]+"${AE[@]}"} | awk '$1 > 3 {n++} END {print n+0}') of ${#AE[@]}"
echo "snapshot, up (examples/kafka-snapshot):         $(printf '%s\n' ${AS[@]+"${AS[@]}"} | med); more than 3 s: $(printf '%s\n' ${AS[@]+"${AS[@]}"} | awk '$1 > 3 {n++} END {print n+0}') of ${#AS[@]}"
echo "claim of a warm lease, up:                      $(printf '%s\n' ${AP[@]+"${AP[@]}"} | med); budget of the snapshot lease in estol ls: ${FP:-?} MiB"
echo "failed checks: $BADCHK; starts that failed: $FAILUP; claims that were not a warm lease: $FAILCLAIM; calls that slept: $SLEPT; host free after $(host_free)%"
[ $STATUS = 0 ] && [ $BADCHK = 0 ] && [ $FAILCLAIM = 0 ] && [ $FAILUP = 0 ] && [ $SLEPT = 0 ] || STATUS=1
exit $STATUS
