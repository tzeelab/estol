#!/usr/bin/env bash
# Concurrency check on a real repository: run groups of its tests one after another (each with its own lease), then all at
# once (each with its own lease), then two copies of each group at once, and compare the PASS/FAIL sets and exit codes.
# Usage: GROUPS_LIST="a b c" TEST_CMD='go test -count=1 -v ./... -run "$1"' proof_repo.sh REPO_DIR PROFILE_FILE OUT_DIR
#   REPO_DIR      the checkout the tests run in (also where estol reads the profile's paths from)
#   PROFILE_FILE  an estol profile, as a path relative to where you run this from, or absolute
#   OUT_DIR       logs and exit codes go here (created)
#   GROUPS_LIST   required: names of test groups, separated by spaces; whatever your TEST_CMD understands
#   TEST_CMD      required: a shell snippet, run as `estol run --profile PROFILE_FILE -- sh -c "$TEST_CMD" sh GROUP` in REPO_DIR,
#                 so $1 is the group name and the lease's environment variables are set. Its output must contain `go test -v`
#                 result lines ("--- PASS: TestName (0.1s)") for the PASS/FAIL comparison; the exit codes are compared anyway.
#   AB            estol binary (default ./estol)
# Needs perl (for the clock) and python3.
set -u
. "$(dirname "$0")/daemon.sh"  # AB, and one daemon for estol and plain docker
REPO=${1:?usage: proof_repo.sh REPO_DIR PROFILE_FILE OUT_DIR (env GROUPS_LIST, TEST_CMD)}; PROFILE=${2:?profile file}; OUT=${3:?output dir}
GROUPS_LIST=${GROUPS_LIST:?GROUPS_LIST: test group names, separated by spaces}; TEST_CMD=${TEST_CMD:?TEST_CMD: a shell snippet that runs one group, $1 = the group name}
PROFILE=$(cd "$(dirname "$PROFILE")" && pwd)/$(basename "$PROFILE")
mkdir -p "$OUT"; OUT=$(cd "$OUT" && pwd); cd "$REPO" || exit 2
export ESTOL_STATE=${ESTOL_STATE:-$OUT/state}; mkdir -p "$ESTOL_STATE"  # a state dir of its own: estol keeps what earlier leases peaked at there and budgets the next ones by it, which would change the later phases
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }  # not python: its start-up time would sit inside every interval
run_group() { # $1 group, $2 label -> log file, prints seconds
  local g=$1 label=$2 t0 t1
  t0=$(now)
  "$AB" run --profile "$PROFILE" -- sh -c "$TEST_CMD" sh "$g" > "$OUT/$label.log" 2>&1
  echo $? > "$OUT/$label.rc"; t1=$(now)
  python3 -c "print(round($t1-$t0,1))" > "$OUT/$label.sec"
}
status_set() { grep -E '^\s*--- (PASS|FAIL|SKIP): ' "$1" | sed -E 's/ \([0-9.]+s\)//; s/^\s+//' | sort; }

echo "# $(date -u +%FT%TZ) repo=$(basename "$REPO") commit=$(git rev-parse --short HEAD 2>/dev/null || echo none) groups=[$GROUPS_LIST]"
"$AB" golden --profile "$PROFILE" 2>"$OUT/golden.log"; echo "golden: $(tail -1 "$OUT/golden.log" | cut -c1-120)"
echo "--- 1. sequential (one lease at a time)"
T0=$(now)
for g in $GROUPS_LIST; do run_group "$g" "seq_$g"; echo "  $g: rc=$(cat "$OUT/seq_$g.rc") $(cat "$OUT/seq_$g.sec")s tests=$(status_set "$OUT/seq_$g.log" | wc -l | tr -d ' ')"; done
T1=$(now); SEQ=$(python3 -c "print(round($T1-$T0,1))"); echo "  total wall: ${SEQ}s"
echo "--- 2. parallel (all groups at once, one lease each)"
T0=$(now); for g in $GROUPS_LIST; do run_group "$g" "par_$g" & done; wait; T1=$(now); PAR=$(python3 -c "print(round($T1-$T0,1))")
for g in $GROUPS_LIST; do echo "  $g: rc=$(cat "$OUT/par_$g.rc") $(cat "$OUT/par_$g.sec")s"; done; echo "  total wall: ${PAR}s"
echo "--- 3. stress: two copies of every group at once (same tests, concurrent leases)"
T0=$(now); for g in $GROUPS_LIST; do run_group "$g" "dup1_$g" & run_group "$g" "dup2_$g" & done; wait; T1=$(now); DUP=$(python3 -c "print(round($T1-$T0,1))")
echo "  total wall: ${DUP}s for $(( $(echo $GROUPS_LIST | wc -w) * 2 )) concurrent runs"
echo "--- 4. compare PASS/FAIL sets with the sequential run"
BAD=0
for g in $GROUPS_LIST; do
  for l in par dup1 dup2; do
    if diff <(status_set "$OUT/seq_$g.log") <(status_set "$OUT/${l}_$g.log") >/dev/null && [ "$(cat "$OUT/${l}_$g.rc")" = "$(cat "$OUT/seq_$g.rc")" ]; then r=same; else r=DIFFERENT; BAD=1; fi
    echo "  $g $l: $r (pass=$(status_set "$OUT/${l}_$g.log" | grep -c PASS) fail=$(status_set "$OUT/${l}_$g.log" | grep -c FAIL))"
  done
done
echo "--- 5. leftovers: leases $("$AB" ls --profile "$PROFILE" | tail -1)"
echo "summary: sequential ${SEQ}s, parallel ${PAR}s, duplicated ${DUP}s, differences=$BAD"
exit $BAD
