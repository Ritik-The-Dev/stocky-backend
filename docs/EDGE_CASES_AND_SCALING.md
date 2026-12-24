# Edge Cases and Scaling

Notes on the edge cases from the assignment and how the implementation handles them.

## Duplicate rewards and replay attacks

`POST /reward` and `POST /rewards/{rewardId}/adjustments` require an `Idempotency-Key` header (or `idempotencyKey` in the body).

- The normalized request payload is hashed with SHA-256 and stored as `request_hash`. Normalization includes upper-casing the symbol, formatting quantity to 6 decimals and converting `rewardedAt` to UTC.
- Same key and same hash: returns `200` with the stored reward and `replayed: true`. No new rows are written.
- Same key and different hash: returns `409 IDEMPOTENCY_KEY_REUSED`.
- Concurrent requests with the same key are serialized with `pg_advisory_xact_lock` on the key. The first request inserts, the others replay it.
- The unique index on `idempotency_key` in `rewards`, `reward_adjustments` and `ledger_transactions` prevents duplicates even if application locking fails.
- Failed requests (validation errors, 503 from the price provider) write nothing, so the key is not consumed.

Keys are kept with the business rows. At high write volume, completed keys could move to a separate table with a TTL while the unique constraints stay on the business rows as a safety net.

## Splits, mergers and delistings

Corporate actions are added to `corporate_actions` with an `effective_date`. Rewards and adjustments stay immutable. The engine in `internal/portfolio/engine.go` builds positions for any date:

1. Sort actions by effective date and creation order.
2. For each lot (reward or adjustment) with date <= `asOf`:
   - For each action on the lot's current symbol where `lot.date < action.effective_date <= asOf`:
     - split: `qty = qty * ratio`
     - merger: `qty = qty * ratio`, symbol becomes `successor_symbol`
3. Sum quantities per symbol and round to 6 decimals.

What this means in practice:

- A split only applies to lots created before the ex-date. A reward granted on the ex-date is already post-split.
- Reverse splits work the same way because `ratio` can be less than 1.
- Merger successors are resolved in date order, so a split on the successor after a merger also applies.
- Delisting does not change units. The holding stays in `/portfolio` with status `delisted` and is valued at its last price.
- New rewards for the old symbol are rejected with `422 STOCK_NOT_TRADABLE` from the effective date. Reward creation checks both `stocks.status` and `corporate_actions`, so a future-dated action takes effect on its date without a separate job.
- Historical values are computed per day. A split on 24 Dec does not change the value reported for 23 Dec.
- Adjustments use the same engine as of today, so clawbacks after a split use the post-split quantity.
- Cash consideration in mergers is stored in `cash_per_share_inr` for manual settlement. It is not posted to the ledger automatically, and fractional cash-in-lieu is not modelled.
- Duplicate corporate actions hit a unique index and return `409 CORPORATE_ACTION_EXISTS`.

## Rounding and decimals

- Amounts use `NUMERIC(18,4)`, quantities and ratios use `NUMERIC(18,6)`. Go code uses `shopspring/decimal`; no floats are used for money or units.
- Request quantities with more than 6 decimals are rejected instead of rounded.
- Each fee component is rounded HALF_UP to 4 decimals first. GST is computed from the rounded brokerage, exchange and SEBI amounts. The total fee is the sum of the rounded components, and the cash credit uses that same total. Debits and credits match exactly.
- Reward cost is `round4(quantity * unitPrice)`.
- Valuations round each holding to 4 decimals and sum the rounded values.
- Partial clawbacks reverse `round4(remainingCost * quantity / remainingQty)`. A clawback of all remaining units reverses the exact remaining cost, so partial clawbacks followed by a final clawback cannot leave a small residual balance in account `4000`.
- The deferred balance trigger on `ledger_entries` rejects a commit if any transaction does not balance.

The fee rates are a simplified delivery-buy schedule and live in `internal/fees`: brokerage 0.03%, STT 0.10%, exchange charges 0.00297%, SEBI fees 0.0001%, stamp duty 0.015%, GST 18% on brokerage + exchange + SEBI. There is no minimum brokerage and no DP charge.

## Price API downtime and stale prices

- `stock_prices` stores an append-only history. The latest row per symbol is the current price.
- The server runs a refresh cycle at startup and then every `PRICE_REFRESH_INTERVAL` (default 1h), aligned to the interval. Each cycle refreshes prices and writes one `portfolio_valuations` row per user with rewards.
- Only one process refreshes at a time using `pg_try_advisory_lock`. If another replica holds the lock, the cycle is skipped. The unique `(stock_symbol, fetched_at)` constraint also makes duplicate inserts harmless.
- Each symbol is fetched with 2 attempts and a per-attempt timeout. A failed symbol does not block the others; its previous price stays in place.
- A price is stale when `now - fetched_at > PRICE_STALE_AFTER` (default 2h).
- Existing holdings are still valued at the latest known price and flagged with `priceStale` / `hasStalePrices`. If a symbol has no price at all, its price fields are `null` and `pricesComplete` is `false`.
- New rewards require a fresh price. If the stored price is stale, the service calls the provider on demand. If that fails, it returns `503 PRICE_UNAVAILABLE` and writes nothing.
- `/historical-inr` uses the last price before the end of each day. If that price is from an earlier day (weekend or holiday), `priceFallback` is true.
- During an outage, valuation snapshots are still written from the last known prices with `has_stale_prices = true`.

