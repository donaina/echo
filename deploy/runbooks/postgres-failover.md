# Postgres failover

**What this means.** The database is gone, so no money can move. If a standby is
promoted without its latest records, Echo **forgets payments it has already
made**. Being down is safe; coming back with missing records is not.

**Before you need this.** Echo does not set up a standby. Whoever runs Postgres
does, and must know whether it is synchronous. On the primary:

```sql
SELECT application_name, state, sync_state, replay_lag FROM pg_stat_replication;
```

`sync` or `quorum` means a promoted standby has every commit, as long as it is
one of those listed and `synchronous_commit` was not turned off. `async` means
the last moments can be lost. No rows means there is no standby: the only way
back is the old primary or a backup.

**How to confirm.** `/readyz` fails on every service except the gateway. The
service logs show connection errors. `pg_isready -h <primary>` says
`no response` or `rejecting connections`.

**What to do.**

*If the primary can come back with its disk intact*, let it. Restart Postgres and
nothing else: committed records are safe, services reconnect by themselves, and
the work they were doing resumes. Go to **Checks**.

*If it cannot, promote the standby:*
1. **Stop the gateway and the transfer service**, so that nothing is accepted or
   sent until you know what was kept.
2. **Make sure the old primary cannot come back.** Stop it and block its address
   or detach its disk. Two primaries both accepting money cannot be merged.
3. On the standby, write down where it got to:

   ```sql
   SELECT pg_is_in_recovery(), pg_last_wal_receive_lsn(),
          pg_last_wal_replay_lsn(), pg_last_xact_replay_timestamp();
   ```

4. Promote it: `SELECT pg_promote();` returns `t`, and `pg_is_in_recovery()` is
   then `f`. Check this, not `/readyz`: a service pointed at a standby that was
   never promoted says it is ready and then fails every write.
5. Point the services at it. If they reach Postgres through a name or address
   that moves, move it; they reconnect without a restart. Otherwise change each
   `*_DATABASE_URL` and restart them.
6. Run the **Checks**. If the standby was synchronous, start the transfer
   service, then the gateway.
7. If it was **not** synchronous, or you are not sure, do **If records may be
   missing** first.

**Checks.** Each must return no rows.

```sql
-- echo_wallet: every currency sums to zero
SELECT currency, sum(delta_minor) FROM entries GROUP BY 1 HAVING sum(delta_minor) <> 0;
-- echo_wallet: no capture without its movement
SELECT id FROM holds WHERE status = 'captured' AND transaction_id IS NULL;
```

These prove the books are consistent, **not that they are complete**. A payment
that was forgotten whole leaves no trace in them.

**If records may be missing.** Keep the gateway and the transfer service stopped.
The gap runs from the replay time in step 3 to the moment the primary died.
1. Ask the switch's operator for every instruction in that period, in and out,
   and compare it with `rail_instructions` in `echo_transfer`. Echo's own
   reconciliation cannot do this: it compares two of our records, and both have
   forgotten.
2. Transfers between two Echo customers are in nobody else's records. Tell the ledger
   owner that any in the gap cannot be found.
3. Ask the core for its bookings in the same period, or run
   `POST /v1/recon/runs` for that day once the gateway is back. Bookings we
   forgot appear as `missing-in-payments`.
4. A payment they have and we do not is real money. List them all and give the
   list to the ledger owner **before** the gateway starts. A customer who
   retries a forgotten transfer would pay twice, because the record that stops
   a repeat was lost with it.

Restoring a backup is the same problem with a longer gap:
[restore-from-backup.md](restore-from-backup.md).

**What not to do.** Do not promote because of a short outage the primary will
recover from. Do not start the old primary again after promoting; rebuild it as
a new standby. Do not reopen on the strength of the checks alone. Do not type
missing entries into the database.

**How to know it is fixed.** `/readyz` passes on every service, a test transfer
completes, `echo_outbox_oldest_unpublished_seconds` is back to single digits, and
the day reconciles with nothing unexplained.

**Escalate** to the ledger owner before promoting anything that is not
synchronous. Losing records is their decision, not the on-call's.

**Exercised** 2026-12-25 on the local test stack: a restart of the primary, and the
promotion of a synchronous standby after the primary was killed. **Not exercised:** an
asynchronous standby with records missing. `make restore-drill` does the same comparison
with the switch after restoring a backup that was behind.
