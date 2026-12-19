package demo

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

type accountBalance struct {
	Currency string `json:"currency"`
	Account  string `json:"account"`
	Debits   int64  `json:"debits"`
	Credits  int64  `json:"credits"`
	Balance  int64  `json:"balance"`
}

type paymentRow struct {
	ID       string `json:"id"`
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
	Status   string `json:"status"`
	Refunded int64  `json:"refunded"`
	Clearing int64  `json:"clearing"`
}

type entryRow struct {
	Ref      string    `json:"ref"`
	Currency string    `json:"currency"`
	Created  time.Time `json:"created_at"`
	Accounts []string  `json:"accounts"`
	Amounts  []int64   `json:"amounts"`
}

type totals struct {
	Payments          int   `json:"payments"`
	Events            int   `json:"events"`
	Entries           int   `json:"entries"`
	LedgerSum         int64 `json:"ledger_sum"`
	UnbalancedEntries int   `json:"unbalanced_entries"`
	LostWebhooks      int   `json:"lost_webhooks"`
}

type stateResponse struct {
	Totals   totals           `json:"totals"`
	Accounts []accountBalance `json:"accounts"`
	Payments []paymentRow     `json:"payments"`
	Entries  []entryRow       `json:"entries"`
}

func (d *Demo) state(w http.ResponseWriter, r *http.Request) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	s, err := d.readState(r.Context())
	d.reply(w, s, err)
}

// readState reads everything from one snapshot, so the numbers agree with each
// other even while other visitors are busy.
func (d *Demo) readState(ctx context.Context) (stateResponse, error) {
	var s stateResponse
	err := pgx.BeginTxFunc(ctx, d.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM payments),
			       (SELECT count(*) FROM webhook_events),
			       (SELECT count(*) FROM journal_entries),
			       (SELECT coalesce(sum(abs(ledger_sum)), 0)::bigint FROM ledger_check),
			       (SELECT coalesce(sum(unbalanced_entries), 0)::bigint FROM ledger_check)`,
		).Scan(&s.Totals.Payments, &s.Totals.Events, &s.Totals.Entries, &s.Totals.LedgerSum, &s.Totals.UnbalancedEntries)
		if err != nil {
			return fmt.Errorf("read totals: %w", err)
		}

		if s.Accounts, err = collect[accountBalance](ctx, tx, `
			SELECT currency, account, debits, credits, balance FROM trial_balance ORDER BY currency, account`); err != nil {
			return fmt.Errorf("read accounts: %w", err)
		}
		if s.Payments, err = collect[paymentRow](ctx, tx, `
			SELECT p.id, p.amount, p.currency, p.status,
			       coalesce(sum(l.amount) FILTER (WHERE l.account = 'refunds_expense'), 0)::bigint,
			       coalesce(sum(l.amount) FILTER (WHERE l.account = 'customer_clearing'), 0)::bigint
			FROM (SELECT * FROM payments ORDER BY created_at DESC, id DESC LIMIT 8) p
			LEFT JOIN journal_entries e ON e.payment_intent_id = p.id
			LEFT JOIN ledger_lines l ON l.entry_id = e.id
			GROUP BY p.id, p.amount, p.currency, p.status, p.created_at
			ORDER BY p.created_at DESC, p.id DESC`); err != nil {
			return fmt.Errorf("read payments: %w", err)
		}
		if s.Entries, err = collect[entryRow](ctx, tx, `
			SELECT e.external_ref, e.currency, e.created_at,
			       array_agg(l.account ORDER BY l.id), array_agg(l.amount ORDER BY l.id)
			FROM (SELECT * FROM journal_entries ORDER BY id DESC LIMIT 8) e
			JOIN ledger_lines l ON l.entry_id = e.id
			GROUP BY e.id, e.external_ref, e.currency, e.created_at
			ORDER BY e.id DESC`); err != nil {
			return fmt.Errorf("read entries: %w", err)
		}
		return nil
	})
	s.Totals.LostWebhooks = d.env.Load().sim.lostCount()
	return s, err
}

func collect[T any](ctx context.Context, tx pgx.Tx, sql string) ([]T, error) {
	rows, err := tx.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}
