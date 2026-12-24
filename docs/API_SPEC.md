# API Specification

Base URL: `http://localhost:8080`

All requests and responses use JSON. The Postman collection in `postman/` covers every endpoint.

## Common rules

- IDs are UUIDs.
- Money values are JSON strings with 4 decimals, e.g. `"30046.2068"`.
- Quantities and prices are JSON strings; quantities use 6 decimals, prices use 4.
- Timestamps are RFC 3339. Responses are in UTC.
- Business days use IST (`Asia/Kolkata`). Date filters are `YYYY-MM-DD`.
- Optional `X-Request-ID` header is echoed back; if missing the server generates one.
- `Idempotency-Key` header is required on `POST /reward` and `POST /rewards/{rewardId}/adjustments`. The same key can also be passed as `idempotencyKey` in the body. Header wins if both are present. Max 128 chars.
- If `API_KEY` is set in the environment, all POST routes require `X-API-Key: <value>`. When empty, the check is skipped.
- Errors always use the same shape:

```json
{
  "error": {
    "code": "IDEMPOTENCY_KEY_REUSED",
    "message": "this Idempotency-Key was already used with a different request payload"
  }
}
```

## Endpoints

| Method | Path | Description |
| --- | --- | --- |
| GET | `/healthz` | Health check |
| POST | `/users` | Create user |
| POST | `/reward` | Record a reward |
| GET | `/today-stocks/{userId}` | Today's rewarded stocks |
| GET | `/historical-inr/{userId}` | Past days' INR value |
| GET | `/stats/{userId}` | Today's totals and portfolio value |
| GET | `/portfolio/{userId}` | Current net holdings |
| POST | `/rewards/{rewardId}/adjustments` | Clawback / refund |
| POST | `/admin/corporate-actions` | Split, merger or delisting |

---

### GET /healthz

Checks the process and pings PostgreSQL.

`200 OK`

```json
{ "service": "stocky-backend", "status": "ok", "time": "2026-12-24T03:23:29.586189Z" }
```

`503 Service Unavailable` if the database is unreachable.

---

### POST /users

Request:

```json
{ "name": "Alice Sharma", "email": "Alice@Example.com" }
```

`name` is trimmed and must be 1-120 chars. `email` must be valid and is stored lower-cased.

`201 Created`

```json
{
  "id": "ee74935b-0c46-4903-9d48-17fe03af2ede",
  "name": "Alice Sharma",
  "email": "alice@example.com",
  "createdAt": "2026-12-24T03:23:47.35083Z"
}
```

Errors: `400 INVALID_NAME`, `400 INVALID_EMAIL`, `400 INVALID_REQUEST`, `409 EMAIL_EXISTS`, `401 UNAUTHORIZED`.

---

### POST /reward

Records that a user was rewarded a number of shares. The server prices the shares using the latest fresh market price, calculates fees, and writes the reward plus two ledger transactions (purchase and grant) in one DB transaction.

Headers:

- `Idempotency-Key` (required unless supplied in body)
- `Content-Type: application/json`
- `X-API-Key` when configured

Body:

| Field | Type | Required | Notes |
| --- | --- | --- | --- |
| `userId` | UUID string | yes | Must exist |
| `stockSymbol` | string | yes | Case-insensitive, must exist and be active |
| `quantity` | number or string | yes | Greater than 0, max 6 decimals, less than 10^12 |
| `rewardedAt` | RFC 3339 string | no | Defaults to now. Back-dating allowed. Cannot be more than 5 minutes in the future or before 2000-01-01. |
| `idempotencyKey` | string | no | Used only when header is missing |

```json
{
  "userId": "11111111-1111-4111-8111-111111111111",
  "stockSymbol": "RELIANCE",
  "quantity": "10"
}
```

Response: `201 Created` on first write, `200 OK` on an exact replay.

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

Notes:

- The purchase price is the latest stored price if it is no older than `PRICE_STALE_AFTER` (default 2h). Otherwise the service requests a new price from the provider. If that fails, the API returns `503 PRICE_UNAVAILABLE` and nothing is written.
- `costInr = round4(quantity * unitPriceInr)`.
- `totalCashOutflowInr = costInr + totalFeesInr`.
- Fees are each rounded to 4 decimals and then summed. Rates are in `internal/fees`.

Idempotency:

- Same key and same payload returns the original reward with `replayed: true`.
- Same key with a different payload returns `409 IDEMPOTENCY_KEY_REUSED`.
- Concurrent duplicates are serialized with an advisory lock; the unique index on `rewards.idempotency_key` is the fallback.
- Failed requests do not save the key.

Errors:

