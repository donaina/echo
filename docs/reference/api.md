# API

The platform's HTTP surface: conventions that apply everywhere, then the endpoints
grouped by service. The OpenAPI files in `api/openapi/` are the machine-readable
truth; this document is the reasoning and the parts a schema cannot express.

---

## Conventions

| Concern | Rule |
|---|---|
| Base path | `/v1` for everything public; `/internal` for service-to-service |
| Content type | `application/json`; errors use `application/problem+json` |
| Encoding | UTF-8, no BOM |
| Money | `amount_minor` as a JSON number (integer), `currency` as an ISO 4217 code |
| Time | RFC 3339, UTC, always with an offset |
| Dates | `YYYY-MM-DD`, business dates |
| IDs | ULIDs, strings, case-sensitive |
| Idempotency | `Idempotency-Key` header on every money write |
| Correlation | `X-Request-Id` echoed; `traceparent` propagated |
| Pagination | Cursor-based, opaque cursor |
| Errors | RFC 9457 problem+json, stable `code` |
| Versioning | Path version for breaking changes; additive changes do not bump |

### Idempotency

Every endpoint that can move money or create money-bearing state requires an
`Idempotency-Key`.

- The key is scoped to the authenticated principal and the route. The principal is the
  verified service and subject, never the signed assertion itself: that carries
  timestamps, so it differs on every retry.
- Same key, same body → the original response is replayed with
  `Idempotent-Replayed: true`.
- Same key, different body → `422 idempotency_key_reused`.
- Same key while the first is still running → `409 request_in_progress`.
- A `5xx` is not stored. If nothing was committed, the same key runs the request again;
  if the work did commit but its response was lost, the key answers
  `409 request_in_progress` and never runs it twice.
- Keys live 24 hours by default. Clients must not retry beyond that window with the
  same key expecting replay; they must query the resource instead.

The key is not a nonce. It identifies *this intent*, and the same intent retried is the
same key. See `reference/errors.md` for the exact codes.

```http
POST /v1/transfers/internal
Idempotency-Key: 0192f3c4-7a1b-7c9d-9e0f-2b3c4d5e6f70
Authorization: Bearer ...
Content-Type: application/json

{
  "from_account": "01J8Z...",
  "to_account":   "01J9A...",
  "amount_minor": 250000,
  "currency":     "NGN",
  "reference":    "rent-november"
}
```

```http
201 Created
Idempotent-Replayed: false
Location: /v1/transfers/01J9B...

{
  "transaction_id": "01J9B...",
  "status": "posted",
  "from_account": "01J8Z...",
  "to_account": "01J9A...",
  "amount_minor": 250000,
  "currency": "NGN",
  "occurred_at": "2026-11-24T09:31:07.412Z",
  "value_date": "2026-11-24"
}
```

### Pagination

Cursor pagination only. A cursor is an opaque string that encodes the sort position;
clients must not construct or interpret it.

```http
GET /v1/wallets/01J8Z.../entries?limit=50&cursor=eyJ0IjoiMjAyNi0xMS0yNFQwOTozMSJ9
```

```json
{
  "items": [ ... ],
  "next_cursor": "eyJ0IjoiMjAyNi0xMS0yNFQwOTozMCJ9",
  "has_more": true
}
```

Cursors are stable across identical queries and survive inserts. A cursor from a
different filter is rejected with `400 invalid_cursor` rather than silently returning
the wrong page.

### Async operations

Operations that cannot complete in the request (saga transfers, statements) return
`202 Accepted` with a resource id and a `Location` header. The client polls the
resource or waits for the webhook. There is no long-poll and no callback URL on the
request.

```json
{
  "id": "01J9B...",
  "status": "received",
  "links": { "self": "/v1/transfers/01J9B..." }
}
```

### Versioning

- A field is added: no version bump.
- A field is deprecated: it stays, marked in OpenAPI, with a sunset date at least 90
  days out.
- A field is removed or its meaning changes: new path version (`/v2`), both served
  during a migration window.

## Endpoints

### Auth (`/v1/auth`)

**Built.** These are public routes on the gateway, which proxies them to the auth
service without asserting a caller: there is nobody authenticated yet.

| Method | Path | Auth | Purpose |
|---|---|---|---|
| POST | `/register` | none | Create a user and credential |
| POST | `/login` | none | Issue access and refresh tokens |
| POST | `/refresh` | refresh cookie or body | Rotate tokens |
| POST | `/logout` | bearer | Revoke the session |
| POST | `/introspect` | none (internal port in production) | Is this token live? |
| GET | `/.well-known/jwks.json` | none | Signing keys |

