# Saga stuck

**What this means.** Transfers are sitting in a non-terminal state —
`received`, `reserved`, `debited` or `compensating` — and the worker is not
moving them. Money may be held or debited; nothing is lost.

**How to confirm.** `echo_transfer_sagas_by_state` shows a flat, non-zero
series and the dashboard's oldest-saga age climbs. `last_error` on the rows
says why the last step failed.

**What to do.**
1. Check the transfer service is running and ready.
2. Check the wallet: a stuck `reserved` is usually the wallet refusing the
   hold (`insufficient_funds` is normal and moves on; `dependency_unavailable`
   is not).
3. A stuck `debited` is the destination. If it answers unknown, those sagas
   belong in `resolving`, and that is correct — do not force them.
4. Restarting the worker is safe: claims are leases, and every step is
   idempotent.

**What not to do.** Do not compensate a saga whose remote outcome is unknown.
Query it; never reverse on a guess (Article VII).

**How to know it is fixed.** The state gauge drains to `completed`/`failed`.

**Escalate** to the transfer owner if any saga is older than an hour.
