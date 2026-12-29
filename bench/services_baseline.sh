#!/usr/bin/env bash
# Plain docker against estol for services that have nothing to snapshot (MongoDB, Elasticsearch): time from the start of the
# command until the service answers, one container at a time, the arms interleaved, repetition 0 is a warm-up and not reported.
# Usage: services_baseline.sh [N=5]     env: AB (estol binary, default ./estol), the daemon as in daemon.sh,
#                                       HOST_MIN_FREE (20: stop below 20% free host memory)
# (MongoDB is ready when the port accepts and stays open; see tcp_probe.)
# Since estol passes --init to the containers of a lease, a re-run differs from the raw arms by that flag (the figures in docs/services.md were measured before).
# Arms: estol  = `estol up` of a generic service (memory limit, process limit, tmpfs on every VOLUME path of the image);
#       raw    = `docker run` as a person types it: the same image, memory limit, process limit, env, command and published port,
#                the image's VOLUME paths left as anonymous disk volumes;
#       rawtmp = raw with the same tmpfs on the VOLUME paths as estol (size: memory - 192 MiB).
# The ready check is the one estol uses (MongoDB: the port answers; Elasticsearch: `curl _cluster/health` inside the
# container) and the raw arms poll it on estol's schedule (every 50 ms for 1 s, every 250 ms until 5 s, then every 500 ms),
# so what is left in the difference is the work around the container (checks, admission lock, ports, labels), not the polling.
# Needs mongo:7 and docker.elastic.co/elasticsearch/elasticsearch:8.17.0 in the daemon (nothing is pulled), perl, python3.
set -u
N=${1:-5}; HERE=$(cd "$(dirname "$0")" && pwd)
. "$HERE/daemon.sh"
HOST_MIN_FREE=${HOST_MIN_FREE:-20}
tmp=$(mktemp -d) || exit 2
RAW=bench-raw-$$
cleanup() { ids=$(docker ps -a --filter "name=^${RAW}" -q); [ -z "$ids" ] || docker rm -f -v $ids >/dev/null 2>&1; rm -rf "$tmp"; }
trap cleanup EXIT
now() { perl -MTime::HiRes=time -e 'printf "%.6f\n", time'; }
med() { sort -n | awk '{a[NR]=$1} END {m = (NR % 2) ? a[(NR+1)/2] : (a[NR/2] + a[NR/2+1]) / 2; printf "n=%d min=%.2f median=%.2f max=%.2f", NR, a[1], m, a[NR]}'; }
host_free() { memory_pressure 2>/dev/null | awk '/free percentage/ {gsub(/%/,"",$5); print $5}'; }

# service table: key image memory container-port env... (as K=V words) -- command words
MONGO_IMG=mongo:7;                                            MONGO_MEM=1g;    MONGO_PORT=27017
ES_IMG=docker.elastic.co/elasticsearch/elasticsearch:8.17.0;  ES_MEM=1536m;    ES_PORT=9200
echo '{"name":"bench-mongo","services":{"mongo":{"kind":"generic","image":"'$MONGO_IMG'","ports":{"mongo":27017},"memory":"1g","ready_timeout":90,"command":["--wiredTigerCacheSizeGB","0.25"]}}}' > $tmp/mongo.json
echo '{"name":"bench-es","services":{"es":{"kind":"generic","image":"'$ES_IMG'","ports":{"http":9200},"memory":"1536m","ready_timeout":180,"env":{"discovery.type":"single-node","xpack.security.enabled":"false","ES_JAVA_OPTS":"-Xms256m -Xmx512m"},"ready_cmd":["curl","-sf","localhost:9200/_cluster/health"]}}}' > $tmp/es.json

volumes_of() { docker image inspect -f '{{range $k,$x := .Config.Volumes}}{{$k}} {{end}}' "$1"; }  # looked up once, outside the timed part
VOLS_mongo=$(volumes_of $MONGO_IMG); VOLS_es=$(volumes_of $ES_IMG)
tmpfs_size() { local m=$1 n; case $m in *g) n=$(( ${m%g} * 1024 ));; *) n=${m%m};; esac; n=$((n-192)); [ $n -lt 128 ] && n=128; echo ${n}m; }

