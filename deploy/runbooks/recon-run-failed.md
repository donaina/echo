# Reconciliation did not run

**What this means.** For some day, or since some hour, nobody has compared Echo's books
with the core's or the switch's. They may agree. Nobody knows.

- `ReconDayMissing`: a past day has no successful daily run. `core-daily` compares with
  the core, `rail-daily` with the switch. Echo tries a missing day again every 15
  minutes, and this has gone on for an hour.
- `ReconStopped`: no intraday run has succeeded for over an hour, or recon is not
  being scraped at all.

**How to confirm.** In `echo_recon`:

```sql
SELECT kind, business_date, status, started_at, summary->>'error' AS error
FROM recon_runs ORDER BY started_at DESC LIMIT 20;
```

A run left at `running` for more than a few minutes was cut off by a restart. It is
harmless, and does not count as done.

**What to do.**
1. **No recent rows**: recon is down or cannot reach its database. Check the service,
   then its log.
2. **`error` names the wallet or the transfer service**: that service is down, or
   refuses recon's key. Fix it; recon will try again by itself.
3. **`error` names the statement**: the core's statement cannot be read. Call the core's
   team, and ask when that day's statement will be ready.
4. **`rail-daily` and `settlement: status 404`**: the day has no closed settlement cycle.
   Check the transfer service, which closes each day at its cut-off. If it was down for
   the whole of that day it never will: close the day with
   `POST /v1/settlement/cycles`.
5. To try at once, `POST /v1/recon/runs` with
   `{"kind":"core-daily","business_date":"YYYY-MM-DD"}`, or `rail-daily`. A run made
   before `RECON_DAILY_HOUR` on the following day does not count as the day's run.

**What not to do.** Do not set a run to `succeeded` in the database. Do not tell anyone
that a day is clean because it has no breaks: a run that failed opens none. Do not
start the next day's work on the assumption that it will reconcile.

**How to know it is fixed.** `echo_recon_days_missing` is `0` for every kind, and the
runs it made have `unexplained` at `0` or a break for each difference.

**Escalate** to the ledger owner if a day is still missing at the end of the next
business day. After 31 days Echo stops trying a day, and the alert stops with it.

**Exercised** 2026-12-27 on the local test stack: a statement that could not be read, and a
rail day with no settlement cycle, closed by hand. Not against a real core.
