#!/usr/bin/env bash
# N concurrent runs of a repository's tests, each in its own lease, repeated REPS times, with memory sampled inside the
# docker VM and on the host. Compares every run's PASS/FAIL set and exit code with a baseline: the same group run alone.
# Usage: GROUPS_LIST="a b c" TEST_CMD='"$BENCH_TMP/pkg.test" -test.v -test.run "$1"' PREP_CMD='go test -c -o "$BENCH_TMP/pkg.test" ./...' \
#          scale.sh REPO_DIR PROFILE_FILE OUT_DIR
#   GROUPS_LIST   required: names of test groups, separated by spaces; run i of a repetition uses group number i mod (number of groups)
#   TEST_CMD      required: a shell snippet, run as `estol run --profile PROFILE_FILE -- sh -c "$TEST_CMD" sh GROUP` in REPO_DIR
#                 ($1 is the group name). Its output must contain `go test -v` result lines ("--- PASS: TestName") for the comparison.
#   PREP_CMD      optional: a shell snippet run once in REPO_DIR before anything else, for a step you do not want N times (for
#                 instance compiling the test binary once, so ten runs do not mean ten link steps on the host)
#   BENCH_TMP     exported to both snippets: a temporary directory that is removed when the script ends
#   env: AB (estol binary, default ./estol), the daemon as in daemon.sh, VM (colima profile, for the VM memory samples;
#        default $ESTOL_VM, else $AGENTBED_VM, else "agentbed"), N (10), REPS (3), HOST_MIN_FREE (20 = abort below 20% free host
#        memory; read with macOS `memory_pressure`, where that is missing the host memory is not checked)
# The container memory is that of containers named agentbed-* (the stored name prefix); the lease count is that of
# services named pg. The memory samples need colima; without it the VM columns show 0. Needs perl, python3.
set -u
. "$(dirname "$0")/daemon.sh"  # AB, and one daemon for estol and plain docker
REPO=${1:?usage: scale.sh REPO_DIR PROFILE_FILE OUT_DIR (env GROUPS_LIST, TEST_CMD, PREP_CMD)}; PROFILE=${2:?profile file}; OUT=${3:?output dir}
VM=${VM:-${ESTOL_VM:-${AGENTBED_VM:-agentbed}}}; N=${N:-10}; REPS=${REPS:-3}; HOST_MIN_FREE=${HOST_MIN_FREE:-20}
GROUPS_LIST=${GROUPS_LIST:?GROUPS_LIST: test group names, separated by spaces}; TEST_CMD=${TEST_CMD:?TEST_CMD: a shell snippet that runs one group, $1 = the group name}
PROFILE=$(cd "$(dirname "$PROFILE")" && pwd)/$(basename "$PROFILE")
mkdir -p "$OUT"; OUT=$(cd "$OUT" && pwd); tmp=$(mktemp -d) || exit 2; trap 'touch "$tmp/stop"; rm -rf "$tmp"' EXIT
export ESTOL_STATE=${ESTOL_STATE:-$tmp/state}; mkdir -p "$ESTOL_STATE"  # a state dir of its own: estol keeps what earlier leases peaked at there and budgets the next ones by it, which would change the later repetitions
export BENCH_TMP=$tmp
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }  # not python: its start-up time would sit inside every interval
status_set() { grep -E '^\s*--- (PASS|FAIL|SKIP): ' "$1" | sed -E 's/ \([0-9.]+s\)//; s/^\s+//' | sort; }
cd "$REPO" || exit 2
if [ -n "${PREP_CMD:-}" ]; then sh -c "$PREP_CMD" || exit 2; fi
run_one() { # group logfile
  "$AB" run --profile "$PROFILE" -- sh -c "$TEST_CMD" sh "$1" > "$2" 2>&1
  echo $? > "$2.rc"
}
# two loops: the VM's memory every ~0.3 s (cheap), the containers' memory and the lease count every ~2 s (docker stats is slow)
vm_sampler() {
  while [ ! -e "$tmp/stop" ]; do
    vm=$(colima ssh -p "$VM" -- free -m 2>/dev/null | awk '/^Mem:/ {print $3, $7}')
    hf=$(memory_pressure 2>/dev/null | awk '/free percentage/ {gsub(/%/,"",$5); print $5}')
    echo "${vm:-0 0} ${hf:-100}" >> "$tmp/vm_samples"
    if [ "${hf:-100}" -lt "$HOST_MIN_FREE" ]; then touch "$tmp/abort"; fi
    sleep 0.3
  done
}
ct_sampler() {
  while [ ! -e "$tmp/stop" ]; do
    ct=$(docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' 2>/dev/null | awk '$1 ~ /^agentbed-/ {v=$2; if (v ~ /GiB/) {sub(/GiB/,"",v); v*=1024} else sub(/MiB/,"",v); s+=v} END {printf "%.0f", s}')
    n=$(docker ps -q --filter label=agentbed.v2.service=pg 2>/dev/null | wc -l | tr -d ' ')
    echo "${ct:-0} ${n:-0}" >> "$tmp/ct_samples"
  done
}
echo "# $(date -u +%FT%TZ) repo=$(basename "$REPO") commit=$(git rev-parse --short HEAD 2>/dev/null || echo none) N=$N reps=$REPS groups=[$GROUPS_LIST]"
"$AB" doctor --profile "$PROFILE" 2>&1 | sed -n 1,3p
"$AB" golden --profile "$PROFILE" 2>"$OUT/golden.log"; echo "golden: $(tail -1 "$OUT/golden.log" | cut -c1-100)"
echo "--- baseline: each group alone, one lease"
for g in $GROUPS_LIST; do
  t0=$(now); run_one "$g" "$OUT/base_$g.log"; t1=$(now)
  echo "  $g: rc=$(cat "$OUT/base_$g.log.rc") $(python3 -c "print(round($t1-$t0,1))")s tests=$(status_set "$OUT/base_$g.log" | wc -l | tr -d ' ')"
done
set -- $GROUPS_LIST; NG=$#
for rep in $(seq 1 "$REPS"); do
  : > "$tmp/vm_samples"; : > "$tmp/ct_samples"; rm -f "$tmp/abort" "$tmp/stop"
  vm_sampler & SP=$!; ct_sampler & SP2=$!
  sleep 3
  t0=$(now); PIDS=""
  for i in $(seq 0 $((N-1))); do
    g=$(echo $GROUPS_LIST | cut -d' ' -f$((i % NG + 1)))
    run_one "$g" "$OUT/rep${rep}_run${i}_$g.log" & PIDS="$PIDS $!"
  done
  while :; do
    alive=0; for p in $PIDS; do kill -0 "$p" 2>/dev/null && alive=1; done
    [ $alive = 0 ] && break
    if [ -e "$tmp/abort" ]; then echo "  ABORT: host free memory fell below ${HOST_MIN_FREE}%"; for p in $PIDS; do kill -TERM "$p" 2>/dev/null; done; sleep 5; break; fi
    sleep 1
  done
  wait $PIDS 2>/dev/null; t1=$(now); sleep 3; touch "$tmp/stop"; wait $SP $SP2 2>/dev/null
  diffs=0; fails=0
  for i in $(seq 0 $((N-1))); do
    g=$(echo $GROUPS_LIST | cut -d' ' -f$((i % NG + 1))); f="$OUT/rep${rep}_run${i}_$g.log"
    if ! diff <(status_set "$OUT/base_$g.log") <(status_set "$f") >/dev/null || [ "$(cat "$f.rc" 2>/dev/null)" != "$(cat "$OUT/base_$g.log.rc")" ]; then diffs=$((diffs+1)); fi
  done
  python3 - "$tmp" "$t0" "$t1" "$rep" "$diffs" "$N" "$OUT" <<'PY'
import sys
d,t0,t1,rep,diffs,n,OUT=sys.argv[1],float(sys.argv[2]),float(sys.argv[3]),sys.argv[4],sys.argv[5],sys.argv[6],sys.argv[7]
vm=[l.split() for l in open(d+"/vm_samples") if len(l.split())==3]
ct=[l.split() for l in open(d+"/ct_samples") if len(l.split())==2]
used=[int(r[0]) for r in vm]; avail=[int(r[1]) for r in vm]; hf=[int(r[2]) for r in vm]
cm=[int(r[0]) for r in ct]; nl=[int(r[1]) for r in ct]
print(f"  rep {rep}: wall {t1-t0:.1f}s, runs with a different PASS/FAIL set or exit code than baseline: {diffs} of {n}")
per=[a/b for a,b in zip(cm,nl) if b]
print(f"         VM used peak {max(used)} MiB (idle before: {used[0]}), VM available min {min(avail)} MiB, {len(vm)} VM samples; estol containers peak {max(cm)} MiB in total, leases seen up at once: {max(nl)}, highest memory per lease at one sample {max(per):.0f} MiB (not the per-lease peak: leases of different groups peak at different times; see lease_mem.sh), host free min {min(hf)}%")
import shutil; shutil.copy(d+"/vm_samples", f"{OUT}/rep{rep}_vm_samples.txt"); shutil.copy(d+"/ct_samples", f"{OUT}/rep{rep}_ct_samples.txt")
PY
  echo "         leftovers: $("$AB" ls --profile "$PROFILE" | tail -1)"
done
echo "# done $(date -u +%FT%TZ)"
