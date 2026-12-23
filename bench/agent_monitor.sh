#!/usr/bin/env bash
# Every 5 s: the Postgres leases on the docker daemon (the pid of the `estol run` that owns each one and the directory
# that process works in) and the memory used inside the colima VM. Meant for watching real agents while they work.
# Stops when STOP_FILE exists, or after one hour.
# Usage: agent_monitor.sh OUT_FILE STOP_FILE
# env: AB, the daemon as in daemon.sh, VM (colima profile for the memory column; default $ESTOL_VM, else $AGENTBED_VM, else
#      "agentbed", the profile scripts/vm.sh makes). Without colima the memory column shows "?".
# Containers of a lease are found by their stored label agentbed.v2.* (the old product name, kept on purpose).
set -u
. "$(dirname "$0")/daemon.sh"
OUT=${1:?usage: agent_monitor.sh OUT_FILE STOP_FILE}; STOP=${2:?usage: agent_monitor.sh OUT_FILE STOP_FILE}
VM=${VM:-${ESTOL_VM:-${AGENTBED_VM:-agentbed}}}
echo "# $(date -u +%FT%TZ) leases (owner pid=working dir) | VM used MiB" > "$OUT"
i=0
while [ ! -e "$STOP" ] && [ $i -lt 720 ]; do
  own=""
  for p in $(docker ps --filter label=agentbed.v2.service=pg --format '{{.Label "agentbed.v2.owner"}}' 2>/dev/null); do
    d=$(lsof -a -d cwd -p "$p" -Fn 2>/dev/null | sed -n 's/^n//p')
    own="$own $p=${d:-?}"
  done
  used=$(colima ssh -p "$VM" -- free -m 2>/dev/null | awk 'NR==2{print $3}')
  echo "$(date -u +%T) n=$(echo $own | wc -w | tr -d ' ') [$own ] vm_used=${used:-?}" >> "$OUT"
  i=$((i + 1)); sleep 5
done
