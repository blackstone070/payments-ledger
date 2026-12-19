-- When the event happened at Stripe, as opposed to created_at, when we recorded
-- it. Reconciliation needs Stripe's time: a webhook delivered hours late must
-- still fall into the window that Stripe's own records put it in.
ALTER TABLE journal_entries ADD COLUMN occurred_at TIMESTAMPTZ;

-- The one sanctioned exception to append-only: filling the new column for
-- existing rows. No amount is touched.
ALTER TABLE journal_entries DISABLE TRIGGER journal_entries_append_only;
UPDATE journal_entries e SET occurred_at = w.stripe_created_at
FROM webhook_events w WHERE w.stripe_event_id = e.stripe_event_id;
ALTER TABLE journal_entries ENABLE TRIGGER journal_entries_append_only;

ALTER TABLE journal_entries ALTER COLUMN occurred_at SET NOT NULL;
CREATE INDEX journal_entries_occurred ON journal_entries (occurred_at);
CREATE INDEX journal_entries_payment ON journal_entries (payment_intent_id);
CREATE INDEX journal_entries_balance_transaction ON journal_entries (balance_transaction_id);
