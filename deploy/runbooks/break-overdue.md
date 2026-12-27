# Break open or overdue

**What this means.** Reconciliation found money that Echo's books and somebody else's
do not agree on. `CriticalBreak` fires as soon as a critical one is found.
`BreakOverdue` means nobody resolved one in time: **four hours** for a critical break,
**one day** for a high one.

**How to confirm.** `GET /v1/recon/breaks?status=open`, and again with
`status=assigned`; or in `echo_recon`:

```sql
SELECT id, kind, severity, status, assigned_to, opened_at, reference_number,
       account_ref, amount_minor, currency
FROM breaks WHERE status <> 'resolved' ORDER BY opened_at;
```

The case so far is in `break_events`, by `break_id`. The first row says what the run saw.

**What to do.**
1. **Look at how many there are.** Many of one kind from one run is a fault in a system,
   not many mistakes. `missing-in-core` for everything usually means the statement was
   incomplete.
2. Take it: `POST /v1/recon/breaks/{id}/assign` with an `assignee`. If it is already
   assigned, find that person; assigning does not stop the clock.
3. Find out which side is wrong:

   | Kind | Where to look |
   |---|---|
   | `missing-in-core` | Ask the core's team for the reference. If they do not have it, they book it by hand under that reference |
   | `missing-in-payments` | Ask the core's team who booked it. If it was not Echo, they reverse it |
   | `amount-mismatch` | Compare both bookings of the reference. They correct theirs if it is wrong |
   | `duplicate-in-core` | They reverse one, keeping the reference on the other |
   | `posting-rejected` | [posting-rejected.md](posting-rejected.md) |
   | `unknown-stale` | [posting-stuck.md](posting-stuck.md) |
   | `rail-settlement-mismatch` | The switch moved a different total from the ledger. Compare the day's instructions with the switch's report, and look for `resolving` transfers and for inbound instructions still `unknown` |

4. Write down what you learn as you go: `POST /v1/recon/breaks/{id}/note`.
5. Reconcile the day again: `POST /v1/recon/runs` with its `kind` and `business_date`.
   **A break does not close itself**, so check the new run's `unexplained`.
6. Only then `POST /v1/recon/breaks/{id}/resolve`, with a `note` and `evidence` that
   someone else could check.

**What not to do.** Do not resolve a break to stop the alert: if the books still
disagree, the next run of that day opens it again, but a past day is not run again by
itself. Do not edit entries, or fund or withdraw to make the totals meet.

**How to know it is fixed.** The day's latest run has nothing unexplained, and the break
is `resolved` with evidence.

**Escalate** to the ledger owner on every critical break, and on any that is overdue.

**Exercised** 2026-12-27 on the local test stack: a booking the mock core lost was found,
assigned and resolved. Neither deadline was waited out, and no real core was involved.
