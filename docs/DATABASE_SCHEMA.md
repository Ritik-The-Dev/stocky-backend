# Database Schema

PostgreSQL database: `assignment`.

The schema lives in `internal/db/migrations/001_init.sql` and is embedded in the binary. It runs automatically on server/seed startup. Applied migrations are tracked in `schema_migrations`.

## Relationships

```mermaid
erDiagram
    users ||--o{ rewards : receives
    users ||--o{ portfolio_valuations : snapshots
    stocks ||--o{ rewards : "rewarded as"
    stocks ||--o{ stock_prices : "has prices"
    stocks ||--o{ corporate_actions : "subject of"
    stocks ||--o{ ledger_entries : "tagged with"
    rewards ||--o{ reward_adjustments : "adjusted by"
    rewards ||--o{ ledger_transactions : "accounted by"
    ledger_transactions ||--|{ ledger_entries : contains
    ledger_accounts ||--o{ ledger_entries : classifies
```

- A user has many reward events and valuation snapshots.
- Rewards, stock prices, corporate actions and ledger entries all reference `stocks(symbol)`.
- A reward can have many adjustments (negative lots) and ledger transactions.
- A ledger transaction has two or more ledger entries, and each entry belongs to an account from `ledger_accounts`.
- `corporate_actions.successor_symbol` references `stocks(symbol)` for the merger target.

## Tables

### `users`

| Column | Type | Notes |
| --- | --- | --- |
| `id` | UUID | PK, default `gen_random_uuid()` |
| `name` | TEXT | Not null |
| `email` | TEXT | Not null, unique, stored lower-case |
| `created_at` | TIMESTAMPTZ | Default `now()` |

### `stocks`

| Column | Type | Notes |
| --- | --- | --- |
| `symbol` | TEXT | PK, uppercase, 1-20 chars |
| `name` | TEXT | Not null |
| `status` | TEXT | `active`, `merged` or `delisted` |
| `status_changed_at` | TIMESTAMPTZ | Set when status changes |
| `created_at` | TIMESTAMPTZ | Default `now()` |

Seeded symbols: `RELIANCE`, `TCS`, `INFY`, `HDFCBANK`, `ICICIBANK`, `ITC`, `SBIN`, `BHARTIARTL`, `LT`, `WIPRO`. Merger successors are inserted automatically if they do not exist.

### `stock_prices`

| Column | Type | Notes |
| --- | --- | --- |
| `id` | BIGSERIAL | PK |
| `stock_symbol` | TEXT | FK to `stocks(symbol)` |
| `price_inr` | NUMERIC(18,4) | > 0 |
| `fetched_at` | TIMESTAMPTZ | Time the price was observed |
| `provider` | TEXT | Default `random`; seed rows use `seed-history` |
| `created_at` | TIMESTAMPTZ | Default `now()` |

Unique `(stock_symbol, fetched_at)`. Index `(stock_symbol, fetched_at DESC)` supports current price and "last price before date" queries. Rows are only inserted, never updated.

### `rewards`

| Column | Type | Notes |
| --- | --- | --- |
| `id` | UUID | PK |
| `user_id` | UUID | FK to `users(id)` |
| `stock_symbol` | TEXT | FK to `stocks(symbol)` |
| `quantity` | NUMERIC(18,6) | > 0 |
| `unit_price_inr` | NUMERIC(18,4) | > 0, purchase price snapshot |
| `unit_price_as_of` | TIMESTAMPTZ | `fetched_at` of the price snapshot |
| `rewarded_at` | TIMESTAMPTZ | Business time of the reward |
| `idempotency_key` | TEXT | Unique, 1-128 chars |
| `request_hash` | CHAR(64) | SHA-256 of the normalized request |
| `created_at` | TIMESTAMPTZ | Default `now()` |

Indexes on `(user_id, rewarded_at)` and `(stock_symbol)`.

### `reward_adjustments`

| Column | Type | Notes |
| --- | --- | --- |
| `id` | UUID | PK |
| `reward_id` | UUID | FK to `rewards(id)` |
| `quantity_delta` | NUMERIC(18,6) | Must be negative |
| `reason` | TEXT | Required |
| `idempotency_key` | TEXT | Unique, 1-128 chars |
| `request_hash` | CHAR(64) | SHA-256 of the normalized request |
| `created_at` | TIMESTAMPTZ | Default `now()` |

