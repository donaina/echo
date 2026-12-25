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
out, with `account_frozen`. It still receives money, and a transfer already sent
to another bank still completes.

**What to do.**
1. **Look at how many there are.** Many accounts refused with the same reason is
   a fault at the core or in our set-up, and every new posting will freeze
   another account. Get the core's team on the line first.
2. Take the break: `POST /v1/recon/breaks/{id}/assign` with an `assignee`.
3. Give the core's team the reference and `last_error`, and agree which side is
   wrong.
   - **The core is wrong** (account blocked or closed there, a limit): they fix
     the cause and book the movement by hand under the same reference. Echo
     will not send it again.
   - **The account mapping is wrong**: correct it for future postings with
     `POST /v1/accounts/{id}/mapping`. This one still has to be booked by hand,
     against the right account.
   - **The movement should not have happened**: it needs a reversal in Echo's
     ledger. Escalate, as below.
4. Resolve the break with a `note` and the core's booking as `evidence`:
   `POST /v1/recon/breaks/{id}/resolve`.

**What cannot be done yet.** No operator command reopens a frozen account,
reverses a movement, or sends a refused posting again. Escalate these to the
ledger owner. The account stays frozen until such a command exists.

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
posting. Not yet against a real core.