A real provider would need a circuit breaker, rate limits and backoff. The current `RandomProvider` supports `PRICE_FAILURE_RATE` to simulate failures locally.

## Adjustments and refunds

- `reward_adjustments` stores negative `quantity_delta` rows linked to the reward. The reward itself is not edited.
- Remaining quantity is calculated from the reward and its adjustment lots through the position engine as of today.
- A reward with nothing left returns `422 REWARD_FULLY_ADJUSTED`. Asking for more than what remains returns `422 ADJUSTMENT_EXCEEDS_REMAINING`.
- The reward row is locked with `SELECT ... FOR UPDATE` and the idempotency key with an advisory lock, so two concurrent clawbacks cannot overdraw the same reward.
- The reversal posts Dr `1100 Stock Inventory` / Cr `4000 Reward Expense` for the reversed cost. Fees paid at purchase are not refunded.
- `/portfolio` and `/stats.portfolio` reflect the reduced holdings. `/today-stocks` and `/stats.today` still show the gross reward events, since those report what was granted that day.
- Adjustments can only reduce a reward. A correction that needs to add shares should be recorded as a new reward.

## Other cases

- `rewardedAt` more than 5 minutes in the future or before 2000 returns `400 INVALID_REWARDED_AT`. Small clock skew is accepted.
- Back-dated rewards are allowed. They use the current fresh price for cost basis and are grouped by `rewardedAt` for historical reports.
- Late rewards inserted out of order work because positions and historical values are computed from lots at read time.
- All day boundaries use IST. `2026-12-23T20:00:00Z` is 01:30 IST on 24 Dec, so it belongs to 24 Dec.
- Quantities must be less than 10^12 to fit `NUMERIC(18,6)`. Values that round to zero cost return `422 VALUE_TOO_SMALL`.
- Empty results return empty arrays (`[]`), not `null`, and zero totals.
- Unknown routes and methods return JSON errors (`404 NOT_FOUND`, `405 METHOD_NOT_ALLOWED`).
- Requests have a 30s timeout (`504 REQUEST_TIMEOUT`). Shutdown on SIGINT/SIGTERM drains the HTTP server, stops the scheduler and closes the pool.

## Scaling

The API is stateless, so it can run behind a load balancer with multiple replicas. The only cross-replica coordination is PostgreSQL advisory locks for idempotency and price refresh.

### API and database

- Tune `pgxpool` size per replica and use PgBouncer in transaction pooling mode when there are many replicas. Keep the session-level refresh lock on a direct connection or move refresh to a dedicated worker.
- Add body size limits and rate limiting per API key/IP at the gateway.
- Read endpoints (`/stats`, `/portfolio`, `/today-stocks`, `/historical-inr`) can use read replicas or caching since values are advisory and price freshness is already reported.
- Put a cache in front of the latest price lookup. Prices change hourly, so a short TTL is enough.

### Price refresh and valuations

- Move the hourly refresh into a single worker or CronJob. The advisory lock and unique constraint already make concurrent runs safe.
- Fetch symbols in parallel with a bounded worker pool.
- For many users, recompute valuations in batches via a queue keyed by user id instead of in one cycle. `portfolio_valuations` can be partitioned by time.
- `stock_prices` is small for 10 symbols but can be partitioned by month or pruned to daily closes for larger symbol lists.

### Ledger and writes

- `ledger_entries` is append-only and can be range-partitioned by month.
- Keep the reward row, ledger postings and idempotency record in one transaction. Emit notifications, analytics and other side effects through an outbox after commit.
- At very high write rates, completed idempotency keys can move to a TTL table while the unique keys on business rows remain the final guard.
- Adjustments lock only the reward row, so unrelated rewards for the same user can still be processed concurrently.

### Read models

- `/portfolio`, `/stats` and `/historical-inr` currently rebuild positions from lots on each request. For users with very large histories, maintain a `user_positions` table updated on reward/adjustment and a `user_daily_values` table per activity day.
- Historical daily values can be precomputed on write and read with an indexed range scan. The current implementation can stay as the reference for tests.
- Partition `rewards`, `reward_adjustments` and `portfolio_valuations` by time when they grow large.

### Operations

- Add metrics for request latency, refresh failures per symbol, stale price count, idempotency replays/conflicts and pool saturation. Alert on missed refresh cycles.
- Rotate `API_KEY` or replace it with per-user auth. Restrict `/admin/corporate-actions` to internal callers or an admin role.
- Use a secret manager in production instead of `.env`, run migrations with a separate DB user, and keep ledger backups with point-in-time recovery.