Adjustments are added as new rows. The original reward row is never modified.

### `corporate_actions`

| Column | Type | Notes |
| --- | --- | --- |
| `id` | UUID | PK |
| `stock_symbol` | TEXT | FK to `stocks(symbol)` |
| `action_type` | TEXT | `split`, `merger` or `delisting` |
| `ratio` | NUMERIC(18,6) | Required for split/merger, > 0, split ratio cannot be 1 |
| `successor_symbol` | TEXT | FK to `stocks(symbol)`, required for merger, must differ from source |
| `cash_per_share_inr` | NUMERIC(18,4) | Optional for merger; recorded only, not auto-posted |
| `effective_date` | DATE | Ex-date in IST |
| `notes` | TEXT | Optional |
| `created_at` | TIMESTAMPTZ | Default `now()` |

A table check enforces the allowed field combinations per action type. A unique index on `(stock_symbol, action_type, effective_date, COALESCE(successor_symbol, ''))` prevents duplicate postings.

### `ledger_accounts`

Seeded chart of accounts:

| Code | Name | Type | Normal balance |
| --- | --- | --- | --- |
| `1000` | INR Cash | asset | debit |
| `1100` | Stock Inventory (units tracked per symbol) | asset | debit |
| `4000` | Reward Expense | expense | debit |
| `5000` | Brokerage Expense | expense | debit |
| `5010` | Securities Transaction Tax (STT) Expense | expense | debit |
| `5020` | Exchange Transaction Charges Expense | expense | debit |
| `5030` | SEBI Turnover Fees Expense | expense | debit |
| `5040` | Stamp Duty Expense | expense | debit |
| `5050` | GST Expense | expense | debit |

### `ledger_transactions`

| Column | Type | Notes |
| --- | --- | --- |
| `id` | UUID | PK |
| `type` | TEXT | `reward_purchase`, `reward_grant`, `reward_adjustment`, `corporate_action` |
| `reward_id` | UUID | FK to `rewards(id)`, nullable |
| `reference_id` | UUID | Reward id or adjustment id |
| `idempotency_key` | TEXT | Unique; e.g. `reward:<key>:purchase`, `reward:<key>:grant`, `adjustment:<key>` |
| `description` | TEXT | Audit description |
| `occurred_at` | TIMESTAMPTZ | Default `now()` |
| `created_at` | TIMESTAMPTZ | Default `now()` |

### `ledger_entries`

| Column | Type | Notes |
| --- | --- | --- |
| `id` | BIGSERIAL | PK |
| `transaction_id` | UUID | FK to `ledger_transactions(id)` |
| `account_id` | SMALLINT | FK to `ledger_accounts(id)` |
| `entry_side` | TEXT | `debit` or `credit` |
| `amount_inr` | NUMERIC(18,4) | >= 0 |
| `stock_symbol` | TEXT | FK to `stocks(symbol)` |
| `quantity` | NUMERIC(18,6) | Positive magnitude on `1100` inventory lines, null otherwise |
| `created_at` | TIMESTAMPTZ | Default `now()` |

Indexes on `(transaction_id)` and `(account_id)`.

Triggers:

- `trg_ledger_entries_append_only` rejects UPDATE and DELETE on `ledger_entries`.
- `trg_ledger_entries_balanced` is a deferred constraint trigger that aborts the commit if debits and credits differ for a transaction.

Inventory units live on the `1100` lines. Debits add units and credits remove them, so net inventory units by symbol is `SUM(CASE WHEN entry_side = 'debit' THEN quantity ELSE -quantity END)` for account `1100`. Application-level user holdings are derived from rewards and adjustments through the position engine.

### `portfolio_valuations`

| Column | Type | Notes |
| --- | --- | --- |
| `id` | BIGSERIAL | PK |
| `user_id` | UUID | FK to `users(id)` |
| `total_value_inr` | NUMERIC(18,4) | >= 0 |
| `has_stale_prices` | BOOLEAN | Default false |
| `prices_complete` | BOOLEAN | Default true |
| `valued_at` | TIMESTAMPTZ | Snapshot time |
| `created_at` | TIMESTAMPTZ | Default `now()` |