# The same probe as estol's tcpProbe (services.go): `docker run -p` publishes the port before the service listens, and docker's
# proxy accepts then drops the connection, so "the port accepts" is not ready. Ready is: it accepts and does not close within 200 ms.
tcp_probe() {
  perl -MIO::Socket::INET -MIO::Select -e '
    my $s = IO::Socket::INET->new(PeerAddr => "127.0.0.1:$ARGV[0]", Timeout => 1) or exit 1;
    my $sel = IO::Select->new($s);
    exit 0 unless $sel->can_read(0.2);          # quiet but open: it waits for the client to speak first
    my $n = sysread($s, my $b, 1); exit(defined $n && $n > 0 ? 0 : 1)' "$1"
}

# raw_up SERVICE MODE NAME: docker run, then poll until ready. Echoes nothing; returns 1 on timeout.
raw_up() {
  local svc=$1 mode=$2 name=$3 img mem port t0; local -a extra=() cmd=() vols=()
  case $svc in
    mongo) img=$MONGO_IMG; mem=$MONGO_MEM; port=$MONGO_PORT; cmd=(--wiredTigerCacheSizeGB 0.25) ;;
    es)    img=$ES_IMG;    mem=$ES_MEM;    port=$ES_PORT
           extra=(-e discovery.type=single-node -e xpack.security.enabled=false -e "ES_JAVA_OPTS=-Xms256m -Xmx512m") ;;
  esac
  if [ "$mode" = rawtmp ]; then
    local vv; case $svc in mongo) vv=$VOLS_mongo;; es) vv=$VOLS_es;; esac
    for v in $vv; do vols+=(--tmpfs "$v:rw,size=$(tmpfs_size $mem)"); done
  fi
  docker run -d --pull never --name "$name" --memory "$mem" --pids-limit 512 -p "127.0.0.1::$port" ${vols[@]+"${vols[@]}"} ${extra[@]+"${extra[@]}"} "$img" ${cmd[@]+"${cmd[@]}"} >/dev/null || return 1
  local hp; t0=$(now)
  hp=$(docker port "$name" "$port/tcp" | head -1 | sed 's/.*://')
  while :; do
    case $svc in
      mongo) tcp_probe "$hp" && return 0 ;;
      es)    docker exec "$name" curl -sf localhost:9200/_cluster/health >/dev/null 2>&1 && return 0 ;;
    esac
    local el; el=$(perl -MTime::HiRes=time -e "printf '%.2f', time-$t0")
    if   awk "BEGIN{exit !($el < 1)}"; then sleep 0.05
    elif awk "BEGIN{exit !($el < 5)}"; then sleep 0.25
    elif awk "BEGIN{exit !($el > 180)}"; then return 1
    else sleep 0.5; fi
  done
}

echo "# $(date -u +%FT%TZ) serial n=$N (+1 warm-up), interleaved arms; daemon ${ESTOL_DOCKER_HOST:-current context}; $($AB doctor 2>/dev/null | head -1)"
echo "# $(docker version -f 'docker {{.Server.Version}}' 2>/dev/null); estol $($AB version)"
for svc in mongo es; do
  echo "--- $svc"
  for arm in estol raw rawtmp; do : > $tmp/$svc.$arm; done
  for i in $(seq 0 "$N"); do
    hf=$(host_free); if [ -n "$hf" ] && [ "$hf" -lt "$HOST_MIN_FREE" ]; then echo "  ABORT: host free memory ${hf}% < ${HOST_MIN_FREE}%"; break 2; fi
    for arm in estol raw rawtmp; do
      if [ $arm = estol ]; then
        s=$(now); id=$("$AB" up --profile $tmp/$svc.json --json 2>$tmp/up.err | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])' 2>/dev/null); e=$(now)
        [ -n "$id" ] || { echo "  estol up FAILED: $(tail -2 $tmp/up.err)"; break 3; }
        t=$(python3 -c "print(round($e-$s,2))"); "$AB" down "$id" >/dev/null
      else
        s=$(now); raw_up $svc $arm "${RAW}-$svc-$arm" || { echo "  $arm FAILED"; break 3; }; e=$(now)
        t=$(python3 -c "print(round($e-$s,2))"); docker rm -f -v "${RAW}-$svc-$arm" >/dev/null
      fi
      [ "$i" -gt 0 ] && echo "$t" >> $tmp/$svc.$arm
    done
  done
  for arm in estol raw rawtmp; do printf '  %-7s %s s   runs: %s\n' $arm "$(med < $tmp/$svc.$arm)" "$(tr '\n' ' ' < $tmp/$svc.$arm)"; done
done
echo "--- end: $("$AB" ls | tail -1); containers left of this run: $(docker ps -a --filter "name=^${RAW}" -q | wc -l)"