Access tokens are EdDSA (Ed25519), 15 minutes, claims `sub`, `sid`, `scope`, `iss`,
`aud`, `iat`, `exp`. Refresh tokens are opaque, 30 days, rotated on every use, and a
reused one revokes its whole family. Logout writes the session's `sid` to Redis, and
the gateway refuses it immediately rather than when the token expires.

Scopes today: a customer carries `transfer:create`; an operator carries
`wallet:read`, `wallet:write`, `transfer:create`, `transfer:read` and the operator
scopes. `wallet:read` means "read any wallet" and is therefore an operator scope — a
customer's read is authorised by ownership in the wallet, not by a scope.

Login response:

```json
{
  "access_token": "eyJ...",
  "token_type": "Bearer",
  "expires_in": 900,
  "refresh_token": "opaque...",
  "user": { "id": "01J...", "email": "a@example.com" }
}
```

The refresh token is also set as an `HttpOnly; Secure; SameSite=Strict` cookie. It is
returned in the body only for non-browser clients, controlled by the request's
`Accept` semantics — a browser client uses the cookie and never sees the token in
JavaScript.

### Wallet (`/v1/wallets`)

**Built.** These routes are public through the gateway and served by the wallet on its
internal port, which accepts only a **signed caller assertion** (`X-Echo-Caller` and
`X-Echo-Caller-Signature`): the gateway signs, on behalf of the token's subject. The
wallet decides ownership against the account row it is about to change. Every money
write requires an `Idempotency-Key`.

| Method | Path | Auth | Idempotent | Purpose |
|---|---|---|---|---|
| POST | `/` | bearer | — | Open a wallet for the caller |
| GET | `/{id}` | owner or operator | — | Balances and status |
| GET | `/{id}/entries` | owner or operator | — | Entry history |
| GET | `/{id}/holds` | owner or operator | — | Open holds |
| POST | `/{id}/fund` | operator (`wallet:write`) | required | Credit a wallet |
| POST | `/{id}/withdraw` | owner | required | Debit a wallet |
| POST | `/holds` | service | by `hold_id` | Reserve money for a saga |
| POST | `/holds/{id}/commit` | service | by hold state | Stop a hold expiring, before its transfer is sent |
| POST | `/holds/{id}/capture` | service | by hold state | Turn a hold into a transaction |
| POST | `/holds/{id}/release` | service | by hold state | Return a reservation |
| POST | `/transactions/{id}/reverse` | service | by unique reversal | Compensate a capture |

**Core posting (Stage 7).** Funding, withdrawal, an inbound rail credit and the capture
of an outbound transfer each create a posting row in the same transaction as their
entries; internal transfers do not post. A reversal posts when its original did. A posting is retried
until the core answers, enquired about when it does not, and its account frozen when
the core refuses. An account with no core reference gets a `blocked` posting rather
than a guessed one.

| Method | Path | Auth | Purpose |
|---|---|---|---|
| POST | `/accounts/{id}/mapping` | operator (`wallet:write`) | Give an account its core reference (onboarding) |

The wallet's internal API also serves `GET /postings?from=&to=&currency=`
(`wallet:read`) for reconciliation. It is not routed by the gateway.

The hold and reversal routes are the saga's private surface; they are **not** routed
by the gateway and require the transfer service's `wallet:internal` scope. A hold
changes `available_balance` and produces no entries. Only a capture posts a
transaction, and it pays the held money into settlement, or into the rail account when
the body's `destination` is `rail`. Its optional `value_date` (`YYYY-MM-DD`, never in
the future) is the business date the movement settles on, and `GET /rail/position` sums
by that date. A capture body that cannot be read is refused.
`POST /rail/credits` takes the same `value_date`, the business date of the switch's
session, up to tomorrow in UTC. Without one the credit is dated today.

The gateway enforces authentication and the coarse scope (`wallet:write` for funding,
`transfer:create` for transfers); the wallet enforces ownership. A customer's request
for someone else's wallet is `403`, and nothing moves.

Wallet response:

```json
{
  "id": "01J8Z...",
  "status": "active",
  "currency": "NGN",
  "ledger_balance": 1250000,
  "available_balance": 1150000,
  "open_holds": 100000,
  "created_at": "2026-10-01T08:00:00Z"
}
```

`ledger_balance − available_balance` is always the sum of open holds. If a client sees
otherwise, it is a bug and should be reported with both values.

Entries response (Stage 2 shape; newest first, cursor on `created_at` and `id`):

