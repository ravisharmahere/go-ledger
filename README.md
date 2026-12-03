# go-ledger

A double-entry ledger service in Go and PostgreSQL. It moves money between accounts safely under concurrency. Transfers are idempotent, accounts can't be overdrawn, refunds are supported, and a reconciliation endpoint re-derives every balance from the underlying entries.

![ci](https://github.com/ravisharmahere/go-ledger/actions/workflows/ci.yml/badge.svg)

## Why

Payment systems fail in predictable ways. A client retries a timed-out request and the customer is charged twice. Two concurrent debits both pass a balance check, and the account goes negative. Opposite transfers (A→B and B→A) deadlock. A bug updates a balance without recording why. This project is a small, readable implementation of the standard defences against each of these, with tests that run the failure scenarios against a real Postgres.

## Design

**Double-entry accounting.** Money is never created or destroyed. Every transfer writes exactly two `entries` rows (a debit of `-amount` and a credit of `+amount`) that sum to zero. External money comes in through a funding account (for example `bank-settlement`) with `allow_negative = true`. As a result, every currency nets to zero across all accounts, and reconciliation checks this.

**Integer minor units.** Amounts are `BIGINT` paise or cents. There are no floats anywhere.

**Idempotency.** Every write requires an `Idempotency-Key` header. Within the transfer's transaction, the key is claimed with `INSERT … ON CONFLICT (idempotency_key) DO NOTHING`:

- Same key and same body: the original transfer is returned (`200`, `Idempotent-Replayed: true`). Nothing moves twice.
- Same key and a different body: `409 idempotency_conflict`. The request body is compared by SHA-256 hash.
- Concurrent requests with the same key: the losers block on the unique index until the winner commits, then replay its result. `TestConcurrentSameIdempotencyKey` fires 30 simultaneous identical requests and asserts that exactly one transfer is created.
- If a request fails (for example, insufficient funds), the whole transaction rolls back, including the key claim, so the client can safely retry later.

**Concurrency without deadlocks.** Both account rows are locked with `SELECT … WHERE id = ANY($1) ORDER BY id FOR NO KEY UPDATE`.

- Locking in a global order (by ID) means A→B and B→A can never wait on each other in a cycle.
- `FOR NO KEY UPDATE` is used instead of `FOR UPDATE` because the foreign-key checks on the `transfers` insert take `KEY SHARE` locks on the same account rows, and `FOR UPDATE` conflicts with those, which would reintroduce deadlocks.
- The balance check happens on the locked, current row, so there are no lost updates. A `CHECK (allow_negative OR balance >= 0)` constraint is a second line of defence.
- Serialization failures and deadlocks (`40001`, `40P01`) are still retried with backoff as a safety net. In the concurrency test, the Postgres log shows zero deadlocks.

**Refunds.** `POST /v1/transfers/{id}/reverse` posts the opposite transfer and marks the original `reversed`. A partial unique index on `reversal_of` guarantees a transfer is reversed at most once, even under concurrent refund requests with different keys. A reversal still needs funds: if the merchant has already been settled out, the refund is rejected.

**Reconciliation.** `GET /v1/reconciliation` reads a single `REPEATABLE READ` snapshot and checks three things:

1. Every account's stored balance equals the sum of its entries.
2. Every transfer has exactly two entries that sum to zero.
3. Every currency nets to zero.

It returns `409` with the offending rows if anything is off.

## Run it

```bash
make up                 # Postgres + API via Docker on :8080
# or
make db && make run     # Postgres in Docker, API on the host
```

```bash
# Funding account (represents money coming in from a bank / PG)
BANK=$(curl -s -XPOST localhost:8080/v1/accounts \
  -d '{"name":"bank-settlement","currency":"INR","allow_negative":true}' | jq -r .id)
ALICE=$(curl -s -XPOST localhost:8080/v1/accounts \
  -d '{"name":"alice","currency":"INR"}' | jq -r .id)

# Deposit ₹500.00 (50000 paise). Run it twice: the second call replays.
curl -i -XPOST localhost:8080/v1/transfers -H 'Idempotency-Key: dep-001' \
  -d "{\"from_account_id\":\"$BANK\",\"to_account_id\":\"$ALICE\",\"amount\":50000,\"currency\":\"INR\"}"

curl -s localhost:8080/v1/accounts/$ALICE
curl -s localhost:8080/v1/accounts/$ALICE/entries?limit=50
curl -s localhost:8080/v1/reconciliation
```

## API

| Method | Path | Notes |
|---|---|---|
| `POST` | `/v1/accounts` | `{name, currency, allow_negative}` |
| `GET` | `/v1/accounts/{id}` | Current balance |
| `GET` | `/v1/accounts/{id}/entries` | Statement, keyset-paginated with `?after_id=&limit=` |
| `POST` | `/v1/transfers` | Requires `Idempotency-Key`. `{from_account_id, to_account_id, amount, currency}` |
| `GET` | `/v1/transfers/{id}` | |
| `POST` | `/v1/transfers/{id}/reverse` | Refund. Requires `Idempotency-Key` |
| `GET` | `/v1/reconciliation` | `200` if consistent, `409` with details if not |
| `GET` | `/healthz` | |

Errors are returned as `{"error": "<code>", "message": "..."}`:

| Status | Codes |
|---|---|
| `400` | `invalid_request`, `invalid_json` |
| `404` | `not_found` |
| `409` | `idempotency_conflict`, `already_reversed` |
| `422` | `insufficient_funds`, `currency_mismatch` |

## Tests

```bash
make db
make test   # go test -race against real Postgres
```

The integration tests each run in their own throwaway Postgres schema. They cover:

- **Random transfers under load.** 20 goroutines × 40 random transfers between 5 accounts in both directions. The test asserts that money is conserved, no balance goes negative, and the ledger reconciles.
- **Concurrent identical requests.** 30 requests with the same idempotency key produce exactly one transfer.
- **Replay vs conflict.** Reusing a key with the same body replays the original; reusing it with a different body is rejected.
- **Insufficient funds.** The transaction rolls back and the idempotency key can be reused.
- **Refunds.** Reversing twice, reversing a reversal, and refunding after the merchant has settled out are all rejected.
- **Drift detection.** Reconciliation catches a balance changed without matching entries.

CI runs `gofmt`, `go vet` and the full suite with `-race` against a Postgres 16 service container.

## Layout

```
cmd/server/          HTTP server, config, graceful shutdown
internal/ledger/     domain + Postgres transaction logic (the interesting part)
internal/api/        REST handlers, error mapping, request logging
internal/db/         connection pool + embedded SQL migrations (advisory-locked)
internal/testutil/   per-test isolated schema
```

## Not in scope (yet)

- Multi-leg transfers, such as splitting a payment into merchant, fee and tax legs
- Holds and authorisations (two-phase capture)
- Outbox events for downstream consumers such as Kafka
- Partitioning `entries` by time
- Recording rejected attempts for audit
