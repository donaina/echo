#!/usr/bin/env bash
# One user journey against the running stack: register, sign in, open a
# wallet, an operator funds it, transfer to another user, read it back, sign
# out. Each step asserts its outcome; the script exits non-zero on the first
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

# 6. Sign out, and the token stops working.
curl -sf -o /dev/null -X POST "$API/auth/logout" -H "Authorization: Bearer $ALICE_TOKEN"
STATUS=$(curl -s -o /dev/null -w '%{http_code}' "$API/wallets/$ALICE_WALLET" -H "Authorization: Bearer $ALICE_TOKEN")
[ "$STATUS" = "401" ] || fail "a signed-out token still works ($STATUS)"
ok "sign-out revokes the session immediately"

echo "journey complete"
