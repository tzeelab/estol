#!/usr/bin/env bash
# How often examples/race shows its race: TRIES tries with a new lease each, 1 at a time and PAR at once,
# with the lock missing (redeem.sql) and with it (redeem_fixed.sql). Prints wall time and the count per exit code:
# 1 = both customers got the coupon, 0 = one did, anything else = the try itself failed.
# Usage: bench/race.sh   (TRIES=40 PAR=8 ROUNDS=3)
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
. "$HERE/daemon.sh"   # sets AB, the estol binary (default ./estol), and the docker daemon
cd "$HERE/../examples/race"
now() { python3 -c 'import time; print(time.time())'; }
"$AB" golden >/dev/null 2>&1
for round in $(seq "${ROUNDS:-3}"); do
  for sql in redeem.sql redeem_fixed.sql; do
    for par in 1 "${PAR:-8}"; do
      t=$(now)
      codes=$(seq "${TRIES:-40}" | REDEEM=$sql xargs -P "$par" -I{} sh -c '"$AB" run --wait 2m -- ./try.sh >/dev/null 2>&1; echo $?' | sort | uniq -c | awk '{printf "exit %s: %s  ", $2, $1}')
      python3 -c 'import sys; print("round %s  %-17s %2s at once  %5.1f s  %s" % (sys.argv[1], sys.argv[2], sys.argv[3], float(sys.argv[5])-float(sys.argv[4]), sys.argv[6]))' "$round" "$sql" "$par" "$t" "$(now)" "$codes"
    done
  done
done
