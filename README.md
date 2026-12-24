# Stocky Backend

Backend for Stocky, a rewards service where users receive shares of Indian stocks. When a user gets a reward, Stocky buys the shares on the exchange and pays brokerage, taxes and regulatory fees. Users always get the full share quantity. The fees are tracked internally in a double-entry ledger.

Every hour a job refreshes hypothetical market prices and updates the INR value of user holdings.

Stack: Go 1.25, Gin, logrus, PostgreSQL (database name `assignment`).

## Quick start

### Docker Compose

```bash
docker compose up -d --build
curl http://localhost:8080/healthz

# optional demo data (users, rewards, historical prices)
docker compose run --rm --entrypoint /app/seed api -reset
```

API runs on `http://localhost:8080`. Postgres is exposed on `localhost:5432` with user/password `postgres`/`postgres`.

### Local Go + PostgreSQL

Create a PostgreSQL database named `assignment`, then:

```bash
go run ./cmd/server
```

Migrations run automatically on startup. `.env` contains local defaults. To load demo data:

```bash
go run ./cmd/seed -reset
```

`-reset` drops the public schema before re-running migrations, so only use it locally.

This was built and tested with PostgreSQL 16. Demo user IDs after seeding:

- Alice: `11111111-1111-4111-8111-111111111111`
- Bob: `22222222-2222-4222-8222-222222222222`

## Configuration

Settings come from environment variables; `.env` is loaded if present and real env vars take priority.

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8080` | HTTP port |
| `GIN_MODE` | `release` | Gin mode |
| `DATABASE_URL` | `postgres://postgres:postgres@localhost:5432/assignment?sslmode=disable` | PostgreSQL DSN |
| `LOG_LEVEL` | `info` | logrus level |
| `LOG_FORMAT` | `text` | `text` or `json` |
| `API_KEY` | empty | When set, POST routes require `X-API-Key` |
| `PRICE_REFRESH_INTERVAL` | `1h` | Price refresh / valuation interval |
| `PRICE_STALE_AFTER` | `2h` | Age after which a price is treated as stale |
| `PRICE_PROVIDER_TIMEOUT` | `5s` | Timeout per provider attempt |
| `PRICE_FAILURE_RATE` | `0` | 0-1, simulate provider failures |

`.env` is committed because it only contains local values and the assignment asks for it.

## API

Full request/response details and error codes are in [docs/API_SPEC.md](docs/API_SPEC.md).

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/healthz` | Health check with DB ping |
| `POST` | `/users` | Create a user |
| `POST` | `/reward` | Record a reward for a user |
| `GET` | `/today-stocks/{userId}` | Today's rewards (IST) with current value |
| `GET` | `/historical-inr/{userId}` | Value of rewards per past day, up to yesterday |
| `GET` | `/stats/{userId}` | Today's shares by symbol + portfolio value |
| `GET` | `/portfolio/{userId}` | Current net holdings per symbol |
| `POST` | `/rewards/{rewardId}/adjustments` | Claw back part or all of a reward |
| `POST` | `/admin/corporate-actions` | Record a split, merger or delisting |

Money and quantities are returned as decimal strings, never JSON numbers. INR uses 4 decimal places and share quantities use 6. Business days use IST (`Asia/Kolkata`).

### Example reward

```bash
curl -X POST http://localhost:8080/reward \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: alice-reliance-1' \
  -d '{
    "userId": "11111111-1111-4111-8111-111111111111",
    "stockSymbol": "RELIANCE",
    "quantity": "10"
  }'
