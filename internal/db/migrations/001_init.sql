-- 001_init.sql - schema for Stocky rewards, double-entry ledger and valuations.

CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- ---------------------------------------------------------------------------
-- Users & stocks
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS users (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name       TEXT        NOT NULL,
    email      TEXT        NOT NULL UNIQUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS stocks (
    symbol            TEXT PRIMARY KEY CHECK (symbol = upper(symbol) AND length(symbol) BETWEEN 1 AND 20),
    name              TEXT        NOT NULL,
    status            TEXT        NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'merged', 'delisted')),
    status_changed_at TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Hourly price snapshots produced by the hypothetical price provider.
CREATE TABLE IF NOT EXISTS stock_prices (
    id           BIGSERIAL PRIMARY KEY,
    stock_symbol TEXT           NOT NULL REFERENCES stocks (symbol),
    price_inr    NUMERIC(18, 4) NOT NULL CHECK (price_inr > 0),
    fetched_at   TIMESTAMPTZ    NOT NULL,
    provider     TEXT           NOT NULL DEFAULT 'random',
    created_at   TIMESTAMPTZ    NOT NULL DEFAULT now(),
    UNIQUE (stock_symbol, fetched_at)
);

CREATE INDEX IF NOT EXISTS idx_stock_prices_symbol_fetched_at
    ON stock_prices (stock_symbol, fetched_at DESC);

