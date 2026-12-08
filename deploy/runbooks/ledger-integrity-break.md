# Ledger integrity break

**What this means.** A balance checkpoint disagreed with the entries, so the
integrity job deleted it. The entries are the truth; derivation fell back to
the full sum, which is correct and slower.

**How to confirm.** The wallet log has `integrity sweep` with a non-zero
`breaks`, and `echo_balance_checkpoints_deleted_total` went up.

**What to do.**
1. Read the account id from the log line and compare `SELECT sum(delta_minor)`
   against the API's balance for it. They should now agree: the checkpoint was
   deleted, not repaired.
2. If they disagree, something is writing balances outside the ledger. Find
   it before anything else.
3. Let the checkpoint job run again (it does, every 10 minutes).

**What not to do.** Do not restore the deleted checkpoint from a backup. A
wrong cache must be removed, never resurrected.

**How to know it is fixed.** The next integrity sweep reports zero breaks and
`echo_ledger_integrity_breaks_open` is 0.

**Escalate** to the ledger owner on the first break, whatever the severity:
Article II.
