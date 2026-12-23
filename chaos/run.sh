#!/usr/bin/env bash
# A game day in a script. Each scenario has a pass condition written before it
# runs: a chaos run that "seemed fine" is not evidence.
#
#   scenario 1: kill -9 the transfer service (saga worker and outbox relay),
#   until it dies with a transfer on its way to the switch
#     pass: the load's per-user balances match what it moved, and every transfer
#           ends. The one exception is an instruction recorded but never sent
#           when the service died: the switch cannot explain it, so it must wait
#           in resolving with its hold in place
#   scenario 2: stop NATS for a few seconds under load
#     pass: the API keeps answering, the outbox catches up, and no event is
#           lost (every transfer still completes or fails exactly once)
#   invariant, always: every currency sums to zero across all entries, and the
#   ledger moved exactly what the switch settled
set -uo pipefail
cd "$(dirname "$0")/.."

API=${API:-http://localhost:8080/v1}
DURATION=${DURATION:-60s}
RPS=${RPS:-15}
export STACK=${STACK:-echo}
export COMPOSE_PROJECT_NAME=$STACK
RUN_DIR=.run
[ "$STACK" = echo ] || RUN_DIR=.run/$STACK
# Compose will not read the file without this key; Postgres and NATS never use it.
export WEBHOOK_SECRET_KEY=${WEBHOOK_SECRET_KEY:-not-a-key-infra-only}
COMPOSE="docker compose -f deploy/compose/docker-compose.yml"
RESULTS=${RESULTS:-$RUN_DIR/chaos-load.json}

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
must() { # must <what> <command...>: a fault that did not happen proves nothing
  local what=$1
  shift
  "$@" >/dev/null 2>&1 || { echo "could not $what" >&2; exit 1; }
}

psql_count() { # psql_count <database> <sql>
  $COMPOSE exec -T postgres psql -U echo -d "$1" -tAc "$2" | tr -d '[:space:]'
}
becomes_zero() { # becomes_zero <database> <sql>: within a minute
  local n=
  for _ in $(seq 30); do
    n=$(psql_count "$1" "$2")
    [ "$n" = 0 ] && return 0
    sleep 2
  done
  return 1
}

if ! curl -sf "$API/auth/.well-known/jwks.json" >/dev/null; then
  echo "the stack is not up: run make up and make seed-operator first" >&2
  exit 1
fi

echo "load: $DURATION at $RPS/s"
go run ./cmd/loadgen -duration "$DURATION" -rps "$RPS" -users "${USERS:-40}" -allow-resolving -out "$RESULTS" &
LOAD=$!
# Onboarding comes first; wait for bank transfers to be moving.
STARTED=$(psql_count echo_transfer "SELECT count(*) FROM transfer_sagas")
for _ in $(seq 60); do
  [ "$(psql_count echo_transfer "SELECT count(*) FROM transfer_sagas")" -gt $((STARTED + 10)) ] && break
  sleep 1
done

asked=0 # a kill left a transfer sent, or about to be, with no answer recorded
for try in 1 2 3 4 5 6; do
  echo "scenario 1: kill -9 the transfer service ($try)"
  must "kill the transfer service" kill -9 "$(cat "$RUN_DIR/transfer.pid")"
  asked=$(psql_count echo_transfer "SELECT count(*) FROM transfer_sagas s
    JOIN rail_instructions i ON i.instruction_id = s.id AND i.direction = 'outbound'
    WHERE s.state = 'sending' AND i.status = 'unknown'")
  must "restart the transfer service" make up
  [ "$asked" -gt 0 ] && break
  sleep 2
done

echo "scenario 2: stop NATS for 6 seconds"
must "stop NATS" $COMPOSE stop nats
sleep 6
must "start NATS" $COMPOSE start nats

wait "$LOAD"
LOAD_RC=$?

# What the switch has no record of receiving, it can never explain.
heard=$(awk '{printf "%s\047%s\047", sep, $2; sep=","}' "$RUN_DIR/switch")
NEVER_SENT="state = 'resolving' AND id NOT IN (${heard:-''})"
waiting=$(psql_count echo_transfer "SELECT count(*) FROM transfer_sagas WHERE $NEVER_SENT")

echo
echo "checks ($waiting transfers were never sent and wait for an operator)"
check "a kill landed while a transfer was being sent" test "$asked" -gt 0
check "the load balanced the books" test "$LOAD_RC" -eq 0
check "every transfer the switch heard of ended" becomes_zero echo_transfer \
  "SELECT count(*) FROM transfer_sagas WHERE state NOT IN ('completed','failed') AND NOT ($NEVER_SENT)"
check "only waiting transfers still hold money" test "$(psql_count echo_wallet \
  "SELECT count(*) FROM holds WHERE status = 'open' AND kind <> 'review'")" = "$waiting"
check "every currency sums to zero" test "$(psql_count echo_wallet \
  "SELECT count(*) FROM (SELECT currency, sum(delta_minor) AS s FROM entries GROUP BY currency) t WHERE s <> 0")" = 0
check "no capture without a transaction" test "$(psql_count echo_wallet \
  "SELECT count(*) FROM holds WHERE status = 'captured' AND transaction_id IS NULL")" = 0
check "the outbox drained after NATS returned" becomes_zero echo_transfer \
  "SELECT count(*) FROM outbox WHERE published_at IS NULL"

echo
echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