| Status | Code | When |
| --- | --- | --- |
| 400 | `IDEMPOTENCY_KEY_REQUIRED` | No key |
| 400 | `INVALID_IDEMPOTENCY_KEY` | Key too long |
| 400 | `INVALID_USER_ID` | Bad UUID |
| 400 | `INVALID_STOCK_SYMBOL` | Missing or bad symbol |
| 400 | `INVALID_QUANTITY` | Missing, zero, negative, too many decimals or too large |
| 400 | `INVALID_REWARDED_AT` | Bad timestamp or out of allowed range |
| 404 | `USER_NOT_FOUND` | Unknown user |
| 404 | `STOCK_NOT_FOUND` | Unknown stock |
| 409 | `IDEMPOTENCY_KEY_REUSED` | Key reused with different payload |
| 422 | `STOCK_NOT_TRADABLE` | Stock is merged/delisted or a corporate action is effective |
| 422 | `VALUE_TOO_SMALL` | Cost rounds to 0 |
| 503 | `PRICE_UNAVAILABLE` | No fresh price and provider failed |

---

### GET /today-stocks/{userId}

Returns reward events for the current IST day, plus per-symbol totals of today's rewards.

`200 OK`

```json
{
  "userId": "11111111-1111-4111-8111-111111111111",
  "date": "2026-12-24",
  "timezone": "Asia/Kolkata",
  "rewards": [
    {
      "rewardId": "35b365df-eb51-46e6-8a8c-bcae6509c4ed",
      "stockSymbol": "SBIN",
      "quantity": "20.000000",
      "unitPriceInr": "813.4707",
      "rewardedAt": "2026-12-24T03:13:15.205649Z",
      "currentPriceInr": "823.8684",
      "currentValueInr": "16477.3680",
      "priceAsOf": "2026-12-24T03:23:28.264Z",
      "priceStale": false
    }
  ],
  "totalsBySymbol": [
    { "stockSymbol": "SBIN", "totalQuantity": "20.000000" }
  ],
  "totalCurrentValueInr": "16477.3680",
  "pricesComplete": true,
  "hasStalePrices": false
}
```

- Rewards are ordered by `rewardedAt`, then creation order.
- This is a list of reward events, so clawed back rewards still appear here. `/portfolio` shows net holdings.
- If no price exists for a symbol, the price fields are `null` and `pricesComplete` is `false`.
- `priceStale` is true when the latest snapshot is older than `PRICE_STALE_AFTER`.

Errors: `400 INVALID_USER_ID`, `404 USER_NOT_FOUND`.

---

### GET /historical-inr/{userId}

For every past IST day on which the user received rewards, returns the value of that day's rewards at that day's last known price, and the value of all holdings at the end of the day.

Query params:

| Param | Format | Notes |
| --- | --- | --- |
| `from` | `YYYY-MM-DD` | Optional. Defaults to the user's earliest reward date. |
| `to` | `YYYY-MM-DD` | Optional. Defaults to yesterday and is clamped to yesterday. |

Valuation:

- For each activity day D, the price is the last snapshot with `fetched_at` before the end of D in IST.
- `priceFallback` is true when the snapshot used is from an earlier day (weekend/holiday).
- `valueInr = round4(dayQuantity * price)`.
- `cumulativeHoldingsValueInr` values all net holdings at the end of D using D's prices, including splits/mergers effective up to D.
- Today is not included.

`200 OK`

```json
{
  "userId": "11111111-1111-4111-8111-111111111111",
  "timezone": "Asia/Kolkata",
  "from": "2026-12-20",
  "to": "2026-12-23",
  "days": [
    {
      "date": "2026-12-21",
      "stocks": [
        {
          "stockSymbol": "ITC",
          "quantity": "100.000000",
          "priceInr": "488.5650",
          "priceAsOf": "2026-12-21T10:00:00Z",
          "priceFallback": false,
          "valueInr": "48856.5000"
        }
      ],
      "totalValueInr": "48856.5000",
      "cumulativeHoldingsValueInr": "239458.9650",
      "pricesComplete": true
    }
  ],
  "totalValueInr": "48856.5000"
}
```

Errors: `400 INVALID_USER_ID`, `400 INVALID_FROM_DATE`, `400 INVALID_TO_DATE`, `400 INVALID_DATE_RANGE`, `404 USER_NOT_FOUND`.

---

### GET /stats/{userId}

Returns today's total rewarded shares by symbol and the current value of the user's net portfolio.

`200 OK`