Unique `(user_id, valued_at)`, index `(user_id, valued_at DESC)`. The hourly job writes one snapshot per user with rewards.

## Types and rounding

- INR amounts and prices use `NUMERIC(18,4)`. Quantities use `NUMERIC(18,6)`.
- Go uses `shopspring/decimal` with HALF_UP rounding.
- Numeric values are passed to pgx as text (`$1::text::numeric`) and read as text (`col::text`) to avoid float conversion.
- Date-only values are represented as UTC midnight of the IST calendar date. IST day boundaries are 18:30 UTC on the previous UTC day.

## Double-entry example

Reward: 10 RELIANCE at `3000.0000`.

Turnover is `30000.0000`. Fees:

| Component | Amount |
| --- | --- |
| Brokerage 0.03% | 9.0000 |
| STT 0.10% | 30.0000 |
| Exchange 0.00297% | 0.8910 |
| SEBI 0.0001% | 0.0300 |
| Stamp duty 0.015% | 4.5000 |
| GST 18% on brokerage + exchange + SEBI | 1.7858 |
| Total | 46.2068 |

Transaction 1: `reward_purchase` (`idempotency_key = reward:<key>:purchase`)

| Account | Side | Amount | Symbol | Qty |
| --- | --- | ---: | --- | ---: |
| 1100 Stock Inventory | debit | 30000.0000 | RELIANCE | 10.000000 |
| 5000 Brokerage Expense | debit | 9.0000 | RELIANCE | |
| 5010 STT Expense | debit | 30.0000 | RELIANCE | |
| 5020 Exchange Charges Expense | debit | 0.8910 | RELIANCE | |
| 5030 SEBI Turnover Fees Expense | debit | 0.0300 | RELIANCE | |
| 5040 Stamp Duty Expense | debit | 4.5000 | RELIANCE | |
| 5050 GST Expense | debit | 1.7858 | RELIANCE | |
| 1000 INR Cash | credit | 30046.2068 | RELIANCE | |

Zero fee components are skipped when they round to zero.

Transaction 2: `reward_grant` (`idempotency_key = reward:<key>:grant`)

| Account | Side | Amount | Symbol | Qty |
| --- | --- | ---: | --- | ---: |
| 4000 Reward Expense | debit | 30000.0000 | RELIANCE | |
| 1100 Stock Inventory | credit | 30000.0000 | RELIANCE | 10.000000 |

Both transactions are committed with the reward row.

### Clawback example

Claw back 4 of the 10 shares above. Remaining units = 10, remaining reward cost = `30000.0000`.

`reversedCost = 30000 * 4 / 10 = 12000.0000`. Fees stay as originally paid.

Transaction: `reward_adjustment` (`idempotency_key = adjustment:<key>`)

| Account | Side | Amount | Symbol | Qty |
| --- | --- | ---: | --- | ---: |
| 1100 Stock Inventory | debit | 12000.0000 | RELIANCE | 4.000000 |
| 4000 Reward Expense | credit | 12000.0000 | RELIANCE | |

A full clawback of whatever remains uses the exact remaining reward expense balance, so account `4000` ends at zero for that reward.

### Splits and mergers

The ledger keeps the original purchase cost. Corporate actions only change units and symbols in the read-time position engine, so after a 1:2 split the grant above still has cost `30000.0000` while `/portfolio` shows 20 shares. Cash consideration on mergers is stored in `corporate_actions` for manual settlement and is not posted to the ledger automatically.

## Index usage

| Query | Table / index |
| --- | --- |
| Current price | `stock_prices (stock_symbol, fetched_at DESC)` |
| Price at historical day end | `stock_prices (stock_symbol, fetched_at DESC)` |
| Idempotent replay lookup | unique `idempotency_key` indexes |
| User rewards in a date range | `rewards (user_id, rewarded_at)` |
| Adjustments for a reward | `reward_adjustments (reward_id)` |
| Ledger lines for a transaction | `ledger_entries (transaction_id)` |
| Valuation snapshots for a user | `portfolio_valuations (user_id, valued_at DESC)` |

`/historical-inr` loads the user's lots and all corporate actions once, then evaluates positions per activity day in memory.
