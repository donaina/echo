#!/usr/bin/env bash
# The restore drill: lose the database under load, bring it back from a backup,
# and prove what came back.
#
#   GAP=0 (default): the backup follows the primary synchronously
#     pass: every table of every service is identical to the disk that was
#           lost, except for commits still waiting for the backup when it died,
#           which nobody was told of; and the load, which rides through the
#           outage, finds every balance to be what its customers were told
#   GAP=<seconds>: the backup stopped that long before the primary died
#     pass: the restored books balance, although payments are missing, and
#           comparing with the switch's own record names every missing payment
#           it settled. The services are left stopped: this is where an
#           operator takes over (deploy/runbooks/restore-from-backup.md)
#
# It destroys the database of the stack it runs on, so it refuses the local one.
set -euo pipefail
exec 3>&1
cd "$(dirname "$0")/.."

export STACK=${STACK:-echo}
[ "$STACK" != echo ] || { echo "this destroys the stack's database: run make restore-drill" >&2; exit 1; }
export COMPOSE_PROJECT_NAME=$STACK
export WEBHOOK_SECRET_KEY=${WEBHOOK_SECRET_KEY:-not-a-key-infra-only}
COMPOSE="docker compose -f deploy/compose/docker-compose.yml"
RUN_DIR=.run/$STACK
GAP=${GAP:-0}
DURATION=${DURATION:-30s}
RPS=${RPS:-15}
IMAGE=postgres:17
PG=$STACK-postgres-1
DBS="auth wallet transfer notification webhook recon feed"
DATA=/var/lib/postgresql/data

pass=0
fail=0
check() { # check <name> <command...>
  local name=$1
  shift
  if "$@" >/dev/null 2>&1; then
    echo "PASS  $name"
    pass=$((pass + 1))
  else
    echo "FAIL  $name"
    fail=$((fail + 1))
  fi
}
until_true() { # until_true <what> <command...>: within a minute
  local what=$1
  shift
  for _ in $(seq 120); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 0.5
  done
  echo "gave up waiting for $what" >&2
  exit 1
}
sql() { docker exec "$1" psql -U echo -d "$2" -tAc "$3"; } # sql <container> <database> <query>
is() { [ "$(sql "$1" "$2" "$3")" = "$4" ]; }               # is <container> <database> <query> <answer>
on_primary() { docker run --rm --network "container:$PG" -u postgres -v "${STACK}_backup:/backup" "$IMAGE" "$@"; }

