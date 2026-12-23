#!/usr/bin/env bash
# What happens to leases when the docker VM stops and starts again: dead leases are reported and reaped, a running
# `estol run` keeps its command's exit code and says its lease was lost, a new lease works afterwards, and nothing
# anonymous is left in the daemon. It stops and starts the colima VM, so use it only on a dedicated profile that holds
# nothing else (scripts/vm.sh makes one); it refuses to run when the daemon holds any container.
# Usage: restart.sh PROFILE_FILE [REPO_DIR=.]
#   PROFILE_FILE  an estol profile with a postgres or mysql service (golden image); path relative to where you run this from, or absolute
#   REPO_DIR      the directory the leases are made in (the profile's own paths are relative to the profile's directory)
#   env: AB (estol binary, default ./estol), the daemon as in daemon.sh (it must be the dedicated VM's),
#        VM (colima profile; default $ESTOL_VM, else $AGENTBED_VM, else "agentbed"), VM_DOCKER_CONFIG (a throw-away
#        DOCKER_CONFIG directory for colima, so it leaves ~/.docker alone; default: a new temporary directory)
# The container selection uses the stored label prefix agentbed.* (the old product name, kept on purpose).
# It takes about three minutes: it waits until the dead leases are older than the 2 minute age guard of `estol gc`.
# Needs perl, python3, colima.
set -u
. "$(dirname "$0")/daemon.sh"  # AB, and one daemon for estol and plain docker
PROFILE=${1:?usage: restart.sh PROFILE_FILE [REPO_DIR]}; REPO=${2:-.}
VM=${VM:-${ESTOL_VM:-${AGENTBED_VM:-agentbed}}}
PROFILE=$(cd "$(dirname "$PROFILE")" && pwd)/$(basename "$PROFILE")
cd "$REPO" || exit 2
tmp=$(mktemp -d) || exit 2; trap 'rm -rf "$tmp"' EXIT
VM_DOCKER_CONFIG=${VM_DOCKER_CONFIG:-$tmp/dockerconfig}; mkdir -p "$VM_DOCKER_CONFIG"
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }
col() { DOCKER_CONFIG=$VM_DOCKER_CONFIG colima "$@" -p "$VM"; }
since() { python3 -c "print(round($(now)-$1,1))"; }
echo "# $(date -u +%FT%TZ) restart test, colima profile $VM"
[ "$(docker ps -aq | wc -l | tr -d ' ')" = 0 ] || { echo "the daemon holds other containers; refusing"; exit 2; }
"$AB" golden --profile "$PROFILE" 2>/dev/null | tail -1
T0=$(now)
for i in 1 2 3; do "$AB" up --profile "$PROFILE" --json 2>/dev/null | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])' >> "$tmp/up_ids"; done
echo "three leases from 'up' (no owner process): $(tr '\n' ' ' < "$tmp/up_ids")"
( "$AB" run --profile "$PROFILE" -- sh -c 'sleep 160; exit 5' > "$tmp/run1.log" 2>&1; echo $? > "$tmp/run1.rc" ) &
RUN1=$!
sleep 12
echo "--- before: $("$AB" ls | tail -1); states: $(docker ps -a --filter label=agentbed.role --format '{{.State}}' | sort | uniq -c | tr '\n' ' ')"
echo "--- colima stop (the docker VM goes away under 4 leases)"
t=$(now); col stop 2>&1 | tail -1; echo "  stopped in $(since $t)s"
echo "--- while the VM is down:"
t=$(now); out=$("$AB" run --profile "$PROFILE" -- true 2>&1); rc=$?; echo "  estol run -- true: rc=$rc after $(since $t)s: $(echo "$out" | head -1 | cut -c1-150)"
t=$(now); out=$("$AB" ls 2>&1); rc=$?; echo "  estol ls: rc=$rc: $(echo "$out" | head -1 | cut -c1-150)"
echo "--- colima start"
t=$(now); col start 2>&1 | tail -1; echo "  started in $(since $t)s"
docker info --format '  daemon back: {{.MemTotal}} bytes, {{.NCPU}} cpus' 
echo "--- after the restart: $("$AB" ls | tail -1)"
"$AB" ls | head -6 | cut -c1-120
echo "  container states: $(docker ps -a --filter label=agentbed.role --format '{{.State}}' | sort | uniq -c | tr '\n' ' ')"
t=$(now); out=$("$AB" run --profile "$PROFILE" -- sh -c 'echo new lease $ESTOL_LEASE works'); rc=$?; echo "  new lease: rc=$rc after $(since $t)s: $(echo "$out" | tail -1)"
age=$(python3 -c "print(int($(now)-$T0))")
if [ "$age" -lt 135 ]; then echo "  waiting $((135-age))s so the dead leases are older than the 2 minute guard"; sleep $((135-age)); fi
echo "--- gc while run #1 is still going (its lease died with the VM): $("$AB" gc 2>&1 | tail -1)"
echo "  leases now: $("$AB" ls | tail -1)"
wait $RUN1
echo "--- run #1 (command: sleep 160; exit 5) finished: rc=$(cat "$tmp/run1.rc")"
grep -E "LOST|release|ready" "$tmp/run1.log" | cut -c1-200 | sed 's/^/  /'
echo "--- end state: leases: $("$AB" ls | tail -1); estol containers: $(docker ps -aq --filter label=agentbed.role | wc -l | tr -d ' '); all containers: $(docker ps -aq | wc -l | tr -d ' '); volumes in the daemon: $(docker volume ls -q | wc -l | tr -d ' ')"
echo "# done $(date -u +%FT%TZ)"
