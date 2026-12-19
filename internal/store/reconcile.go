package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/blackstone070/payments-ledger/internal/reconcile"
)

var _ reconcile.Ledger = (*Store)(nil)

func (s *Store) Settlements(ctx context.Context, from, to time.Time, ids []string) ([]reconcile.Settlement, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.balance_transaction_id, e.charge_id, e.payment_intent_id, e.currency,
		       coalesce(-sum(l.amount) FILTER (WHERE l.account = 'customer_clearing'), 0)::bigint,
		       coalesce(sum(l.amount) FILTER (WHERE l.account = 'stripe_fees'), 0)::bigint,
		       coalesce(sum(l.amount) FILTER (WHERE l.account = 'platform_cash'), 0)::bigint
		FROM journal_entries e JOIN ledger_lines l ON l.entry_id = e.id
		WHERE e.kind = 'settlement'
		  AND ((e.occurred_at >= $1 AND e.occurred_at < $2) OR e.balance_transaction_id = ANY($3))
		GROUP BY e.id
		ORDER BY e.id`, from, to, ids)
	if err != nil {
		return nil, fmt.Errorf("query settlements: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (reconcile.Settlement, error) {
		var r reconcile.Settlement
		err := row.Scan(&r.BalanceTransactionID, &r.ChargeID, &r.PaymentIntentID, &r.Currency,
			&r.Amounts.Gross, &r.Amounts.Fee, &r.Amounts.Net)
		return r, err
	})
}

func (s *Store) Refunds(ctx context.Context, from, to time.Time, chargeIDs []string) ([]reconcile.Refunded, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.charge_id, e.currency, sum(l.amount)::bigint
		FROM journal_entries e JOIN ledger_lines l ON l.entry_id = e.id
		WHERE e.kind = 'refund' AND l.account = 'refunds_expense'
		  AND (e.charge_id = ANY($3) OR e.charge_id IN (
		        SELECT charge_id FROM journal_entries
		        WHERE kind = 'refund' AND occurred_at >= $1 AND occurred_at < $2))
		GROUP BY e.charge_id, e.currency
		ORDER BY e.charge_id`, from, to, chargeIDs)
	if err != nil {
		return nil, fmt.Errorf("query refunds: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (reconcile.Refunded, error) {
		var r reconcile.Refunded
		err := row.Scan(&r.ChargeID, &r.Currency, &r.Total)
		return r, err
	})
}

func (s *Store) OpenPayments(ctx context.Context, from, to time.Time) ([]reconcile.OpenPayment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.payment_intent_id, e.currency, sum(l.amount)::bigint
		FROM journal_entries e JOIN ledger_lines l ON l.entry_id = e.id
		WHERE l.account = 'customer_clearing'
		  AND e.payment_intent_id IN (
		        SELECT payment_intent_id FROM journal_entries
		        WHERE occurred_at >= $1 AND occurred_at < $2)
		GROUP BY e.payment_intent_id, e.currency
		HAVING sum(l.amount) <> 0
		ORDER BY e.payment_intent_id`, from, to)
	if err != nil {
		return nil, fmt.Errorf("query open payments: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (reconcile.OpenPayment, error) {
		var r reconcile.OpenPayment
		err := row.Scan(&r.PaymentIntentID, &r.Currency, &r.Balance)
		return r, err
	})
}
