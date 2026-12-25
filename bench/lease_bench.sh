#!/usr/bin/env bash
# Lease cost: time to create a lease (golden image already built), serial n times, then N at once, plus memory.
# Usage: lease_bench.sh PROFILE_FILE [REPO_DIR=.] [SERIAL_N=5] [PARALLEL_N=8]
# PROFILE_FILE is read relative to the directory you run this from; the profile's own paths (init files, key_paths) are
# relative to the profile's directory. REPO_DIR is the directory the lease commands run in (a git checkout, or any directory
# with the profile's files). env: AB (estol binary, default ./estol), the daemon as in daemon.sh.
# The memory section counts containers named agentbed-* (the stored name prefix of estol's containers) and treats a
# service named pg as the database and every other service as "other". Do not run it on a daemon that has other leases.
# Needs perl (for the clock), python3 and docker.
set -u
. "$(dirname "$0")/daemon.sh"  # AB, and one daemon for estol and plain docker
PROFILE=${1:?usage: lease_bench.sh PROFILE_FILE [REPO_DIR] [SERIAL_N] [PARALLEL_N]}; REPO=${2:-.}; SN=${3:-5}; PN=${4:-8}
PROFILE=$(cd "$(dirname "$PROFILE")" && pwd)/$(basename "$PROFILE")
cd "$REPO" || exit 2
tmp=$(mktemp -d) || exit 2; trap 'rm -rf "$tmp"' EXIT
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }  # not python: its start-up time would sit inside every interval
med() { sort -n | awk '{a[NR]=$1} END {m = (NR % 2) ? a[(NR+1)/2] : (a[NR/2] + a[NR/2+1]) / 2; printf "n=%d min=%.2f median=%.2f max=%.2f", NR, a[1], m, a[NR]}'; }
echo "# $(date -u +%FT%TZ) profile=$PROFILE serial=$SN parallel=$PN"
"$AB" golden --profile "$PROFILE" 2>/dev/null | tail -1
echo "--- serial: up (json) then down, seconds to ready"
for i in $(seq 1 "$SN"); do
  t0=$(now); id=$("$AB" up --profile "$PROFILE" --json 2>/dev/null | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])'); t1=$(now)
  python3 -c "print(round($t1-$t0,2))" >> $tmp/serial; "$AB" down "$id" >/dev/null
done
echo "  up: $(med < $tmp/serial) s"; rm -f $tmp/serial
echo "--- parallel: $PN at once"
T0=$(now); for i in $(seq 1 "$PN"); do ( s=$(now); "$AB" up --profile "$PROFILE" --json >$tmp/p$i 2>/dev/null; e=$(now); python3 -c "print(round($e-$s,2))" >> $tmp/par ) & done; wait; T1=$(now)
echo "  per-lease: $(med < $tmp/par) s; all $PN ready after $(python3 -c "print(round($T1-$T0,2))") s"
echo "  leases up: $("$AB" ls --profile "$PROFILE" | tail -1)"
echo "--- memory of those leases (docker stats, MiB)"
docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' | grep '^agentbed-' | awk '{v=$2; if (v ~ /GiB/) {sub(/GiB/,"",v); v*=1024} else sub(/MiB/,"",v); if ($1 ~ /-pg$/) {pg+=v; npg++} else {rd+=v; nrd++}} END {printf "  pg: %d containers, %.0f MiB total (%.0f each); other services: %d containers, %.0f MiB total\n", npg, pg, pg/(npg?npg:1), nrd, rd}'
for f in $tmp/p*; do id=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["id"])' "$f" 2>/dev/null) && "$AB" down "$id" >/dev/null; done
rm -f $tmp/*; echo "  after cleanup: $("$AB" ls --profile "$PROFILE" | tail -1)"
