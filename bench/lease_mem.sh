#!/usr/bin/env bash
# Memory of ONE lease while a test command runs alone on the daemon, n runs. A sampler reads `docker stats` about once a
# second and sums the memory of the lease's containers; the script prints the peak and the median of that sum per run.
# Usage: TEST_CMD='go test -count=1 ./... -run "$1"' lease_mem.sh REPO_DIR PROFILE_FILE OUT_DIR [GROUP] [RUNS=3]
#   TEST_CMD   required: a shell snippet, run as `estol run --profile PROFILE_FILE -- sh -c "$TEST_CMD" sh GROUP` in REPO_DIR
#              ($1 is GROUP; leave GROUP out if the command does not need it)
#   GROUP      optional label passed to TEST_CMD as $1 (default "all")
#   OUT_DIR    mem_runN.txt (the samples: MiB of the service named pg, MiB of the other services) and runN.log go here
#   env: AB (estol binary, default ./estol), the daemon as in daemon.sh
# Containers are selected by the name prefix agentbed- (the stored prefix of estol's containers) and the daemon must hold no
# other lease: the sum would include it. A service named pg counts as the database, every other service as "other".
# Needs python3 and docker.
set -u
. "$(dirname "$0")/daemon.sh"  # AB, and one daemon for estol and plain docker
REPO=${1:?usage: lease_mem.sh REPO_DIR PROFILE_FILE OUT_DIR [GROUP] [RUNS] (env TEST_CMD)}; PROFILE=${2:?profile file}; OUT=${3:?out dir}; GROUP=${4:-all}; RUNS=${5:-3}
TEST_CMD=${TEST_CMD:?TEST_CMD: a shell snippet that runs the tests, $1 = GROUP}
PROFILE=$(cd "$(dirname "$PROFILE")" && pwd)/$(basename "$PROFILE")
mkdir -p "$OUT"; OUT=$(cd "$OUT" && pwd); cd "$REPO" || exit 2
tmp=$(mktemp -d) || exit 2; trap 'touch "$tmp/stop"; rm -rf "$tmp"' EXIT
export ESTOL_STATE=${ESTOL_STATE:-$tmp/state}; mkdir -p "$ESTOL_STATE"  # a state dir of its own: estol keeps what earlier leases peaked at there and budgets the next ones by it, which would change the later repetitions
echo "# $(date -u +%FT%TZ) group=$GROUP runs=$RUNS one lease at a time, samples ~1/s of the lease's containers"
"$AB" golden --profile "$PROFILE" 2>/dev/null | tail -1
for r in $(seq 1 "$RUNS"); do
  rm -f "$tmp/stop"; : > "$OUT/mem_run$r.txt"
  ( while [ ! -e "$tmp/stop" ]; do
      docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' 2>/dev/null | awk '$1 ~ /^agentbed-/ {v=$2; if (v ~ /GiB/) {sub(/GiB/,"",v); v*=1024} else sub(/MiB/,"",v); if ($1 ~ /-pg$/) p+=v; else rd+=v} END {if (p+rd>0) printf "%.0f %.0f\n", p, rd}' >> "$OUT/mem_run$r.txt"
    done ) & SP=$!
  "$AB" run --profile "$PROFILE" -- sh -c "$TEST_CMD" sh "$GROUP" > "$OUT/run$r.log" 2>&1; rc=$?
  touch "$tmp/stop"; wait $SP 2>/dev/null
  python3 - "$OUT/mem_run$r.txt" "$r" "$rc" <<'PY'
import sys
rows=[l.split() for l in open(sys.argv[1]) if len(l.split())==2]
if not rows:
    print(f"  run {sys.argv[2]} (rc={sys.argv[3]}): no samples")
    sys.exit(0)
pg=[int(r[0]) for r in rows]; rd=[int(r[1]) for r in rows]; tot=[a+b for a,b in zip(pg,rd)]
print(f"  run {sys.argv[2]} (rc={sys.argv[3]}): {len(rows)} samples, lease peak {max(tot)} MiB (pg {max(pg)}, other {max(rd)}), median {sorted(tot)[len(tot)//2]} MiB")
PY
done
