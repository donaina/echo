# Posting rejected

**What this means.** The core banking system refused to book money that Echo's
ledger has already moved. The two sets of books disagree, and the customer's
account was frozen the moment the answer arrived.

**How to confirm.** The `CoreRejected` alert fired and the wallet log says
`core rejected the operation; account frozen`. In `echo_wallet`:

```sql
SELECT p.reference_number, p.operation_type, p.value_date, p.last_error,
       p.transaction_id, p.account_id, a.status AS account_status
FROM postings p JOIN accounts a ON a.id = p.account_id
WHERE p.status IN ('rejected', 'resolved-rejected')
ORDER BY p.updated_at DESC LIMIT 20;
```

`last_error` is the core's own code and reason. Reconciliation opens a critical
`posting-rejected` break for the same reference; to open it now, run
`POST /v1/recon/runs` with `{"kind":"core-daily","business_date":"YYYY-MM-DD"}`,
using the posting's `value_date`.

**What the customer sees.** A frozen account refuses everything that takes money
out, with `account_frozen`. Funding and transfers from other Echo wallets still
arrive, and a transfer already sent to another bank still completes. **Money sent
from another bank does not reach the customer:** it goes to the suspense account,
and no command moves it from there. Tell the ledger owner about any that arrives.

**What to do.**
1. **Look at how many there are.** Many accounts refused with the same reason is
   a fault at the core or in our set-up, and every new posting will freeze
   another account. Get the core's team on the line first.
2. Take the break: `POST /v1/recon/breaks/{id}/assign` with an `assignee`.
3. Give the core's team the reference and `last_error`, and agree which side is
   wrong.
   - **The core is wrong** (account blocked or closed there, a limit): they fix
     the cause and book the movement by hand under the same reference. Echo
     will not send it again. Then settle it as `booked`.
   - **The account mapping is wrong**: correct it for future postings with
     `POST /v1/accounts/{id}/mapping`. This one still has to be booked by hand,
     against the right account. Then settle it as `booked`.
   - **The movement should not have happened**: settle it as `reverse`. That is
     only for a funding or a withdrawal inside Echo. Before reversing a
     withdrawal, make sure the money was never paid out.
4. Settle it, as below. The answer's `account_status` says whether the account
   reopened; it stays `frozen` while another refused posting is left on it.
5. Run reconciliation for the posting's `value_date`, as above. It must open no
   new break for the reference. Echo cannot see the amount the core booked until
   this run, so do not skip it.
6. Resolve the break with a `note` and the core's booking as `evidence`:
   `POST /v1/recon/breaks/{id}/resolve`.

**Settling a refused posting.** Needs `posting:settle`, and never your own
account. Send `POST /v1/commands/posting/settle-refused` with
`reference_number`, `outcome`, `reason` and `evidence`.
- **`booked`** takes one operator. Echo asks the core, and changes nothing unless
  the core says it has the posting. `conflict` means the core still refuses it:
  once it is booked, send the command again with a new `Idempotency-Key`.
  `dependency_unavailable` means the core did not say, so try again.
- **`reverse`** takes two. The first gets back an `id`. The second reads it with
  `GET /v1/commands/posting/settle-refused/{id}`, then sends
  `POST .../{id}/approve` with a `reason`. `overtaken` means the core booked it
  meanwhile, and nothing was reversed. `insufficient_funds` means the customer
  has spent the money: escalate.

**What cannot be done.** A transfer to or from another bank that the core will
never book cannot be reversed here, because the switch has moved the money.
Escalate it to the ledger owner; the account stays frozen.

**What not to do.** Do not set the account back to `active` or the posting back
to `pending` in the database: nothing would record who did it or why, and the
books would still disagree. Do not edit or delete ledger entries (Article II).
Do not fund or withdraw to "balance it out"; that creates another posting for
the same core account to refuse.

**How to know it is fixed.** The movement is on the core's statement or reversed
in the ledger, the break is `resolved` with evidence, and the alert is quiet.

**Escalate** to the ledger owner on every rejection, and at once if more than one
account is affected.

**Exercised** 2026-12-25 on the local test stack, against a fake core that refused a
posting: `booked` before and after the core booked it, and `reverse` with two
operators. Not yet against a real core.
