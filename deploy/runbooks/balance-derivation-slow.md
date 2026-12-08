# Balance derivation slow

**What this means.** Accounts are deriving balances from their full entry
history because no checkpoint covers them. Correct, but slow.

**How to confirm.** The p99 of
`echo_balance_derivation_duration_seconds{kind="full"}` is over 50 ms, and
`kind="checkpoint"` is fast.

**What to do.**
1. Check the wallet is running: the checkpoint job is inside it.
2. Confirm checkpoints are being written:
   `SELECT count(*) FROM balance_checkpoints;` and the log line
   `checkpoints written`.
3. If entries are sparse, derivation is cheap anyway; look at accounts with
   long histories.

**What not to do.** Do not add a balance column. That is the failure ADR 0008
exists to prevent.

**How to know it is fixed.** `kind="checkpoint"` dominates the histogram and
p99 is under 30 ms.

**Escalate** to the ledger owner if checkpoint writes stop.
