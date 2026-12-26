# Suspense credit

**What this means.** Another bank sent money and Echo had no account to put it
in: the account number is unknown, or the account is closed. Echo told the switch
it accepted the money and holds it in the suspense account. Somebody at another
bank has been debited, and nobody has been paid.

Money for a frozen account does not come here. It goes to the customer (ADR 0014).

**How to confirm.** `echo_suspense_credits_last_day` is how many arrived in the
last 24 hours; the alert clears by itself a day after the last one, whether or not
anyone has acted. This is the full list, in `echo_transfer`:

```sql
SELECT i.created_at, s.business_date, i.session_id, i.instruction_id,
       i.reference_number, i.account_id AS sent_to, i.destination_account AS sender,
       i.amount_minor, i.currency
FROM rail_instructions i JOIN rail_sessions s ON s.id = i.session_id
WHERE i.direction = 'inbound' AND i.status = 'suspense'
ORDER BY i.created_at DESC LIMIT 50;
```

**What to do.**
1. **Look at how many there are.** Many at once, with account numbers that look
   right, is a fault in how the switch's numbers reach us. Pausing does not help:
   the switch goes on delivering. Escalate now.
2. Open a ticket for each, with the session, the instruction, the amount and the
   sender's account.
3. Ask the operator of the switch to arrange the return, naming the session and
   the instruction. Record its reference in the ticket.
4. If the sender says it was meant for one of our customers, the answer is still
   to return it, so that the sender can send it again to the right number.

**What cannot be done yet.** No command moves money out of suspense, so the ledger
cannot record a return. Until one exists the suspense balance stays, and the
ticket is the only record that the money went back. Tell the ledger owner.

**What not to do.** Do not credit a customer who says the money was theirs, by
funding them or in any other way: the sender's bank can still recall it, and it
would be paid twice. Do not mark the instruction `applied`, or edit entries.

**How to know it is fixed.** Every row of the query has a ticket with the switch's
reference for its return.

**Escalate** to the ledger owner on the first one, and at once if there are many.

**Exercised** 2026-12-25 on the local test stack: a payment to an unknown number
reached suspense, once, and the query and the metric showed it. The return was not
exercised, and nor was a real switch.