```json
{
  "userId": "11111111-1111-4111-8111-111111111111",
  "asOf": "2026-12-24T03:23:29.6331326Z",
  "timezone": "Asia/Kolkata",
  "today": {
    "date": "2026-12-24",
    "stocks": [
      { "stockSymbol": "INFY", "totalQuantity": "12.500000" },
      { "stockSymbol": "RELIANCE", "totalQuantity": "5.000000" }
    ],
    "rewardCount": 2,
    "totalCurrentValueInr": "53329.5530",
    "pricesComplete": true
  },
  "portfolio": {
    "totalCurrentValueInr": "325625.7638",
    "pricesComplete": true,
    "hasStalePrices": false,
    "oldestPriceAsOf": "2026-12-24T03:23:28.264Z",
    "newestPriceAsOf": "2026-12-24T03:23:28.264Z"
  }
}
```

`today.stocks` is gross rewards granted today. `portfolio` uses net holdings after adjustments and corporate actions.

Errors: `400 INVALID_USER_ID`, `404 USER_NOT_FOUND`.

---

### GET /portfolio/{userId}

Current net holdings per symbol with current valuation.

`200 OK`

```json
{
  "userId": "11111111-1111-4111-8111-111111111111",
  "asOf": "2026-12-24T03:23:29.6078557Z",
  "timezone": "Asia/Kolkata",
  "holdings": [
    {
      "stockSymbol": "RELIANCE",
      "stockName": "Reliance Industries Ltd",
      "status": "active",
      "quantity": "40.000000",
      "currentPriceInr": "2969.6770",
      "priceAsOf": "2026-12-24T03:23:28.264Z",
      "priceStale": false,
      "valueInr": "118787.0800"
    }
  ],
  "totalValueInr": "118787.0800",
  "pricesComplete": true,
  "hasStalePrices": false
}
```

- Only non-zero positions are returned, sorted by symbol.
- `status` can be `active`, `merged` or `delisted`.
- Delisted holdings stay visible and use the last known price.
- After a merger, the old symbol is replaced by the successor symbol.
- Price fields are `null` if the symbol has never had a price.

Errors: `400 INVALID_USER_ID`, `404 USER_NOT_FOUND`.

---

### POST /rewards/{rewardId}/adjustments

Claws back or refunds part or all of a reward. The adjustment is stored as a negative lot and reverses the proportional reward expense. Purchase fees are not reversed.

Headers: `Idempotency-Key` (or `idempotencyKey` in body), `Content-Type: application/json`, optional `X-API-Key`.

Body:

```json
{ "quantity": "4", "reason": "duplicate promo credit" }
```

`quantity` must be > 0, max 6 decimals. `reason` is required, 1-500 chars.

Response: `201 Created` on first write, `200 OK` on replay.

```json
{
  "adjustment": {
    "id": "2f0dc6a1-5d7e-4b1e-9a8b-0e0e6f6f4a11",
    "rewardId": "35fda764-4c90-4cec-aae2-2778aeb37874",
    "quantityDelta": "-4.000000",
    "reason": "duplicate promo credit",
    "createdAt": "2026-12-24T03:40:00.123456Z",
    "replayed": false
  },
  "ledger": {
    "reversedCostInr": "12000.0000",
    "remainingRewardQuantity": "6.000000"
  }
}
```

Behaviour:

- Remaining quantity is computed from the reward and all its adjustments, including splits/mergers up to today.
- Partial clawback: `reversedCost = round4(remainingCost * quantity / remainingQty)`.
- Full remaining clawback reverses exactly the remaining cost so the reward expense ends at zero.
- The ledger entry is Dr `1100 Stock Inventory` / Cr `4000 Reward Expense`.
- The reward row is locked with `FOR UPDATE`, and the idempotency key uses an advisory lock.

Errors: `400 IDEMPOTENCY_KEY_REQUIRED`, `400 INVALID_IDEMPOTENCY_KEY`, `400 INVALID_REWARD_ID`, `400 INVALID_QUANTITY`, `400 INVALID_REASON`, `404 REWARD_NOT_FOUND`, `409 IDEMPOTENCY_KEY_REUSED`, `422 REWARD_FULLY_ADJUSTED`, `422 ADJUSTMENT_EXCEEDS_REMAINING`.

---

### POST /admin/corporate-actions

Records a split, merger or delisting. Position changes are applied when positions are read, based on the effective date, so reward rows are never changed.

Body:

| Field | Required | Notes |
| --- | --- | --- |
| `stockSymbol` | yes | Existing stock |
| `actionType` | yes | `split`, `merger` or `delisting` |
| `ratio` | split/merger | Greater than 0, max 6 decimals. Split ratio cannot be 1. For merger it is successor units per old unit. |
| `successorSymbol` | merger | Must differ from `stockSymbol`. Created automatically if missing. |
| `cashPerShareInr` | no | Merger only. Recorded for manual settlement, not posted to the ledger. |
| `effectiveDate` | yes | `YYYY-MM-DD` ex-date in IST |
| `notes` | no | Max 1000 chars |