# Every table of every service, as a row count and a digest of its rows.
fingerprint() { # fingerprint <container>
  local db
  for db in $DBS; do
    docker exec -i "$1" psql -U echo -d "echo_$db" -tA -v ON_ERROR_STOP=1 <<'SQL' | sed "s/^/$db /"
SELECT format('SELECT %L, count(*), md5(string_agg(t::text, '''' ORDER BY t::text)) FROM %I.%I t',
              tablename, schemaname, tablename)
FROM pg_tables WHERE schemaname NOT IN ('pg_catalog', 'information_schema') ORDER BY tablename
\gexec
SQL
  done
}

# Whether every row on the lost disk was restored, but for those written by the
# transactions listed.
same_but_for() { # same_but_for <file of transaction ids>
  local ids db table
  ids=$(awk '{printf "%s%s", sep, $1; sep=","}' "$1")
  while read -r db table; do
    sql "$STACK-lost" "echo_$db" "SELECT md5(t::text) FROM $table t
      WHERE xmin::text <> ALL (string_to_array('$ids', ','))" >"$RUN_DIR/lost.raw" || return 1
    sql "$STACK-restore" "echo_$db" "SELECT md5(t::text) FROM $table t" >"$RUN_DIR/restored.raw" || return 1
    sort "$RUN_DIR/lost.raw" >"$RUN_DIR/lost.rows"
    sort "$RUN_DIR/restored.raw" >"$RUN_DIR/restored.rows"
    if [ -n "$(comm -23 "$RUN_DIR/lost.rows" "$RUN_DIR/restored.rows")" ]; then
      echo "      $db.$table is missing rows" >&3
      return 1
    fi
  done < <(diff "$RUN_DIR/lost.txt" "$RUN_DIR/restored.txt" | sed -n 's/^< \([^|]*\)|.*/\1/p')
  # With nothing to explain a difference, there may be none.
  [ -n "$ids" ] || diff "$RUN_DIR/lost.txt" "$RUN_DIR/restored.txt"
}

LOAD=
clean() {
  if [ -n "$LOAD" ]; then kill "$LOAD" 2>/dev/null || true; wait "$LOAD" 2>/dev/null || true; LOAD=; fi
  docker rm -f "$STACK-wal" "$STACK-lost" "$STACK-restore" >/dev/null 2>&1 || true
}
trap clean EXIT
clean
copies() { docker volume rm "${STACK}_backup" "${STACK}_lost" >/dev/null 2>&1 || true; }
copies

curl -sf http://localhost:8080/v1/auth/.well-known/jwks.json >/dev/null \
  || { echo "the stack is not up: run make restore-drill" >&2; exit 1; }

# Payments the switch settled that this database does not have.
unknown_here() { # unknown_here <container>
  sql "$1" echo_transfer "SELECT instruction_id FROM rail_instructions" | sort >"$RUN_DIR/known.txt"
  awk '{print $2}' "$RUN_DIR/switch" | sort -u | comm -23 - "$RUN_DIR/known.txt"
}
touch "$RUN_DIR/switch"
unknown_here "$PG" >"$RUN_DIR/before.txt" # forgotten by an earlier drill

echo "load: $DURATION at $RPS/s"
go build -o bin/loadgen ./cmd/loadgen
./bin/loadgen -duration "$DURATION" -rps "$RPS" -allow-resolving >"$RUN_DIR/restore-load.log" 2>&1 &
LOAD=$!
until_true "the load to start" is "$PG" echo_transfer "SELECT count(*) > 5 FROM transfer_sagas" t

echo "backup: follow the log, then copy the database while it is working"
docker run --rm -v "${STACK}_backup:/backup" "$IMAGE" \
  bash -c 'mkdir -p /backup/wal && chown -R postgres:postgres /backup'
on_primary pg_receivewal -h 127.0.0.1 -U echo --slot=backup --create-slot
docker run -d --name "$STACK-wal" --network "container:$PG" -u postgres \
  -e PGAPPNAME=backup -v "${STACK}_backup:/backup" "$IMAGE" \
  pg_receivewal -h 127.0.0.1 -U echo -D /backup/wal --slot=backup --synchronous >/dev/null
on_primary pg_basebackup -h 127.0.0.1 -U echo -D /backup/base -c fast
if [ "$GAP" = 0 ]; then
  sql "$PG" echo "ALTER SYSTEM SET synchronous_standby_names = 'backup'" >/dev/null
  sql "$PG" echo "SELECT pg_reload_conf()" >/dev/null
fi
WANT=$([ "$GAP" = 0 ] && echo sync || echo async)
until_true "the backup to follow" is "$PG" echo \
  "SELECT sync_state FROM pg_stat_replication WHERE application_name = 'backup'" "$WANT"
sleep 5
if [ "$GAP" != 0 ]; then
  echo "the backup stops; the primary goes on for ${GAP}s"
  docker pause "$STACK-wal" >/dev/null
  sleep "$GAP"
fi

echo "disaster: the database and every service die at once"
docker kill "$PG" >/dev/null
for s in gateway transfer wallet auth notification webhook recon feed; do
  kill -9 "$(cat "$RUN_DIR/$s.pid")" 2>/dev/null || true
  rm -f "$RUN_DIR/$s.pid"
done
if [ "$GAP" = 0 ]; then docker stop "$STACK-wal" >/dev/null; else docker kill "$STACK-wal" >/dev/null; fi
$COMPOSE rm -f postgres >/dev/null 2>&1
# Only the drill has this: the lost disk, to hold the restore against.
docker run --rm -v "${STACK}_pgdata:/from:ro" -v "${STACK}_lost:/to" "$IMAGE" cp -a /from/. /to/

echo "restore"
SECONDS=0
# A restored server that still waits for the old backup commits nothing, so
# that setting goes before it starts.
docker run --rm -v "${STACK}_pgdata:/data" -v "${STACK}_backup:/backup:ro" "$IMAGE" bash -ec '
  /usr/lib/postgresql/17/bin/pg_verifybackup -q /backup/base
  find /data -mindepth 1 -delete
  cp -a /backup/base/. /data/
  touch /data/recovery.signal
  cat >>/data/postgresql.auto.conf <<CONF
synchronous_standby_names = '"''"'
restore_command = '"'"'cp /backup/wal/%f "%p" 2>/dev/null || cp /backup/wal/%f.partial "%p"'"'"'
CONF
  chown -R postgres:postgres /data'
docker run -d --name "$STACK-restore" -v "${STACK}_pgdata:$DATA" -v "${STACK}_backup:/backup:ro" "$IMAGE" >/dev/null
until_true "the restored database" is "$STACK-restore" echo "SELECT pg_is_in_recovery()" f
sql "$STACK-restore" echo "ALTER SYSTEM RESET synchronous_standby_names" >/dev/null
sql "$STACK-restore" echo "ALTER SYSTEM RESET restore_command" >/dev/null
RESTORED=$SECONDS
END=$(sql "$STACK-restore" echo "SELECT pg_last_wal_replay_lsn()")

docker run -d --name "$STACK-lost" -v "${STACK}_lost:$DATA" "$IMAGE" >/dev/null
until_true "the lost disk" is "$STACK-lost" echo "SELECT pg_is_in_recovery()" f
fingerprint "$STACK-lost" >"$RUN_DIR/lost.txt"
fingerprint "$STACK-restore" >"$RUN_DIR/restored.txt"
count() { sql "$1" echo_wallet "SELECT count(*) FROM transactions"; }
had=$(count "$STACK-lost")
kept=$(count "$STACK-restore")

echo
echo "restored in ${RESTORED}s: $(wc -l <"$RUN_DIR/restored.txt" | tr -d ' ') tables, $kept of $had transactions"
check "there was something to restore" test "$kept" -gt 0
check "every currency sums to zero" is "$STACK-restore" echo_wallet \
  "SELECT count(*) FROM (SELECT 1 FROM entries GROUP BY currency HAVING sum(delta_minor) <> 0) t" 0
check "no capture without a transaction" is "$STACK-restore" echo_wallet \
  "SELECT count(*) FROM holds WHERE status = 'captured' AND transaction_id IS NULL" 0

if [ "$GAP" = 0 ]; then
  # The lost disk's own log says what it committed after the restored one ends.
  # A commit waits for the backup, so there are few or none, all from the last
  # moment. An older one means the primary was not waiting.
  docker exec "$STACK-lost" pg_waldump -p "$DATA/pg_wal" -r Transaction -s "$END" \
    -t "$(sql "$STACK-lost" echo "SELECT timeline_id FROM pg_control_checkpoint()")" 2>/dev/null \
    | sed -n 's/.* tx: *\([0-9]*\),.*COMMIT \([0-9-]* [0-9:.]*\).*/\1 \2/p' >"$RUN_DIR/unconfirmed.txt" || true
  n=$(wc -l <"$RUN_DIR/unconfirmed.txt" | tr -d ' ')
  if [ "$n" != 0 ]; then
    check "commits nobody was told of are all from the last moment ($n)" is "$STACK-restore" echo \
      "SELECT '$(tail -1 "$RUN_DIR/unconfirmed.txt" | cut -d' ' -f2-)'::timestamp
            - '$(head -1 "$RUN_DIR/unconfirmed.txt" | cut -d' ' -f2-)'::timestamp < interval '1 second'" t
  fi
  check "every other row is what was lost" same_but_for "$RUN_DIR/unconfirmed.txt"
  SECONDS=$RESTORED
  docker stop "$STACK-restore" >/dev/null
  make up >"$RUN_DIR/restore-up.log" 2>&1
  echo "serving again ${SECONDS}s after the restore began"
  if wait "$LOAD"; then rc=0; else rc=$?; fi
  LOAD=
  cat "$RUN_DIR/restore-load.log"
  check "customers' balances are what they were told" test "$rc" -eq 0
else
  # What the switch settled and the restored database has never heard of.
  unknown_here "$STACK-restore" | comm -23 - "$RUN_DIR/before.txt" >"$RUN_DIR/forgotten.txt"
  # The same from the lost disk, which an operator would not have.
  sql "$STACK-lost" echo_transfer "SELECT instruction_id FROM rail_instructions WHERE status IN ('applied','rejected')" \
    | sort | comm -23 - "$RUN_DIR/known.txt" >"$RUN_DIR/truth.txt"
  check "transactions are missing" test "$kept" -lt "$had"
  check "bank payments are missing" test -s "$RUN_DIR/truth.txt"
  check "the switch's record names every one" test -z "$(comm -23 "$RUN_DIR/truth.txt" "$RUN_DIR/forgotten.txt")"
  echo "$((had - kept)) transactions forgotten; the switch names $(wc -l <"$RUN_DIR/forgotten.txt" | tr -d ' ') payments (see $RUN_DIR/forgotten.txt)"
fi

echo
echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ] || exit 1 # the copies stay, to look into
clean
copies