```json
{
  "items": [
    {
      "id": "01J9D...",
      "transaction_id": "01J9C...",
      "operation_type": "internal-transfer",
      "delta_minor": -25000,
      "currency": "NGN",
      "reference": "rent-november",
      "counterparty": "01J8Y...",
      "created_at": "2026-11-24T09:31:07.412Z"
    }
  ],
  "next_cursor": "eyJ0IjoiMjAyNi0xMS0yNFQwOTozMSJ9",
  "has_more": true
}
```

`counterparty` is the account on the other side of the transaction, and is empty for a
transaction whose legs all touch the same account.

### Transfers (`/v1/transfers`)

**Built.** `POST /transfers` opens a saga and returns `202 Accepted` with the saga id;
`GET /transfers/{id}` returns its state to the user who opened it, or to an operator
with `transfer:read`. Both are public through the gateway and served by the transfer
service behind a signed caller assertion. `POST /transfers` requires an
`Idempotency-Key`. `/external` is Stage 8; the atomic internal transfer is the
wallet's `POST /transfers/internal`.

| Method | Path | Auth | Idempotent | Returns |
|---|---|---|---|---|
| POST | `/transfers` | owner of source | required | `202` saga created |
| GET | `/transfers/{id}` | owner or `transfer:read` | — | Saga state |
| POST | `/internal` | owner of source | required | `201` posted |
| POST | `/external` | owner of source | required | `202` accepted |

Saga states reported by `GET /transfers/{id}` today:

| State | Meaning | Terminal |
|---|---|---|
| `received` | Saga created; validation passed | no |
| `reserved` | Funds held at source | no |
| `sending` | The transfer is being sent; the hold no longer expires | no |
| `resolving` | The destination said unknown; the funds stay held | no |
| `applied` | The destination was paid; the debit is being written | no |
| `releasing` | The transfer was refused; the hold is being released | no |
| `completed` | The destination was paid and the source debited | yes |
| `failed` | Nothing moved, or the debit was reversed | yes |
| `debited`, `compensating` | Only transfers begun before ADR 0011, which debited first | no |

The source's `ledger_balance` does not change until the destination has been paid; until
then only `available_balance` is lower. A `failed` transfer names a `failure_reason`,
such as `hold_expired`, `account_frozen` or `destination_rejected`.

`resolving` is never collapsed into `failed`: it would release
money the destination may have paid out. The client-facing names (`sent`, `unknown`,
`reversed`) arrive with the gateway's mapping in Stage 4.

### Notifications (`/v1/notifications`)

| Method | Path | Auth | Purpose |
|---|---|---|---|
| GET | `/` | bearer | The caller's own message history |

### Webhooks (`/v1/webhooks`)

**Built.** Subscriptions are created by an operator this stage; self-service
partner onboarding is Stage 9. The signing secret is returned once, at creation.

| Method | Path | Auth | Purpose |
|---|---|---|---|
| POST | `/subscriptions` | operator (`command:execute`) | Create a subscription; returns the secret once |
| GET | `/subscriptions` | bearer | List the caller's subscriptions |
| POST | `/subscriptions/{id}/disable` | operator | Stop deliveries, with a reason |
| POST | `/subscriptions/{id}/replay` | operator | Re-queue deliveries in a time range, audited |

A refused URL — private, link-local, metadata, or not http(s) — is a `400`. Delivery
signatures are `Webhook-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + body)>`.

### Disputes and statements (`/v1/commands`)

| Method | Path | Auth | Purpose |
|---|---|---|---|
| POST | `/dispute/register` | operator scope | Create a dispute case |
| POST | `/statement/request` | operator scope | Request a statement |
| POST | `/transfer/place-hold-for-review` | operator scope | Review hold |
| POST | `/transfer/release-review-hold` | operator scope | Release review hold |
| POST | `/transfer/settle-unknown` | `transfer:settle` | Propose what happened to an unknown transfer |
| GET | `/transfer/settle-unknown/{id}` | `transfer:settle` | Read a proposal before approving it |
| POST | `/transfer/settle-unknown/{id}/approve` | `transfer:settle`, another person | Approve it |
| POST | `/posting/settle-refused` | `posting:settle` | Settle a refused posting as booked, or propose its reversal |
| GET | `/posting/settle-refused/{id}` | `posting:settle` | Read a proposal before approving it |
| POST | `/posting/settle-refused/{id}/approve` | `posting:settle`, another person | Approve the reversal |

Every command requires `command_id` (an idempotency key) and a `reason`. The actor is
taken from the authenticated service identity, never from the body.

