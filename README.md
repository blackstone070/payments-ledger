# Payments Ledger & Reconciliation Service

A Go service that takes Stripe payments (test mode), records every money movement in an immutable double-entry ledger, and proves that the ledger agrees with Stripe. It is built to stay correct when requests are retried, webhooks arrive twice or out of order, and processes crash halfway.

**[Try the live demo](https://payments-ledger-demo.onrender.com)**: lose, duplicate or forge a webhook and watch the books stay balanced. Stripe is simulated there. The first visit can take about a minute while the free server wakes up.

**Stack:** Go standard library HTTP, PostgreSQL 16, `pgx`, `stripe-go`. No other direct dependencies.

## Design

```mermaid
flowchart LR
    Client -->|"POST /v1/payments<br/>Idempotency-Key"| API[Payments API]
    API -->|"same key"| Stripe
    API --> Keys[(idempotency_keys<br/>payments)]
    Stripe -->|signed webhooks| Hook[Webhook handler]
    Hook -->|1. store raw event| Events[(webhook_events)]
    Hook -->|"2. mark processed + post entry<br/>in one transaction"| Ledger[(journal_entries<br/>ledger_lines)]
    Stripe -->|balance transactions| Rec[Reconcile job]
    Ledger --> Rec
    Rec --> Report[Report, exit code]
```

### Idempotent payments

A request **claims** its key in PostgreSQL and commits, calls Stripe with the same key, then stores the response and the payment in one transaction. No transaction is open during the Stripe call.

- **Crashes:** a claim is a 60-second lease. A retry after a crash takes over and gets the original PaymentIntent from Stripe.
- **Unknown outcomes** (timeout, Stripe outage) are never stored as the answer. The client gets a `503` and retries with the same key. Definite rejections are stored and replayed.
- **Conflicts:** the same key with a different payload, or while the first request is running, returns `409`.

### Webhooks applied exactly once

Delivery is at least once, so processing must be idempotent. The raw event is stored first. Then one transaction marks it processed, updates the payment and posts the journal entry. Any failure rolls all of it back and returns `500`, so Stripe sends the event again. Duplicates are stopped by event ID, and again by business fact (`payment:pi_...`), because Stripe can create two events for one fact.

### Double-entry ledger

| Event | Debit | Credit |
|---|---|---|
| `payment_intent.succeeded` | `customer_clearing` gross | `revenue` gross |
| `charge.succeeded` or `charge.updated`, once settled | `platform_cash` net, `stripe_fees` fee | `customer_clearing` gross |
| `charge.refunded` | `refunds_expense` | `platform_cash` |

Amounts are `BIGINT` in the smallest currency unit; debits are positive, credits negative. Go checks that every entry sums to zero, and a PostgreSQL trigger checks again at commit. Other triggers reject `UPDATE`, `DELETE` and `TRUNCATE`.

### Decisions and trade-offs

| Decision | Alternative | Why, and what it costs |
|---|---|---|
| Independent entries that meet in `customer_clearing` | Buffer out-of-order events | Any order gives the same result, with no queue to manage. Balances are incomplete until all events arrive, and the clearing account shows by how much. |
| Pessimistic locks (row lock on keys and events, advisory lock per charge for refunds) | Optimistic versions with retries | Conflicts are duplicates of the same item, so waiting briefly is simpler than retrying. Unrelated payments never block each other. |
| Balances summed from immutable lines | A mutable balance column | Full audit trail, no lost updates, no drift between balance and history. Reads cost more; at scale, add periodic snapshots. |
| Refunds posted as the difference from the running total | One entry per event amount | Stripe reports running totals, so late or repeated events cannot count twice. |
| Process the event inside the request | Acknowledge, then use a queue | Stripe's retries replace a queue and a worker. Throughput is limited by database and Stripe latency. |
| Fetch the fee from Stripe before the transaction | Compute it | Webhooks contain only a balance transaction ID, and fees vary by card and country. |

### Reconciliation

`cmd/reconcile` compares the ledger with Stripe's balance transactions for a time window. Charges are matched by ID on gross, fee and net; refunds by total per charge. It reports `missing_locally`, `missing_in_stripe`, `amount_mismatch`, and `payment_not_cleared` (one half of a payment never arrived).

**Drift:** recent webhooks may still be on their way, so the last five minutes are skipped by default. Entries carry Stripe's time, and both sides are looked up by ID as well as by time, so late delivery and window edges cause no false alarms. The job reports and never corrects: a fix should be a deliberate new entry.

### Limits

- A charge that Stripe converts to another currency is not settled in the ledger. Its event stays `pending` with an error.
- Disputes and failed refunds are not booked. Reconciliation reports them as `missing_locally`. Payouts are counted but not compared.
- The API has no authentication, so idempotency keys share one namespace.

## Fault-injection results

`make stress EVENTS=20000` sends signed webhooks over HTTP from 16 concurrent workers, in shuffled order, with 30% extra duplicates. For 5% of the events, PostgreSQL kills the connection during `COMMIT`. Failed deliveries are then retried. Every payment is compared with amounts computed separately from the code under test.

| | |
|---|---|
| `total_sent` | 27,313 |
| `unique_events` | 20,000 |
| `duplicates_ignored` | 6,000 |
| `crashes_recovered` | 1,313 |
| `out_of_order_handled` | 8,662 |
| `double_counted` | **0** |
| `lost` | **0** |
| `ledger_sum` | **0** |

Measured on a 12-thread Windows laptop with PostgreSQL 17 and a local fake of Stripe's API, at about 690 deliveries per second. Crash and out-of-order counts vary slightly between runs because of concurrency. A separate test delivers one six-event payment history in all 720 possible orders, with every event sent twice.

## Live demo

`cmd/demo` is a web page on top of the real API, webhook handler, ledger and reconciliation job. Visitors can pay and refund, deliver webhooks three times, in reverse or not at all, send a forged one, and reconcile. Only Stripe is simulated. Everyone shares the same data, which is erased at every start and after 2,000 actions.

- **Online:** [payments-ledger-demo.onrender.com](https://payments-ledger-demo.onrender.com), or [deploy your own copy to Render](https://render.com/deploy?repo=https://github.com/blackstone070/payments-ledger). `render.yaml` describes one free service with PostgreSQL in the same container, so it needs no keys and no database account. Free services sleep after 15 minutes without visitors, so the first visit after that is slow.
- **Locally:** `docker build -f deploy/demo/Dockerfile -t demo . && docker run --rm -p 8080:8080 demo`, then open http://localhost:8080.

## Run it

Requirements: Go 1.27+, Docker, the Stripe CLI, and a Stripe test-mode secret key. Live keys are refused.

1. Copy `.env.example` to `.env` and set `STRIPE_SECRET_KEY`.
2. Run `stripe login` once. Then start this and leave it running: `stripe listen --forward-to localhost:8080/webhooks/stripe`
3. Copy the `whsec_...` secret it prints to `STRIPE_WEBHOOK_SECRET` in `.env`.
4. Start PostgreSQL on port 5433: `docker compose up -d --wait`
5. Start the API, which also applies migrations: `go run ./cmd/server`

Create a payment in your Stripe account's own currency (PowerShell, then bash):

```powershell
Invoke-RestMethod -Method Post http://localhost:8080/v1/payments -Headers @{ "Idempotency-Key" = "order-1" } -ContentType "application/json" -Body '{"amount":1999,"currency":"usd"}'
```

```bash
curl -i http://localhost:8080/v1/payments -H 'Idempotency-Key: order-1' -d '{"amount":1999,"currency":"usd"}'
```

Pay it and refund part of it, using the returned `pi_...` ID:

```
stripe payment_intents confirm pi_... --payment-method pm_card_visa
stripe refunds create --payment-intent pi_... --amount 500
```

Show the balances and the proof that the ledger sums to zero, then reconcile with Stripe:

```
docker compose exec postgres psql -U ledger -c "TABLE trial_balance" -c "TABLE ledger_check"
go run ./cmd/reconcile -lag 0s
```

`reconcile` exits with 0 if everything matches, 1 if there are discrepancies, and 2 if it could not finish. See `-help` for the time window and `-json`. If a webhook failed locally, resend it with `stripe events resend evt_...`, because `stripe listen` forwards each event only once.

## Test it

No Stripe key is needed: the real SDK talks to an in-memory fake. Each test uses its own temporary schema in the Docker database. With `make`: `make test` and `make stress EVENTS=20000`. In PowerShell:

```powershell
$env:TEST_DATABASE_URL = "postgres://ledger:ledger@localhost:5433/ledger?sslmode=disable"
go test -count=1 ./...
go test ./internal/faultinject -v -count=1 -args -events=20000 -duplicates=30 -crashes=5
```

`make test` adds `-race`, which needs a C compiler on Windows. CI runs it on every push to `main` and every pull request, against PostgreSQL 16, and also builds and tries out the demo container.

## Layout

```
cmd/                        programs: server, reconcile, demo
internal/api                HTTP routing, validation, error mapping
internal/payments           idempotent payment workflow
internal/webhook            signature check, event processing
internal/ledger             journal entries and balance rules
internal/reconcile          comparison with Stripe, report
internal/store              SQL for the service, migration runner
internal/stripegw           all Stripe SDK calls
internal/faultinject        stress test
internal/demo               public demo: web page, simulated customer and Stripe
deploy/demo                 container for the public demo
internal/stripefake, testdb test support
migrations                  SQL files, embedded in the programs
```
