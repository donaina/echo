# Rail unknown

**What this means.** The switch is not giving final answers. Customers' money is
held, and nobody knows yet which transfers were paid.

**How to confirm.** `echo_transfer_sagas_by_state{state="resolving"}` is climbing.
In `echo_transfer`:

```sql
SELECT session_id, code, detail, count(*), min(created_at), max(updated_at)
FROM rail_instructions
WHERE direction = 'outbound' AND status = 'unknown'
GROUP BY 1, 2, 3 ORDER BY 4 DESC;

-- transfers refused before any money moved
SELECT failure_reason, count(*) FROM transfer_sagas
WHERE state = 'failed' AND updated_at > now() - interval '1 hour' GROUP BY 1;
```

**What to do.**
1. Read what the switch says.
   - **No code**: no reply reached us. Check the network path and the switch's
     status with its operator.
   - **`96`, `99`, `09`, `68`**: the switch answered, but not finally. Ask its
     operator.
   - **Any other code**: it is missing from the table in
     `internal/transfer/rail/codes.go`, or its meaning does not match the
     answer. Echo keeps asking. Take the code to the transfer owner; adding one
     is a reviewed change against the switch's specification.
   - **`name_enquiry_failed`** refusals climbing: the switch is not answering
     name checks. Those customers were not debited and can try again.
2. **Decide whether to stop sending.** If answers are not coming back, each new
   transfer may add another customer's held money. To stop, add today's UTC date
   to `RAIL_HOLIDAYS` on the transfer service and restart it
   (`RAIL_HOLIDAYS=2026-12-25`, comma-separated). New transfers are refused with
   `rail_closed` before any money is held. Those already sent are still asked
   about, and inbound payments still arrive.
3. **Leave the transfer service running.** It asks about every unknown transfer
   by itself, and restarting it is safe.
4. When the switch is back, watch the count fall. Remove the date from
   `RAIL_HOLIDAYS` and restart to send again.
5. For what is left after an hour, follow "Settling an unknown transfer" in
   [saga-stuck.md](saga-stuck.md).

**What not to do.** Do not refund a transfer because the switch was down: it may
have paid before it failed. Do not send it again. Do not settle a batch on one
general statement such as "everything failed"; each transfer needs its own
answer.

**How to know it is fixed.** No transfer is `resolving` for more than a few
minutes, and new ones complete. Late answers belong to the day the transfer was
sent, so expect that day's settlement cycle to be closed and reconciled again.

**Escalate** to the switch's operator at once if no answers are coming back, and
to the transfer owner if money is still held after an hour.

**Exercised** 2026-12-25 on the local test stack: one transfer the simulated switch
could not explain, and stopping new ones with `RAIL_HOLIDAYS`. Not yet against a
real switch.