**Built (Stage 9).** Routed by the gateway with `command:execute`, except the two `settle` commands:

- `place-hold-for-review` takes a review hold: it reduces available balance, never
  expires, cannot be captured by any automatic path, and is released only by the
  command. Every command writes an audit row (actor, action, subject, reason).
- `release-review-hold` releases that hold.
- `dispute/register` records a case linked to `transaction_ids`; it moves no money.
  The case reference makes it idempotent beyond its key.
- `statement/request` renders a CSV for an account over a date range and returns it
  with its totals; `GET /v1/statements/{id}` reads it back.
- `transfer/settle-unknown` (ADR 0012) takes `transfer_id`, `outcome` (`applied` or
  `refused`), `reason` and `evidence`, plus `session_id` when no instruction was
  recorded. It changes nothing until a different operator approves it with a `reason`.
  Approval asks the switch once more and answers with `status`: `approved`, or
  `overtaken` when the switch or the saga already had an answer, which stands. It is
  refused with `conflict` if the transfer is not `resolving`, `settlement_cycle_open` if
  a refusal comes before the session's day has ended, and `dependency_unavailable` if
  the switch cannot be reached.
- `posting/settle-refused` (ADR 0013) takes `reference_number`, `outcome` (`booked` or
  `reverse`), `reason` and `evidence`. `booked` asks the core and answers `settled` only
  if the core says it has the posting. `reverse` answers `open` and changes nothing until
  a different operator approves it with a `reason`; the core is asked again, and the
  answer is `settled` with a `reversal_id`, or `overtaken` when the core has booked it.
  `account_status` says whether the account reopened: it stays `frozen` while another
  refused posting is left. It is refused with `conflict` if the posting is not refused or
  the core still refuses it, `validation_failed` for a reversal of money the switch moved,
  `insufficient_funds` if the customer no longer has it, and `dependency_unavailable` if
  the core does not give an answer.

### Feed (`/v1/feed`)

| Method | Path | Auth | Purpose |
|---|---|---|---|
| GET | `/events` | `feed:read` | Ordered event feed; `cursor`, `types`, `limit` |
| GET | `/wallets/{id}` | `feed:read` | The projected events concerning one account |

**Built (Stage 9).** A separate `feed` service projects the platform's events into its
own database and serves them. It is deduped by `event_id`, ordered by an opaque
integer cursor, and reports an `as_of` watermark — the feed is eventually consistent
by design and allowed to lag.

Feed response:

```json
{
  "items": [
    {
      "event_id": "01J...",
      "type": "transfer.completed",
      "occurred_at": "2026-11-24T09:31:07.412Z",
      "data": { ... }
    }
  ],
  "next_cursor": "...",
  "as_of": "2026-11-24T09:32:00Z"
}
```

`as_of` is the projection's watermark. The feed is eventually consistent by design.

### Settlement and reconciliation (`/v1/settlement`, `/v1/recon`)

| Method | Path | Auth | Purpose |
|---|---|---|---|
| GET | `/v1/settlement/cycles` | operator | Cycle list; `closed_since` (RFC 3339) keeps those closed, or closed again, since then |
| POST | `/v1/settlement/cycles` | operator | Close a day now; each day also closes itself at its cut-off |
| GET | `/v1/settlement/cycles/{id}` | operator | Net position, status |
| GET | `/v1/recon/runs` | operator | Run list |
| GET | `/v1/recon/breaks` | operator | Break queue |
| POST | `/v1/recon/breaks/{id}/assign` | operator | Assign |
| POST | `/v1/recon/breaks/{id}/resolve` | operator | Resolve with evidence |
| POST | `/v1/recon/breaks/{id}/note` | operator | Append to the case |

An unknown break is `break_not_found`. Assigning one that is not open, or resolving one
twice, is `break_invalid_transition`.

## The posting contract (wallet → core)

Internal, but specified here because it is a contract between two systems.

```
POST /internal/posting/operations
Idempotency-Key: <operation_id>
```

```json
{
  "operation_id": "01J...",
  "idempotency_key": "01J...",
  "operation_type": "fund-wallet",
  "account_ref": "01J8Z...",
  "core_account_ref": "000123456",
  "amount_minor": 250000,
  "currency": "NGN",
  "value_date": "2026-11-24",
  "reference_number": "ECHO-20261124-0007X3",
  "narration": "Wallet funding",
  "entries": [
    { "role": "customer", "direction": "credit", "amount_minor": 250000 },
    { "role": "funding-source", "direction": "debit", "amount_minor": 250000 }
  ]
}
```

