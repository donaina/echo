# Unknown outcome

**What this means.** Echo asked another system to move or book money and did not
get a final answer. The money may have moved. Nothing is lost while it stays
unknown; it is lost when someone guesses.

**How to confirm.** Find out which kind you have:

```sql
-- echo_transfer: customers' money sent to another bank
SELECT count(*), min(state_entered_at) FROM transfer_sagas WHERE state = 'resolving';

-- echo_wallet: movements the core banking system has not confirmed
SELECT count(*), min(created_at) FROM postings WHERE status = 'unknown';
```

**What to do.**
1. **Many transfers at once** is the bank connection: go to
   [rail-unknown.md](rail-unknown.md).
2. **One or a few transfers**: go to [saga-stuck.md](saga-stuck.md), which ends
   in how two operators settle one.
3. **Postings**: the core has the answer. Echo asks again by itself, seconds
   apart at first and at most an hour apart, and never sends the posting twice.

   ```sql
   SELECT reference_number, operation_type, value_date, attempts, last_error, next_attempt_at
   FROM postings WHERE status = 'unknown' ORDER BY created_at LIMIT 20;
   ```

   - All of them, with a connection error in `last_error`: the core is down or
     unreachable. Restore it and wait.
   - A few, while others are `posted`: give the core's team the
     `reference_number` and ask whether they booked it. If they did, their
     enquiry endpoint must say so. If they never received it, **they book it
     under that same reference**; Echo sees it at its next enquiry. Echo will
     not send it again.
4. A posting still unknown after its business date opens an `unknown-stale`
   break. Resolve the break once the posting is answered, with the core's
   confirmation as evidence:
   `POST /v1/recon/breaks/{id}/resolve` with a `note` and `evidence`.

**What not to do.** Do not refund, reverse, release a hold or send again because
time has passed: a timeout is not a refusal (Article VII). Do not change a
`status` in the database. Echo would act on it as if the bank had said it.

**How to know it is fixed.** Both counts above fall to zero, or to transfers and
postings that are only minutes old.

**Escalate** to the transfer owner for a transfer unknown for over an hour, and
to the wallet owner and the core's team for a posting unknown at the end of its
business date.

**Exercised** 2026-12-25 on the local test stack, against a fake core that lost a posting.
An unknown transfer is rehearsed by the end-to-end test.