```

Response (`201`):

```json
{
  "reward": {
    "id": "35fda764-4c90-4cec-aae2-2778aeb37874",
    "userId": "11111111-1111-4111-8111-111111111111",
    "stockSymbol": "RELIANCE",
    "quantity": "10.000000",
    "unitPriceInr": "3000.0000",
    "priceAsOf": "2026-12-24T03:23:28.264Z",
    "priceStale": false,
    "rewardedAt": "2026-12-24T03:23:47.1040157Z",
    "createdAt": "2026-12-24T03:23:47.104623Z",
    "idempotencyKey": "alice-reliance-1",
    "replayed": false
  },
  "ledger": {
    "costInr": "30000.0000",
    "fees": {
      "brokerageInr": "9.0000",
      "sttInr": "30.0000",
      "exchangeTxnChargesInr": "0.8910",
      "sebiTurnoverFeesInr": "0.0300",
      "stampDutyInr": "4.5000",
      "gstInr": "1.7858",
      "totalFeesInr": "46.2068"
    },
    "totalCashOutflowInr": "30046.2068"
  }
}
```

`Idempotency-Key` is required on `POST /reward` and on adjustments. Repeating a request with the same key and payload returns the original result with `replayed: true`. Reusing a key with different data returns `409 IDEMPOTENCY_KEY_REUSED`.

## Accounting

Each reward writes two journal transactions in the same DB transaction as the reward row:

| Transaction | Debit | Credit |
| --- | --- | --- |
| `reward_purchase` | `1100 Stock Inventory` (cost + units) and fee expense accounts `5000`-`5050` | `1000 INR Cash` (cost + fees) |
| `reward_grant` | `4000 Reward Expense` (cost) | `1100 Stock Inventory` (cost + units) |

Fees use a simplified Indian equity delivery-buy schedule: brokerage 0.03%, STT 0.10%, exchange 0.00297%, SEBI 0.0001%, stamp duty 0.015%, and GST 18% on brokerage + exchange + SEBI. Each component is rounded to 4 decimals before summing.

`ledger_entries` is append-only (blocked by a trigger), and a deferred constraint trigger checks that every transaction's debits equal its credits before commit.

See [docs/DATABASE_SCHEMA.md](docs/DATABASE_SCHEMA.md) for the tables, relationships and example journal entries.

## Edge cases

The main cases handled are duplicate requests, splits/mergers/delistings, rounding, price provider downtime and reward adjustments. Details and the scaling approach are in [docs/EDGE_CASES_AND_SCALING.md](docs/EDGE_CASES_AND_SCALING.md). Short version:

- Duplicate rewards are prevented with a required idempotency key, request hash and advisory locks.
- Corporate actions are stored as events. Positions are computed for a given date, so past reward rows and historical valuations are not rewritten.
- All calculations use decimals. Fee components are rounded before summing so journals balance.
- If prices are stale, existing holdings are still valued and flagged. New rewards need a fresh price; if the provider is down the API returns `503 PRICE_UNAVAILABLE` and writes nothing.
- Adjustments add negative lots instead of editing rewards. They cannot exceed the remaining units, and fees are not refunded.

## Project layout

```text
cmd/
  server/       HTTP server, scheduler and shutdown handling
  seed/         demo data seeder
internal/
  apierr/       error types and JSON error helpers
  config/       environment config
  db/           pgx pool, migrations, 001_init.sql
  fees/         fee calculation
  httpapi/      router, middleware, handlers, integration test
  portfolio/    position engine for splits/mergers
  pricing/      random price provider and hourly refresher
  service/      rewards, adjustments, corporate actions, reads
  timeutil/     IST date helpers
docs/           API spec, schema, edge cases/scaling
postman/        Postman collection and local environment
```

## Tests

Unit tests don't need a database:

```bash
go test ./internal/fees ./internal/timeutil ./internal/portfolio
```

Integration tests need a disposable PostgreSQL database because they truncate app tables:

```bash
docker compose exec db createdb -U postgres assignment_test

TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/assignment_test?sslmode=disable' \
  go test -count=1 ./...
```

On PowerShell:

```powershell
$env:TEST_DATABASE_URL = 'postgres://postgres:postgres@localhost:5432/assignment_test?sslmode=disable'
go test -count=1 ./...
```

The integration test covers reward creation and replays, concurrent duplicate requests, ledger invariants, today/historical/stats/portfolio output, adjustments, splits, mergers, delistings, stale prices and provider recovery.

## Postman

Import `postman/Stocky.postman_collection.json` and `postman/Stocky.local.postman_environment.json`, select the `Stocky Local` environment and run the collection. It also works with Newman:

```bash
npx newman run postman/Stocky.postman_collection.json \
  -e postman/Stocky.local.postman_environment.json
```

Corporate action requests are skipped unless `runCorporateActions=true` is set in the environment because they change seeded stocks.