Response:

```json
{
  "status": "posted",
  "core_reference": "FT2026112400123",
  "booked_at": "2026-11-24T09:31:09Z"
}
```

`status` is `posted`, `rejected` or `unknown`. A `rejected` response carries a
`code` and a `detail`. An `unknown` response must be followed by an enquiry on
`reference_number`; the core must never apply the same `idempotency_key` twice.
An enquiry on a refused reference answers `rejected`, and `posted` once the core's own
staff have booked it under that reference; settling a refused posting depends on both.

An outbound transfer is a `withdraw-wallet`. A `reversal` also carries
`reverses_reference`, the `reference_number` of the operation it undoes, and that
operation's `entries` with each direction swapped. It is sent only after the core has
booked the original. `value_date` is the day the platform booked the operation.

## The rail contract (payments → NIP)

Three operations, as specified in S8. Codes map to `applied`, `rejected` or
`unknown` through a table in `internal/transfer/rail/codes.go`, reviewed against the
operator's specification.

**Built (Stage 8).** The switch faces the transfer service's internal port:

| Method | Path | Auth | Purpose |
|---|---|---|---|
| POST | `/rail/sessions` | rail credential | The switch announces a session |
| POST | `/rail/inbound` | rail credential | One inbound instruction; idempotent on `(session_id, instruction_id)` |
| GET | `/rail/settlement?date=&currency=` | service (`transfer:read`) | The day's recorded net position |

The rail credential is a bearer compared in constant time; production replaces it
with mTLS or an IP allowlist. Settlement cycles are read through the gateway at
`GET /v1/settlement/cycles` and closed by an operator at `POST /v1/settlement/cycles`;
a rail reconciliation run is `POST /v1/recon/runs` with `kind: "rail-daily"`.

| Rail message | Platform need | Timeout |
|---|---|---|
| Name Enquiry | Validate the destination before holding funds | 10 s |
| Fund Transfer | Move money; outcome may be applied, rejected or unknown | 30 s |
| Status Query | Resolve an unknown; the only trusted source | 15 s |

An unmapped response code is `unknown`. This is a deliberate asymmetry: misreading a
success as a failure costs money, and misreading a failure as unknown costs a query.
The code decides, not the adapter: the saga maps every answer through the table, and a
status the code does not back, or a refusal with no code, is `unknown`.

| Code | Meaning | Maps to |
|---|---|---|
| `00` | Approved or completed | `applied` |
| `07`, `12`, `13`, `14`, `51`, `52`, `91` | A refusal: do not honour, invalid transaction, amount or account, insufficient funds, no such account, issuer inoperative | `rejected` |
| `94` | Duplicate transaction | `rejected`, then probable duplicate: `unknown` |
| `09` | Read as request in progress; **to confirm against the NIP specification** | `unknown` |
| `68` | Read as response received too late; **to confirm against the NIP specification** | `unknown` |
| `96`, `99` | System malfunction, timeout | `unknown` |
| anything else | | `unknown` |

## Rate limits

Applied at the gateway, per principal and per route class.

| Class | Limit | Burst |
|---|---|---|
| `auth:login` | 10 / minute per IP and per email | 3 |
| `auth:register` | 5 / hour per IP | 2 |
| `wallet:read` | 300 / minute | 50 |
| `wallet:write` | 60 / minute | 10 |
| `transfer:create` | 30 / minute | 5 |
| `feed:read` | 600 / minute | 100 |

Exceeded limits return `429` with `Retry-After` in seconds and a problem+json body
carrying the limit that was hit.

A per-IP limit is only as good as the address it is keyed on. The gateway uses the
direct peer unless that peer is listed in `GATEWAY_TRUSTED_PROXIES` (a comma-separated
list of CIDRs); only then does it believe the header named by
`GATEWAY_CLIENT_IP_HEADER` (none by default; `CF-Connecting-IP` when Cloudflare is the
only way in), or the rightmost untrusted hop in `X-Forwarded-For`. A header from an unlisted peer is a client claim,
and keying a limit on a claim is no limit at all. Deployments behind an ingress or a
tunnel set this variable to the edge's network.

## What the API deliberately does not offer

- **A balance from the core.** Article X. The platform's balance is the platform's.
- **A synchronous external transfer.** The rail cannot promise one, so the API does
  not pretend to.
- **Server-side pagination by offset.** Offsets drift under inserts and produce
  duplicates and omissions. Cursors only.
- **A public endpoint that lists all accounts.** Enumeration is an attack; the operator
  surface lists them with a scope, the customer surface never does.
