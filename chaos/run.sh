#!/usr/bin/env bash
# A game day in a script. Each scenario has a pass condition written before it
# runs: a chaos run that "seemed fine" is not evidence.
#
#   scenario 1: kill -9 the transfer service (saga worker and outbox relay)
#     pass: the load's per-user balances match what it moved, and no saga is
#           left non-terminal after recovery
#   scenario 2: stop NATS for a few seconds under load
#     pass: the API keeps answering, the outbox catches up, and no event is
#           lost (every transfer still completes or fails exactly once)
#   invariant, always: every currency sums to zero across all entries
set -uo pipefail
cd "$(dirname "$0")/.."

API=${API:-http://localhost:8080/v1}
DURATION=${DURATION:-45s}
RPS=${RPS:-15}
COMPOSE="docker compose -f deploy/compose/docker-compose.yml"
RESULTS=${RESULTS:-/tmp/echo-chaos-load.json}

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

psql_count() { # psql_count <database> <sql>
  $COMPOSE exec -T postgres psql -U echo -d "$1" -tAc "$2" 2>/dev/null | tr -d '[:space:]'
}

if ! curl -sf "$API/auth/.well-known/jwks.json" >/dev/null; then
  echo "the stack is not up: run make up and make seed-operator first" >&2
  exit 1
fi

echo "load: $DURATION at $RPS/s"
go run ./cmd/loadgen -duration "$DURATION" -rps "$RPS" -users "${USERS:-40}" -out "$RESULTS" &
LOAD=$!
sleep 6

echo "scenario 1: kill -9 the transfer service"
kill -9 "$(cat .run/transfer.pid 2>/dev/null)" 2>/dev/null || true
sleep 6
make up >/dev/null 2>&1 || true
sleep 5

echo "scenario 2: stop NATS for 6 seconds"
$COMPOSE stop nats >/dev/null 2>&1
sleep 6
$COMPOSE start nats >/dev/null 2>&1
sleep 8

wait "$LOAD"
LOAD_RC=$?

echo
echo "checks"
check "the load balanced the books" test "$LOAD_RC" -eq 0
check "no saga stuck in a non-terminal state" test "$(psql_count echo_transfer \
  "SELECT count(*) FROM transfer_sagas WHERE state NOT IN ('completed','failed') AND updated_at < now() - interval '90 seconds'")" -eq 0
check "every currency sums to zero" test "$(psql_count echo_wallet \
  "SELECT count(*) FROM (SELECT currency, sum(delta_minor) AS s FROM entries GROUP BY currency) t WHERE s <> 0")" -eq 0
check "no capture without a hold" test "$(psql_count echo_wallet \
  "SELECT count(*) FROM holds WHERE status = 'captured' AND transaction_id IS NULL")" -eq 0
check "the outbox drained after NATS returned" test "$(psql_count echo_transfer \
  "SELECT count(*) FROM outbox WHERE published_at IS NULL AND created_at < now() - interval '60 seconds'")" -eq 0

echo
echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