Examples:

```json
{ "stockSymbol": "TCS", "actionType": "split", "ratio": "2", "effectiveDate": "2026-12-24" }
```

```json
{
  "stockSymbol": "ITC",
  "actionType": "merger",
  "ratio": "0.5",
  "successorSymbol": "ITCNEW",
  "cashPerShareInr": "10",
  "effectiveDate": "2026-12-24"
}
```

```json
{ "stockSymbol": "WIPRO", "actionType": "delisting", "effectiveDate": "2026-12-24" }
```

Response (`201 Created`):

```json
{
  "id": "8f8a1d2e-6a52-4d0f-93c1-2f0f4a7b9c11",
  "stockSymbol": "ITC",
  "actionType": "merger",
  "ratio": "0.500000",
  "successorSymbol": "ITCNEW",
  "cashPerShareInr": "10.0000",
  "effectiveDate": "2026-12-24",
  "createdAt": "2026-12-24T03:50:00.000000Z"
}
```

Behaviour:

- **Split**: lots created before the effective date are multiplied by `ratio`. Lots created on or after the effective date are already post-split.
- **Merger**: lots of the old symbol created before the effective date become `qty * ratio` units of the successor. Later actions on the successor apply in date order.
- **Delisting**: no quantity change. Holdings remain visible with status `delisted`. New rewards for the symbol are rejected with `422 STOCK_NOT_TRADABLE` from the effective date.
- Duplicate action for the same symbol, type, effective date and successor returns `409 CORPORATE_ACTION_EXISTS`.

Errors: `400 INVALID_STOCK_SYMBOL`, `400 INVALID_ACTION_TYPE`, `400 INVALID_EFFECTIVE_DATE`, `400 INVALID_RATIO`, `400 INVALID_SUCCESSOR`, `400 INVALID_CASH_PER_SHARE`, `400 INVALID_DELISTING`, `400 INVALID_NOTES`, `404 STOCK_NOT_FOUND`, `409 CORPORATE_ACTION_EXISTS`, `422 STOCK_NOT_ACTIVE`, `422 SUCCESSOR_NOT_ACTIVE`.

---

## Error codes

| HTTP | Codes |
| --- | --- |
| 400 | `INVALID_REQUEST`, `INVALID_USER_ID`, `INVALID_STOCK_SYMBOL`, `INVALID_QUANTITY`, `INVALID_REWARDED_AT`, `IDEMPOTENCY_KEY_REQUIRED`, `INVALID_IDEMPOTENCY_KEY`, `INVALID_NAME`, `INVALID_EMAIL`, `INVALID_REWARD_ID`, `INVALID_REASON`, `INVALID_ACTION_TYPE`, `INVALID_RATIO`, `INVALID_SUCCESSOR`, `INVALID_CASH_PER_SHARE`, `INVALID_EFFECTIVE_DATE`, `INVALID_NOTES`, `INVALID_DELISTING`, `INVALID_FROM_DATE`, `INVALID_TO_DATE`, `INVALID_DATE_RANGE` |
| 401 | `UNAUTHORIZED` |
| 404 | `NOT_FOUND`, `USER_NOT_FOUND`, `STOCK_NOT_FOUND`, `REWARD_NOT_FOUND` |
| 405 | `METHOD_NOT_ALLOWED` |
| 409 | `EMAIL_EXISTS`, `IDEMPOTENCY_KEY_REUSED`, `CORPORATE_ACTION_EXISTS` |
| 422 | `STOCK_NOT_TRADABLE`, `VALUE_TOO_SMALL`, `STOCK_NOT_ACTIVE`, `SUCCESSOR_NOT_ACTIVE`, `REWARD_FULLY_ADJUSTED`, `ADJUSTMENT_EXCEEDS_REMAINING` |
| 499 | `REQUEST_CANCELED` |
| 500 | `INTERNAL_ERROR` |
| 503 | `PRICE_UNAVAILABLE` |
| 504 | `REQUEST_TIMEOUT` |

## cURL walkthrough

```bash
curl http://localhost:8080/healthz

curl -X POST http://localhost:8080/users \
  -H 'Content-Type: application/json' \
  -d '{"name":"Demo User","email":"demo@example.com"}'

curl -X POST http://localhost:8080/reward \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-reward-1' \
  -d '{"userId":"<USER_ID>","stockSymbol":"RELIANCE","quantity":"10"}'

curl http://localhost:8080/today-stocks/<USER_ID>
curl http://localhost:8080/stats/<USER_ID>
curl http://localhost:8080/portfolio/<USER_ID>
curl http://localhost:8080/historical-inr/<USER_ID>
```
