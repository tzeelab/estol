#!/bin/sh
# One try: two customers redeem the last coupon at the same moment. Run it inside a lease: estol run -- ./try.sh
# Exit 1 when both got it. pgbench and psql are the ones in the lease's Postgres container, so the host needs neither.
in_db() { docker ${ESTOL_DOCKER_HOST:+--host "$ESTOL_DOCKER_HOST"} exec -i "agentbed-$ESTOL_LEASE-db" "$@"; }
in_db pgbench -n -c 2 -j 2 -t 1 -f - -U admin shop < "${REDEEM:-redeem.sql}" >/dev/null 2>&1 || exit 2
n=$(in_db psql -U admin -d shop -Atc 'SELECT count(*) FROM redemptions') || exit 2
[ "$n" = 1 ] || { echo "one coupon, $n redemptions"; exit 1; }
