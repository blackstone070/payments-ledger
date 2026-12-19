package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/blackstone070/payments-ledger/internal/ledger"
	"github.com/blackstone070/payments-ledger/internal/webhook"
)

var _ webhook.Store = (*Store)(nil)

func (s *Store) SaveEvent(ctx context.Context, event webhook.Event) (bool, error) {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO webhook_events (stripe_event_id, type, payload, stripe_created_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (stripe_event_id) DO NOTHING`,
		event.ID, event.Type, event.Payload, event.Created)
	if err != nil {
		return false, fmt.Errorf("insert event: %w", err)
	}
	var done bool
	err = s.pool.QueryRow(ctx, `
		SELECT status <> 'pending' FROM webhook_events WHERE stripe_event_id = $1`,
		event.ID).Scan(&done)
	if err != nil {
		return false, fmt.Errorf("read event: %w", err)
	}
	return done, nil
}

func (s *Store) ApplyEvent(ctx context.Context, eventID string, effects webhook.Effects) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Claim the event by marking it first. A concurrent duplicate waits on
		// this row, then finds it no longer pending and changes nothing. If
		// anything below fails, the mark is rolled back with everything else.
		status := "processed"
		if effects.Ignored {
			status = "ignored"
		}
		tag, err := tx.Exec(ctx, `
			UPDATE webhook_events
			SET status = $2, processed_at = now(), last_error = NULL
			WHERE stripe_event_id = $1 AND status = 'pending'`,
			eventID, status)
		if err != nil {
			return fmt.Errorf("mark event: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil
		}

		if effects.Payment != nil {
			if err := upsertPayment(ctx, tx, *effects.Payment); err != nil {
				return err
			}
		}
		if effects.Entry != nil {
			if err := postEntry(ctx, tx, eventID, *effects.Entry); err != nil {
				return err
			}
		}
		if effects.Refund != nil {
			if err := postRefund(ctx, tx, eventID, *effects.Refund); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) RecordFailure(ctx context.Context, eventID string, cause error) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE webhook_events SET last_error = $2
		WHERE stripe_event_id = $1 AND status = 'pending'`,
		eventID, cause.Error())
	if err != nil {
		return fmt.Errorf("record failure: %w", err)
	}
	return nil
}

// upsertPayment treats succeeded as final: a payment_failed event for an earlier
// attempt can arrive after the payment has succeeded.
func upsertPayment(ctx context.Context, tx pgx.Tx, p webhook.PaymentUpdate) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO payments (id, amount, currency, status)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO UPDATE SET status = EXCLUDED.status
		WHERE payments.status <> 'succeeded'`,
		p.ID, p.Amount, p.Currency, p.Status)
	if err != nil {
		return fmt.Errorf("upsert payment: %w", err)
	}
	return nil
}

// postEntry writes a balanced journal entry, or nothing if the same business
// fact has been posted before.
func postEntry(ctx context.Context, tx pgx.Tx, eventID string, e ledger.Entry) error {
	if err := e.Validate(); err != nil {
		return err
	}
	var entryID int64
	err := tx.QueryRow(ctx, `
		INSERT INTO journal_entries
			(external_ref, kind, currency, payment_intent_id, charge_id, balance_transaction_id, stripe_event_id, occurred_at)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), NULLIF($6, ''), $7, $8)
		ON CONFLICT (external_ref) DO NOTHING
		RETURNING id`,
		e.Ref, e.Kind, e.Currency, e.PaymentIntentID, e.ChargeID, e.BalanceTransactionID, eventID, e.OccurredAt,
	).Scan(&entryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // already posted
	}
	if err != nil {
		return fmt.Errorf("insert journal entry %s: %w", e.Ref, err)
	}
	for _, line := range e.Lines {
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_lines (entry_id, account, amount) VALUES ($1, $2, $3)`,
			entryID, line.Account, line.Amount); err != nil {
			return fmt.Errorf("insert ledger line for %s: %w", e.Ref, err)
		}
	}
	return nil
}

func postRefund(ctx context.Context, tx pgx.Tx, eventID string, r webhook.RefundTotal) error {
	// Two refund events for one charge must not both read the old total. There
	// may be no row to lock yet, hence an advisory lock on the charge ID. It is
	// released when the transaction ends.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, r.ChargeID); err != nil {
		return fmt.Errorf("lock charge: %w", err)
	}
	var posted int64
	err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(l.amount), 0)::bigint
		FROM ledger_lines l JOIN journal_entries e ON e.id = l.entry_id
		WHERE e.charge_id = $1 AND e.kind = $2 AND l.account = $3`,
		r.ChargeID, ledger.KindRefund, ledger.RefundsExpense).Scan(&posted)
	if err != nil {
		return fmt.Errorf("sum refunds: %w", err)
	}
	if r.Total <= posted {
		return nil // a later refund event arrived first and already covered this
	}
	return postEntry(ctx, tx, eventID,
		ledger.Refund(r.OccurredAt, r.PaymentIntentID, r.ChargeID, r.Currency, r.Total-posted, r.Total))
}
