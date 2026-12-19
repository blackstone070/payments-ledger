-- A webhook can arrive before our own API call has stored the payment, or for a
-- payment created elsewhere (such as `stripe trigger`), so the key is optional.
ALTER TABLE payments ALTER COLUMN idempotency_key DROP NOT NULL;

CREATE TABLE webhook_events (
    id                BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    stripe_event_id   TEXT        NOT NULL UNIQUE,
    type              TEXT        NOT NULL,
    payload           JSON        NOT NULL, -- JSON, not JSONB: keeps the original text
    status            TEXT        NOT NULL DEFAULT 'pending'
                                  CHECK (status IN ('pending', 'processed', 'ignored')),
    last_error        TEXT,
    stripe_created_at TIMESTAMPTZ NOT NULL,
    received_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    processed_at      TIMESTAMPTZ,
    CHECK ((status = 'pending') = (processed_at IS NULL))
);
CREATE INDEX webhook_events_pending ON webhook_events (received_at) WHERE status = 'pending';

CREATE TABLE accounts (
    code TEXT PRIMARY KEY,
    type TEXT NOT NULL CHECK (type IN ('asset', 'liability', 'revenue', 'expense'))
);
INSERT INTO accounts (code, type) VALUES
    ('platform_cash',     'asset'),   -- our balance at Stripe
    ('customer_clearing', 'asset'),   -- paid by customers, not settled by Stripe yet
    ('stripe_fees',       'expense'),
    ('refunds_expense',   'expense'),
    ('revenue',           'revenue');

CREATE TABLE journal_entries (
    id                     BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- Names the business fact, e.g. 'payment:pi_123'. Stripe can report one fact
    -- in two different events, which event-level de-duplication cannot catch.
    external_ref           TEXT        NOT NULL UNIQUE,
    kind                   TEXT        NOT NULL CHECK (kind IN ('payment', 'settlement', 'refund')),
    currency               TEXT        NOT NULL CHECK (currency ~ '^[a-z]{3}$'),
    payment_intent_id      TEXT        NOT NULL,
    charge_id              TEXT,
    balance_transaction_id TEXT,
    stripe_event_id        TEXT        NOT NULL REFERENCES webhook_events (stripe_event_id),
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX journal_entries_charge ON journal_entries (charge_id);

CREATE TABLE ledger_lines (
    id       BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    entry_id BIGINT NOT NULL REFERENCES journal_entries (id),
    account  TEXT   NOT NULL REFERENCES accounts (code),
    amount   BIGINT NOT NULL CHECK (amount <> 0) -- debit > 0, credit < 0
);
CREATE INDEX ledger_lines_entry ON ledger_lines (entry_id);

-- Second line of defence behind the application check: an unbalanced entry
-- cannot be committed. The trigger is deferred to commit time, because an entry
-- is necessarily unbalanced while its lines are being inserted one by one.
CREATE FUNCTION assert_entry_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    checked_id BIGINT;
    line_count BIGINT;
    total      NUMERIC;
BEGIN
    IF TG_TABLE_NAME = 'journal_entries' THEN
        checked_id := NEW.id;
    ELSE
        checked_id := NEW.entry_id;
    END IF;
    SELECT count(*), coalesce(sum(amount), 0) INTO line_count, total
    FROM ledger_lines WHERE entry_id = checked_id;
    IF line_count < 2 OR total <> 0 THEN
        RAISE EXCEPTION 'journal entry % is not balanced: % lines, sum %', checked_id, line_count, total;
    END IF;
    RETURN NULL;
END $$;

CREATE CONSTRAINT TRIGGER journal_entry_balanced AFTER INSERT ON journal_entries
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION assert_entry_balanced();
CREATE CONSTRAINT TRIGGER ledger_line_balanced AFTER INSERT ON ledger_lines
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION assert_entry_balanced();

-- Immutability: mistakes are corrected with a new entry, never by editing.
CREATE FUNCTION reject_ledger_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'the ledger is append-only: % on % is not allowed', TG_OP, TG_TABLE_NAME;
END $$;

CREATE TRIGGER journal_entries_append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON journal_entries
    FOR EACH STATEMENT EXECUTE FUNCTION reject_ledger_change();
CREATE TRIGGER ledger_lines_append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON ledger_lines
    FOR EACH STATEMENT EXECUTE FUNCTION reject_ledger_change();

-- Balance per account. Within each currency, the balances add up to zero.
CREATE VIEW trial_balance AS
SELECT e.currency,
       l.account,
       coalesce(sum(l.amount) FILTER (WHERE l.amount > 0), 0)::bigint  AS debits,
       coalesce(-sum(l.amount) FILTER (WHERE l.amount < 0), 0)::bigint AS credits,
       sum(l.amount)::bigint                                           AS balance
FROM ledger_lines l JOIN journal_entries e ON e.id = l.entry_id
GROUP BY e.currency, l.account;

-- The proof: one row per currency; ledger_sum and unbalanced_entries must be 0.
CREATE VIEW ledger_check AS
SELECT currency,
       count(*)                           AS entries,
       sum(entry_sum)::bigint             AS ledger_sum,
       count(*) FILTER (WHERE entry_sum <> 0) AS unbalanced_entries
FROM (
    SELECT e.id, e.currency, coalesce(sum(l.amount), 0) AS entry_sum
    FROM journal_entries e LEFT JOIN ledger_lines l ON l.entry_id = e.id
    GROUP BY e.id, e.currency
) per_entry
GROUP BY currency;
