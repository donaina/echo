# Restore from a backup

**What this means.** The database and every standby are gone, and a backup is all
there is. The backup decides how much Echo forgets. Forgotten payments are real
money that has moved, and **transfers between two Echo customers are recorded
nowhere else**: the switch and the core never hear of them.

**Before you need this.** Three things must be backed up, away from the machine
the database runs on:
- **A physical copy of the whole Postgres server, and its log as it is written.**
  The seven databases must come back to the same instant. `pg_dump` cannot do
  this: it copies one database at a time, so a payment can be finished in
  `echo_transfer` and never debited in `echo_wallet`, while every balance check
  still passes. A nightly one also forgets up to a day.
- **`secrets/`**, by a route of its own. Without `secrets/webhook.key` no partner's
  signing secret can be read.
- **The files the wallet and notification services write**, if they are kept.

With your own Postgres, on another machine, with a role that may replicate:

```bash
pg_receivewal -h <primary> -U <role> --slot=backup --create-slot
PGAPPNAME=backup pg_receivewal -h <primary> -U <role> -D /backup/wal --slot=backup --synchronous
pg_basebackup -h <primary> -U <role> -D /backup/base -c fast
```

The second keeps running and needs a supervisor. Repeat the third nightly into a
new directory; keep the log from the oldest copy you keep. With a hosted Postgres,
ask for point-in-time recovery, and how far behind it can be.

To lose nothing, the primary must wait for the log to be stored elsewhere:

```sql
ALTER SYSTEM SET synchronous_standby_names = 'backup';
SELECT pg_reload_conf();
SELECT application_name, sync_state FROM pg_stat_replication;
```

`sync` means it waits. The cost is that payments stop when the last listed follower
does, so list at least two. If the backup is not `sync`, some payments will be
forgotten. That is the ledger owner's decision, made before the pilot, in writing.

**How to confirm.** The primary's disk cannot be read and no standby can be
promoted. If either can, use [postgres-failover.md](postgres-failover.md) instead.

**What to do.**
1. **Stop every service.** Make sure the old primary cannot come back.
2. Copy the backup before touching it, and work on the copy. Check it:
   `pg_verifybackup /backup/base`.
3. Put the base copy in an empty data directory, owned by `postgres`. Create an empty
   `recovery.signal` in it, and add to its `postgresql.auto.conf`:

   ```ini
   synchronous_standby_names = ''
   restore_command = 'cp /backup/wal/%f "%p" 2>/dev/null || cp /backup/wal/%f.partial "%p"'
   ```

   The first matters: the copy remembers waiting for the backup, and a server that
   waits for one that is not there never finishes a commit. The second also reads
   the last, unfinished piece of the log, which holds the latest payments.
4. Start Postgres where no service can reach it. `SELECT pg_is_in_recovery();`
   returns `f` when it has read the whole log.
5. Run the **Checks** in [postgres-failover.md](postgres-failover.md).
6. If the backup was `sync` when the primary died, nothing is missing. If it was not,
   or you are not sure, do **If records may be missing** there first. The latest
   payment kept is where the gap starts:

   ```sql
   SELECT max(created_at) FROM entries;  -- echo_wallet
   ```

7. Start a new backup from the restored server and set `synchronous_standby_names`
   again. Until then there is no backup.
8. Start the services, the gateway last.

**What the comparison cannot find.** In the drill 76 transactions were forgotten.
The switch could name the 8 it settled. The other 68 were between Echo customers,
and nothing outside the database had them. Only the customers know. Tell the ledger
owner this before the gateway starts.

**What not to do.** Do not restore the databases one by one, or to different times.
Do not reopen because the balances sum to zero: they did with 76 transactions gone.
Do not type missing entries in.

**How to know it is fixed.** As in [postgres-failover.md](postgres-failover.md), and a
new backup is following.

**Escalate** to the ledger owner before starting. What is lost is their decision.

**Exercised** 2026-12-26 with `make restore-drill`: the database killed under 15
requests a second.

| | Synchronous backup | Backup 5 seconds behind |
|---|---|---|
| Forgotten (RPO) | Nothing anyone was told of | 76 of 715 transactions |
| Database back | 4 s | 4 s |
| Serving again (RTO) | 16 s, counting the drill's own comparison | Not reopened |

A commit still waiting for the backup when the primary dies is not in the restore, and
no service or customer had been told of it. In one run that was four transfers in their
final 0.2 seconds; in another, nothing, and all 44 tables were identical.

The times are for a small database on one laptop and leave out noticing the failure
and deciding. **Not exercised:** a database of production size, the real hosting, a
hosted Postgres, a backup kept on another machine, or restoring `secrets/`.
