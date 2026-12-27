# Posting stuck

**What this means.** Echo's ledger moved money over an hour ago and the core has not
booked it, or has not said whether it did. The customer sees the right balance; the
core's books are short.

**How to confirm.** The alert's `status` says which case it is. In `echo_wallet`:

```sql
SELECT status, reference_number, operation_type, account_id, created_at,
       attempts, next_attempt_at, last_error, reverses_reference
FROM postings WHERE status IN ('pending', 'unknown', 'blocked')
ORDER BY created_at LIMIT 20;
```

**What to do.**
- **`blocked`**: the account has no core account number. Nothing else will report
  this: reconciliation does not open a break for a posting that was never sent. Get
  the number from the core's team, then `POST /v1/accounts/{id}/mapping` with
  `core_account_ref`. The posting is sent at its `next_attempt_at`, up to an hour later.
  Many at once means onboarding is not mapping new accounts: fix that first. If the
  account is the suspense account, it was never mapped when the environment was set
  up.
- **`pending`**: the core cannot be reached, or `last_error` says why it could not take
  it. Many at once is the core or the connection: call the core's team. They are sent
  by themselves when it is back, each within an hour. If `last_error` says it is
  waiting for the core to answer the reversed posting, look at that one instead, named
  in `reverses_reference`.
- **`unknown`**: the core was sent it and did not say what it did. Echo keeps asking.
  Give the core's team the reference. After the business date ends, reconciliation
  opens an `unknown-stale` break for it.

If none of them has a recent `updated_at`, the wallet's worker is not running: check
the wallet.

**What not to do.** Do not set a posting's status in the database, and do not book an
`unknown` one by hand at the core: it may be there already. Do not map an account to a
number nobody at the core has confirmed; the money would be booked to someone else.

**How to know it is fixed.** The query returns nothing old, and a reconciliation of the
posting's `value_date` opens no break.

**Escalate** to the ledger owner if any is older than a business day.

**Exercised** 2026-12-27 on the local test stack for `blocked` only: a wallet was funded
before it was mapped, then mapped. `pending` and `unknown` were not.
