#!/usr/bin/env bash
# One user journey against the running stack: register, sign in, open a
# wallet, an operator funds it, transfer to another user, read it back, send to
# another bank through every answer the switch can give, receive from one,
# reconcile, sign out. Each step asserts its outcome; the script exits non-zero on the first
# surprise. Run after `make up && make seed-operator`.
set -euo pipefail

API=${API:-http://localhost:8080/v1}
PASSWORD=${PASSWORD:-correct horse battery staple}
RUN=$(date +%s%N)
ALICE="e2e-${RUN}-a@example.test"
BOB="e2e-${RUN}-b@example.test"

fail() { echo "FAIL  $1" >&2; exit 1; }
ok()   { echo "PASS  $1"; }
json() { python3 -c "import sys,json;print(json.load(sys.stdin)$1)"; }

curl -sf "$API/auth/.well-known/jwks.json" >/dev/null || fail "the stack is not up (make up)"

# 1. Register and sign in.
curl -sf -X POST "$API/auth/register" -H 'Content-Type: application/json' \
  -d "{\"email\":\"$ALICE\",\"password\":\"$PASSWORD\"}" >/dev/null || fail "register"
ALICE_TOKEN=$(curl -sf -X POST "$API/auth/login" -H 'Content-Type: application/json' \
  -d "{\"email\":\"$ALICE\",\"password\":\"$PASSWORD\"}" | json '["access_token"]')
ok "register and sign in"

# 2. Open wallets.
ALICE_WALLET=$(curl -sf -X POST "$API/wallets" -H "Authorization: Bearer $ALICE_TOKEN" \
  -H 'Content-Type: application/json' -d '{"currency":"NGN"}' | json '["id"]')
curl -sf -X POST "$API/auth/register" -H 'Content-Type: application/json' \
  -d "{\"email\":\"$BOB\",\"password\":\"$PASSWORD\"}" >/dev/null
BOB_TOKEN=$(curl -sf -X POST "$API/auth/login" -H 'Content-Type: application/json' \
  -d "{\"email\":\"$BOB\",\"password\":\"$PASSWORD\"}" | json '["access_token"]')
BOB_WALLET=$(curl -sf -X POST "$API/wallets" -H "Authorization: Bearer $BOB_TOKEN" \
  -H 'Content-Type: application/json' -d '{"currency":"NGN"}' | json '["id"]')
ok "opened two wallets"

# 3. A customer cannot fund; an operator can.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$API/wallets/$ALICE_WALLET/fund" \
  -H "Authorization: Bearer $ALICE_TOKEN" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: e2e-$RUN-1" -d '{"amount_minor":5000,"currency":"NGN"}')
[ "$STATUS" = "403" ] || fail "a customer was allowed to fund a wallet ($STATUS)"
OP_TOKEN=$(curl -sf -X POST "$API/auth/login" -H 'Content-Type: application/json' \
  -d "{\"email\":\"${OPERATOR_EMAIL:-ops@echo.local}\",\"password\":\"${OPERATOR_PASSWORD:-operator password one}\"}" | json '["access_token"]')
curl -sf -X POST "$API/wallets/$ALICE_WALLET/fund" -H "Authorization: Bearer $OP_TOKEN" \
  -H 'Content-Type: application/json' -H "Idempotency-Key: e2e-$RUN-2" \
  -d '{"amount_minor":5000,"currency":"NGN"}' >/dev/null || fail "operator funding"
ok "funding is operator-only"

# 4. Transfer, then read both sides back.
curl -sf -X POST "$API/transfers/internal" -H "Authorization: Bearer $ALICE_TOKEN" \
  -H 'Content-Type: application/json' -H "Idempotency-Key: e2e-$RUN-3" \
  -d "{\"from_account\":\"$ALICE_WALLET\",\"to_account\":\"$BOB_WALLET\",\"amount_minor\":1250,\"currency\":\"NGN\"}" >/dev/null \
  || fail "internal transfer"
A=$(curl -sf "$API/wallets/$ALICE_WALLET" -H "Authorization: Bearer $ALICE_TOKEN" | json '["ledger_balance"]')
B=$(curl -sf "$API/wallets/$BOB_WALLET" -H "Authorization: Bearer $BOB_TOKEN" | json '["ledger_balance"]')
[ "$A" = "3750" ] || fail "alice balance $A, want 3750"
[ "$B" = "1250" ] || fail "bob balance $B, want 1250"
ok "transfer moved 1250 and both balances agree"

# 5. One user cannot read the other's wallet.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' "$API/wallets/$BOB_WALLET" -H "Authorization: Bearer $ALICE_TOKEN")
[ "$STATUS" = "403" ] || fail "cross-user read answered $STATUS"
ok "cross-user read is refused"

# 6. Transfers to another bank. The simulated switch picks the outcome from the
# last four digits of the account number.
OP2_TOKEN=$(curl -sf -X POST "$API/auth/login" -H 'Content-Type: application/json' \
  -d "{\"email\":\"${SECOND_OPERATOR_EMAIL:-ops2@echo.local}\",\"password\":\"${OPERATOR_PASSWORD:-operator password one}\"}" | json '["access_token"]') \
  || fail "second operator sign in (make seed-operator)"

request() { # request <want status> <token> <method> <path> [body]: prints the body
  local out status
  out=$(curl -s -w '\n%{http_code}' -X "$3" "$API$4" -H "Authorization: Bearer $2" \
    -H 'Content-Type: application/json' -H "Idempotency-Key: e2e-$RUN-$RANDOM-$RANDOM" ${5:+-d "$5"})
  status=${out##*$'\n'}
  [ "$status" = "$1" ] || fail "$3 $4 answered $status, want $1: ${out%$'\n'*}"
  echo "${out%$'\n'*}"
}
send() { # send <account> <amount>: prints the transfer's id
  request 202 "$ALICE_TOKEN" POST /transfers \
    "{\"from_account\":\"$ALICE_WALLET\",\"destination\":\"$1\",\"amount_minor\":$2,\"currency\":\"NGN\"}" | json '["id"]'
}
reaches() { # reaches <id> <status>
  local got=
  for _ in $(seq 60); do
    got=$(request 200 "$ALICE_TOKEN" GET "/transfers/$1" | json '["status"]')
    [ "$got" = "$2" ] && return
    sleep 0.5
  done
  fail "transfer $1 is $got, want $2"
}
alice_has() { # alice_has <ledger> <available>
  local got
  got=$(request 200 "$ALICE_TOKEN" GET "/wallets/$ALICE_WALLET" \
    | python3 -c 'import sys,json;w=json.load(sys.stdin);print(w["ledger_balance"],w["available_balance"])')
  [ "$got" = "$1 $2" ] || fail "alice has $got, want $1 $2"
}

core_day() { # reconcile today with the core: prints unexplained and matched
  request 201 "$OP_TOKEN" POST /recon/runs '{"kind":"core-daily","currency":"NGN"}' \
    | python3 -c 'import sys,json;r=json.load(sys.stdin);print(r["unexplained"],r["matched"])'
}

BEFORE=$(core_day)
request 200 "$OP_TOKEN" POST "/accounts/$ALICE_WALLET/mapping" \
  "{\"core_account_ref\":\"e2e-$RUN\",\"core_product\":\"savings\"}" >/dev/null
ID=$(send 0123456789 500); reaches "$ID" completed; alice_has 3250 3250
ok "a transfer to another bank is debited once it is paid"
ID=$(send 0123450000 100); reaches "$ID" failed; alice_has 3250 3250
ID=$(send 0123450051 100); reaches "$ID" failed; alice_has 3250 3250
ok "an unknown account and a refusal cost nothing"
ID=$(send 0123450099 200); reaches "$ID" completed; alice_has 3050 3050
ok "a lost answer is resolved by asking the switch"

# 7. A transfer the switch can never explain takes two operators.
STUCK=$(send 0123450098 300); reaches "$STUCK" resolving; alice_has 3050 2750
SETTLE=/commands/transfer/settle-unknown
says() { echo "{\"transfer_id\":\"$STUCK\",\"outcome\":\"$1\",\"reason\":\"e2e\",\"evidence\":\"bank report $RUN\"}"; }
request 403 "$ALICE_TOKEN" POST $SETTLE "$(says applied)" >/dev/null
request 409 "$OP_TOKEN" POST $SETTLE "$(says refused)" >/dev/null # the day has not ended
PROPOSAL=$(request 201 "$OP_TOKEN" POST $SETTLE "$(says applied)" | json '["id"]')
request 403 "$OP_TOKEN" POST "$SETTLE/$PROPOSAL/approve" '{"reason":"e2e"}' >/dev/null
alice_has 3050 2750
request 200 "$OP2_TOKEN" GET "$SETTLE/$PROPOSAL" >/dev/null
GOT=$(request 200 "$OP2_TOKEN" POST "$SETTLE/$PROPOSAL/approve" '{"reason":"e2e"}' | json '["status"]')
[ "$GOT" = approved ] || fail "the proposal is $GOT, want approved"
reaches "$STUCK" completed; alice_has 2750 2750
ok "two operators settle a transfer the switch cannot explain"

# 8. Money arrives from another bank, and the switch delivers it twice.
for _ in 1 2; do
  curl -sf -o /dev/null -X POST "${RAIL:-http://localhost:8183}/rail/inbound" \
    -H "Authorization: ${RAIL_INBOUND_TOKEN:-local-dev-rail-token}" -H 'Content-Type: application/json' \
    -d "{\"session_id\":\"nip-$(date -u +%Y%m%d)\",\"instruction_id\":\"e2e-$RUN\",\"account_id\":\"$ALICE_WALLET\",\"amount_minor\":400,\"currency\":\"NGN\",\"sender_account\":\"9876543210\",\"reference\":\"e2e\"}" \
    || fail "inbound payment"
done
alice_has 3150 3150
ok "a payment delivered twice is credited once"

# 9. The books agree with the switch and with the core.
request 201 "$OP_TOKEN" POST /settlement/cycles '{"currency":"NGN"}' >/dev/null
GOT=$(request 201 "$OP_TOKEN" POST /recon/runs '{"kind":"rail-daily","currency":"NGN"}' | json '["unexplained"]')
[ "$GOT" = 0 ] || fail "the ledger and the switch disagree about today"
sleep 5 # the core posting worker's turn
AFTER=$(core_day)
[ "$AFTER" = "0 $((${BEFORE#* } + 4))" ] \
  || fail "the core: unexplained and matched went from $BEFORE to $AFTER, want 0 and 4 more"
ok "the ledger agrees with the switch and the core"

# 10. Sign out, and the token stops working.
curl -sf -o /dev/null -X POST "$API/auth/logout" -H "Authorization: Bearer $ALICE_TOKEN"
STATUS=$(curl -s -o /dev/null -w '%{http_code}' "$API/wallets/$ALICE_WALLET" -H "Authorization: Bearer $ALICE_TOKEN")
[ "$STATUS" = "401" ] || fail "a signed-out token still works ($STATUS)"
ok "sign-out revokes the session immediately"

echo "journey complete"
