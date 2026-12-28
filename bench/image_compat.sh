#!/usr/bin/env bash
# Does a SQL image work with estol? For each KIND:IMAGE given (kind postgres or mysql), with a small schema and fixture (bench/schema_gen.py: 5 tables of 1000 rows):
#   golden (estol golden), up (the three counts read back by docker exec), reset (a row is deleted first, then reset must bring it back), pool fill + a claim (read back again).
# Usage: image_compat.sh KIND:IMAGE [KIND:IMAGE ...]      e.g.  image_compat.sh postgres:postgres:18-alpine mysql:mysql:8.0 mysql:mysql:9 mysql:mariadb:10.11 mysql:mariadb:11
# env:   AB (estol binary, default ./estol), the daemon as in daemon.sh, PULL=1 to pull an image that the daemon does not have (default: skip it and say so).
# Prints, for every image, what it declares (VOLUME, PGDATA, entrypoint), which client and server commands it has, and one RESULT line. A failure is reported with the first
# lines of its error (the lines that start with estol:) and the script goes on; nothing is fixed here and no image gets a special case. Exit 0 only when every image passed all four steps.
# It removes its own containers and golden images (profiles image-compat-1, -2, ...), and leaves the images alone. One run at a time per daemon.
set -u
export LC_ALL=C; umask 077
HERE=$(cd "$(dirname "$0")" && pwd)
[ $# -gt 0 ] || { echo "usage: image_compat.sh KIND:IMAGE [KIND:IMAGE ...]" >&2; exit 2; }
. "$HERE/daemon.sh"
tmp=$(mktemp -d) || exit 2; trap 'rm -rf "$tmp"' EXIT
FAIL=0; n=0
for spec in "$@"; do
  kind=${spec%%:*}; img=${spec#*:}; n=$((n+1)); prof=image-compat-$n
  case $kind in postgres) sql=pg;; mysql) sql=mysql;; *) echo "$spec: the kind must be postgres or mysql" >&2; FAIL=1; continue;; esac
  echo; echo "=== $img (kind $kind)"
  if ! docker image inspect "$img" >/dev/null 2>&1; then
    if [ "${PULL:-0}" = 1 ]; then docker pull -q "$img" >/dev/null 2>&1 || { echo "RESULT $img: pull failed"; FAIL=1; continue; }
    else echo "RESULT $img: not in the daemon (PULL=1 pulls it)"; FAIL=1; continue; fi
  fi
  docker image inspect "$img" --format '{{json .Config}}' | python3 -I -c 'import json,sys; c=json.load(sys.stdin); print("declares: volumes", sorted((c.get("Volumes") or {}).keys()), "| env", [e for e in c.get("Env") or [] if e.split("=")[0] in ("PGDATA","PG_MAJOR","MYSQL_MAJOR","MARIADB_VERSION")], "| user", repr(c.get("User","")), "| entrypoint", c.get("Entrypoint"), "| cmd", c.get("Cmd"))'
  have=$(docker run --rm --pull never --entrypoint sh "$img" -c 'for b in mysql mysqld mariadb mariadbd psql postgres initdb pg_isready du; do p=$(command -v $b) && printf "%s " $b; done' 2>&1)
  echo "commands in the image: $have"
  case " $have " in *" mysql "*) cl=mysql;; *) cl=mariadb;; esac
  repo=$tmp/$n; mkdir -p "$repo/fx" "$tmp/st-$n"; git -C "$repo" init -q
  python3 -I "$HERE/schema_gen.py" $sql "$repo/fx" 5 1000 || { echo "RESULT $img: no fixtures"; FAIL=1; continue; }
  printf '{"name":"%s","services":{"db":{"kind":"%s","image":"%s","database":"app","init_sql_files":["fx/schema.sql","fx/fixture.sql"]}},"key_paths":["fx"],"env":{"DATABASE_URL":"{db_dsn}"}}\n' "$prof" "$kind" "$img" > "$repo/.estol.json"
  E() { (cd "$repo" && ESTOL_STATE="$tmp/st-$n" "$AB" "$@"); }
  read_back() {  # container: tables in the schema, rows of t0 and of t4
    if [ $sql = pg ]; then docker exec "$1" psql -U admin -d app -Atq -c "select (select count(*) from information_schema.tables where table_schema='public') || ' ' || (select count(*) from t0) || ' ' || (select count(*) from t4)" 2>&1 | tail -1
    else docker exec -e MYSQL_PWD=root "$1" $cl -uroot app -Nse "select concat((select count(*) from information_schema.tables where table_schema='app'),' ',(select count(*) from t0),' ',(select count(*) from t4))" 2>&1 | tail -1; fi
  }
  del() {  # rows of t4, the last table: nothing refers to it, so the delete is not stopped by a foreign key
    if [ $sql = pg ]; then docker exec "$1" psql -U admin -d app -Atq -c "delete from t4 where id < 100" >/dev/null 2>&1; else docker exec -e MYSQL_PWD=root "$1" $cl -uroot app -e "delete from t4 where id < 100" >/dev/null 2>&1; fi; }
  want="5 1000 1000"; res=; ok=1
  t0=$(perl -MTime::HiRes=time -e 'print time')
  if E golden >"$tmp/g.out" 2>"$tmp/g.log"; then res="golden=ok($(perl -MTime::HiRes=time -e "printf '%.1f', time - $t0")s)"; else res="golden=FAIL"; ok=0; echo "golden failed: $(grep -m2 "estol:" "$tmp/g.log" | tr '\n' ' ' | cut -c1-500)"; fi
  if [ $ok = 1 ]; then
    id=$(E up --json 2>"$tmp/up.err" | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["id"])' 2>/dev/null)
    if [ -z "$id" ]; then res="$res up=FAIL"; ok=0; echo "up failed: $(grep -m2 "estol:" "$tmp/up.err" | tr '\n' ' ' | cut -c1-400)"
    else
      got=$(read_back agentbed-$id-db); [ "$got" = "$want" ] && res="$res up=ok" || { res="$res up=WRONG($got)"; ok=0; }
      del agentbed-$id-db; gone=$(read_back agentbed-$id-db)
      if [ "$gone" = "$want" ]; then res="$res reset=NOTHING_DELETED"; ok=0
      elif E reset "$id" >/dev/null 2>"$tmp/r.err"; then got=$(read_back agentbed-$id-db); [ "$got" = "$want" ] && res="$res reset=ok(was '$gone')" || { res="$res reset=WRONG($got)"; ok=0; }
      else res="$res reset=FAIL"; ok=0; echo "reset failed: $(grep -m2 "estol:" "$tmp/r.err" | tr '\n' ' ' | cut -c1-300)"; fi
      E down "$id" >/dev/null 2>&1
      if E pool fill >"$tmp/f.out" 2>"$tmp/f.err"; then
        sleep 8; id=$(E up --json 2>/dev/null | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["id"])' 2>/dev/null)
        got=$(read_back agentbed-$id-db)
        case " $(tail -1 "$tmp/f.out") " in *" $id "*) warm=1;; *) warm=0;; esac   # the id of the claim must be one the fill made
        if [ "$got" != "$want" ]; then res="$res claim=WRONG($got)"; ok=0; elif [ $warm = 0 ]; then res="$res claim=NOT_A_WARM_LEASE"; ok=0; else res="$res claim=ok"; fi
        [ -z "$id" ] || E down "$id" >/dev/null 2>&1
      else res="$res fill=FAIL"; ok=0; echo "pool fill failed: $(grep -m2 "estol:" "$tmp/f.err" | tr '\n' ' ' | cut -c1-300)"; fi
    fi
  fi
  [ $ok = 1 ] || FAIL=1
  echo "RESULT $img (kind $kind): $res"
  E pool drain >/dev/null 2>&1
  ids=$(docker ps -aq --filter "label=agentbed.v2.profile=$prof"); [ -z "$ids" ] || docker rm -f -v $ids >/dev/null 2>&1
  for t in $(docker images --format '{{.Repository}}:{{.Tag}}' | grep "^agentbed-golden/$prof/"); do docker rmi "$t" >/dev/null 2>&1; done
done
exit $FAIL