-- ---------------------------------------------------------------------------
-- Reward events & adjustments
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS rewards (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         UUID           NOT NULL REFERENCES users (id),
    stock_symbol    TEXT           NOT NULL REFERENCES stocks (symbol),
    quantity        NUMERIC(18, 6) NOT NULL CHECK (quantity > 0),
    unit_price_inr  NUMERIC(18, 4) NOT NULL CHECK (unit_price_inr > 0),
    unit_price_as_of TIMESTAMPTZ   NOT NULL,
    rewarded_at     TIMESTAMPTZ    NOT NULL,
    idempotency_key TEXT           NOT NULL UNIQUE CHECK (length(idempotency_key) BETWEEN 1 AND 128),
    request_hash    CHAR(64)       NOT NULL,
    created_at      TIMESTAMPTZ    NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_rewards_user_rewarded_at
    ON rewards (user_id, rewarded_at);
CREATE INDEX IF NOT EXISTS idx_rewards_stock_symbol
    ON rewards (stock_symbol);

-- Clawbacks / corrections. quantity_delta is negative (shares taken back).
CREATE TABLE IF NOT EXISTS reward_adjustments (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    reward_id       UUID           NOT NULL REFERENCES rewards (id),
    quantity_delta  NUMERIC(18, 6) NOT NULL CHECK (quantity_delta < 0),
    reason          TEXT           NOT NULL CHECK (length(reason) > 0),
    idempotency_key TEXT           NOT NULL UNIQUE CHECK (length(idempotency_key) BETWEEN 1 AND 128),
    request_hash    CHAR(64)       NOT NULL,
    created_at      TIMESTAMPTZ    NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_reward_adjustments_reward_id
    ON reward_adjustments (reward_id);

-- ---------------------------------------------------------------------------
-- Corporate actions (splits, mergers, delistings)
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS corporate_actions (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    stock_symbol       TEXT           NOT NULL REFERENCES stocks (symbol),
    action_type        TEXT           NOT NULL CHECK (action_type IN ('split', 'merger', 'delisting')),
    -- split: new units per old unit (2 = 1:2 split, 0.5 = 2:1 reverse split)
    -- merger: successor units per old unit
    ratio              NUMERIC(18, 6),
    successor_symbol   TEXT REFERENCES stocks (symbol),
    cash_per_share_inr NUMERIC(18, 4),
    effective_date     DATE           NOT NULL,
    notes              TEXT,
    created_at         TIMESTAMPTZ    NOT NULL DEFAULT now(),
    CHECK (
        (action_type = 'split' AND ratio IS NOT NULL AND ratio > 0 AND ratio <> 1 AND successor_symbol IS NULL)
        OR (action_type = 'merger' AND ratio IS NOT NULL AND ratio > 0 AND successor_symbol IS NOT NULL
            AND successor_symbol <> stock_symbol)
        OR (action_type = 'delisting' AND ratio IS NULL AND successor_symbol IS NULL)
    )
);

CREATE INDEX IF NOT EXISTS idx_corporate_actions_symbol_date
    ON corporate_actions (stock_symbol, effective_date);

-- The same action cannot be posted twice for the same symbol and ex-date.
CREATE UNIQUE INDEX IF NOT EXISTS uq_corporate_actions_symbol_type_date_successor
    ON corporate_actions (stock_symbol, action_type, effective_date, COALESCE(successor_symbol, ''));

-- ---------------------------------------------------------------------------
-- Double-entry ledger
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS ledger_accounts (
    id             SMALLSERIAL PRIMARY KEY,
    code           TEXT NOT NULL UNIQUE,
    name           TEXT NOT NULL,
    type           TEXT NOT NULL CHECK (type IN ('asset', 'liability', 'equity', 'expense', 'revenue')),
    normal_balance TEXT NOT NULL CHECK (normal_balance IN ('debit', 'credit')),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS ledger_transactions (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    type            TEXT        NOT NULL CHECK (type IN ('reward_purchase', 'reward_grant', 'reward_adjustment', 'corporate_action')),
    reward_id       UUID REFERENCES rewards (id),
    reference_id    UUID,
    idempotency_key TEXT        NOT NULL UNIQUE,
    description     TEXT        NOT NULL,
    occurred_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_ledger_transactions_reward_id
    ON ledger_transactions (reward_id);

CREATE TABLE IF NOT EXISTS ledger_entries (
    id             BIGSERIAL PRIMARY KEY,
    transaction_id UUID           NOT NULL REFERENCES ledger_transactions (id),
    account_id     SMALLINT       NOT NULL REFERENCES ledger_accounts (id),
    entry_side     TEXT           NOT NULL CHECK (entry_side IN ('debit', 'credit')),
    amount_inr     NUMERIC(18, 4) NOT NULL CHECK (amount_inr >= 0),
    -- Quantity is a positive magnitude on STOCK_INVENTORY lines.
    -- Debit adds units, credit removes units. Other lines leave quantity NULL.
    stock_symbol   TEXT           NOT NULL REFERENCES stocks (symbol),
    quantity       NUMERIC(18, 6) CHECK (quantity IS NULL OR quantity > 0),
    created_at     TIMESTAMPTZ    NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_ledger_entries_transaction_id
    ON ledger_entries (transaction_id);
CREATE INDEX IF NOT EXISTS idx_ledger_entries_account_id
    ON ledger_entries (account_id);

-- Journal entries are append-only: no UPDATE / DELETE once written.
CREATE OR REPLACE FUNCTION forbid_ledger_entry_mutation()
RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'ledger_entries is append-only' USING ERRCODE = 'restrict_violation';
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_ledger_entries_append_only ON ledger_entries;
CREATE TRIGGER trg_ledger_entries_append_only
    BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION forbid_ledger_entry_mutation();

-- Every ledger transaction must balance in INR: SUM(debits) = SUM(credits).
-- The constraint trigger is deferred, so a transaction can be written entry by entry.
CREATE OR REPLACE FUNCTION assert_ledger_transaction_balanced()
RETURNS TRIGGER AS $$
DECLARE
    v_tx            UUID;
    v_debit_total   NUMERIC(18, 4);
    v_credit_total  NUMERIC(18, 4);
BEGIN
    v_tx := COALESCE(NEW.transaction_id, OLD.transaction_id);

    SELECT COALESCE(SUM(amount_inr) FILTER (WHERE entry_side = 'debit'), 0),
           COALESCE(SUM(amount_inr) FILTER (WHERE entry_side = 'credit'), 0)
      INTO v_debit_total, v_credit_total
      FROM ledger_entries
     WHERE transaction_id = v_tx;

    IF v_debit_total <> v_credit_total THEN
        RAISE EXCEPTION 'unbalanced ledger transaction % (debit=%, credit=%)',
            v_tx, v_debit_total, v_credit_total
            USING ERRCODE = 'check_violation';
    END IF;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_ledger_entries_balanced ON ledger_entries;
CREATE CONSTRAINT TRIGGER trg_ledger_entries_balanced
    AFTER INSERT ON ledger_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION assert_ledger_transaction_balanced();

-- ---------------------------------------------------------------------------
-- Hourly portfolio valuation snapshots
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS portfolio_valuations (
    id                BIGSERIAL PRIMARY KEY,
    user_id           UUID           NOT NULL REFERENCES users (id),
    total_value_inr   NUMERIC(18, 4) NOT NULL CHECK (total_value_inr >= 0),
    has_stale_prices  BOOLEAN        NOT NULL DEFAULT FALSE,
    prices_complete   BOOLEAN        NOT NULL DEFAULT TRUE,
    valued_at         TIMESTAMPTZ    NOT NULL,
    created_at        TIMESTAMPTZ    NOT NULL DEFAULT now(),
    UNIQUE (user_id, valued_at)
);

CREATE INDEX IF NOT EXISTS idx_portfolio_valuations_user_valued_at
    ON portfolio_valuations (user_id, valued_at DESC);

-- ---------------------------------------------------------------------------
-- Reference data
-- ---------------------------------------------------------------------------

INSERT INTO ledger_accounts (code, name, type, normal_balance)
VALUES
    ('1000', 'INR Cash', 'asset', 'debit'),
    ('1100', 'Stock Inventory (units tracked per symbol)', 'asset', 'debit'),
    ('4000', 'Reward Expense', 'expense', 'debit'),
    ('5000', 'Brokerage Expense', 'expense', 'debit'),
    ('5010', 'Securities Transaction Tax (STT) Expense', 'expense', 'debit'),
    ('5020', 'Exchange Transaction Charges Expense', 'expense', 'debit'),
    ('5030', 'SEBI Turnover Fees Expense', 'expense', 'debit'),
    ('5040', 'Stamp Duty Expense', 'expense', 'debit'),
    ('5050', 'GST Expense', 'expense', 'debit')
ON CONFLICT (code) DO NOTHING;

INSERT INTO stocks (symbol, name)
VALUES
    ('RELIANCE', 'Reliance Industries Ltd'),
    ('TCS', 'Tata Consultancy Services Ltd'),
    ('INFY', 'Infosys Ltd'),
    ('HDFCBANK', 'HDFC Bank Ltd'),
    ('ICICIBANK', 'ICICI Bank Ltd'),
    ('ITC', 'ITC Ltd'),
    ('SBIN', 'State Bank of India'),
    ('BHARTIARTL', 'Bharti Airtel Ltd'),
    ('LT', 'Larsen & Toubro Ltd'),
    ('WIPRO', 'Wipro Ltd')
ON CONFLICT (symbol) DO NOTHING;
