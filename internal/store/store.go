// Package store implements persistence on PostgreSQL.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/blackstone070/payments-ledger/internal/payments"
)

// Stripe may forget an idempotency key once it is 24 hours old. After that, a
// retry of an unfinished request could create a second PaymentIntent, so we
// stop a little earlier.
const maxRetryAge = 23 * time.Hour

type Store struct {
	pool *pgxpool.Pool
}

var _ payments.Store = (*Store)(nil)

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

func (s *Store) Claim(ctx context.Context, key string, requestHash []byte, lease time.Duration) (payments.Claim, error) {
	var claim payments.Claim
	// BeginFunc commits if the function returns nil and rolls back otherwise.
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The primary key decides which of several simultaneous first requests
		// wins. The losers wait here until the winner commits, then insert
		// nothing and continue below.
		tag, err := tx.Exec(ctx, `
			INSERT INTO idempotency_keys (key, request_hash, locked_until)
			VALUES ($1, $2, clock_timestamp() + $3::interval)
			ON CONFLICT (key) DO NOTHING`,
			key, requestHash, lease)
		if err != nil {
			return fmt.Errorf("insert key: %w", err)
		}
		if tag.RowsAffected() == 1 {
			claim = payments.Claim{Attempt: 1}
			return nil
		}

		// FOR UPDATE makes simultaneous retries decide one at a time, so only
		// one of them can take over an expired lease. Postgres's clock is used
		// throughout, so app servers need not agree on the time.
		var (
			sameRequest, leased, tooOld bool
			status                      payments.Status
			respStatus                  *int
			respBody                    []byte
		)
		err = tx.QueryRow(ctx, `
			SELECT request_hash = $2, status, response_status, response_body,
			       locked_until > clock_timestamp(),
			       created_at < clock_timestamp() - $3::interval
			FROM idempotency_keys
			WHERE key = $1
			FOR UPDATE`,
			key, requestHash, maxRetryAge,
		).Scan(&sameRequest, &status, &respStatus, &respBody, &leased, &tooOld)
		if err != nil {
			return fmt.Errorf("lock key: %w", err)
		}

		switch {
		case !sameRequest:
			return payments.ErrKeyReused
		case status != payments.StatusInProgress:
			// A CHECK constraint guarantees that finished keys have a response.
			claim = payments.Claim{Replay: &payments.Response{StatusCode: *respStatus, Body: respBody}}
			return nil
		case leased:
			return payments.ErrKeyBusy
		case tooOld:
			return payments.ErrKeyExpired
		}

		err = tx.QueryRow(ctx, `
			UPDATE idempotency_keys
			SET attempt = attempt + 1,
			    locked_until = clock_timestamp() + $2::interval,
			    updated_at = now()
			WHERE key = $1
			RETURNING attempt`,
			key, lease,
		).Scan(&claim.Attempt)
		if err != nil {
			return fmt.Errorf("take over key: %w", err)
		}
		return nil
	})
	if err != nil {
		return payments.Claim{}, err
	}
	return claim, nil
}

func (s *Store) Finish(ctx context.Context, key string, attempt int, status payments.Status, resp payments.Response, payment *payments.Payment) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE idempotency_keys
			SET status = $3, response_status = $4, response_body = $5, updated_at = now()
			WHERE key = $1 AND attempt = $2 AND status = 'in_progress'`,
			key, attempt, status, resp.StatusCode, resp.Body)
		if err != nil {
			return fmt.Errorf("finish key: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return payments.ErrLeaseLost
		}
		if payment == nil {
			return nil
		}
		// A webhook may have stored this payment first. Its status is newer than
		// ours, so only add the key.
		_, err = tx.Exec(ctx, `
			INSERT INTO payments (id, idempotency_key, amount, currency, status)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO UPDATE SET idempotency_key = EXCLUDED.idempotency_key`,
			payment.ID, key, payment.Amount, payment.Currency, payment.Status)
		if err != nil {
			return fmt.Errorf("insert payment: %w", err)
		}
		return nil
	})
}

func (s *Store) Release(ctx context.Context, key string, attempt int) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE idempotency_keys
		SET locked_until = clock_timestamp(), updated_at = now()
		WHERE key = $1 AND attempt = $2 AND status = 'in_progress'`,
		key, attempt)
	if err != nil {
		return fmt.Errorf("release key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return payments.ErrLeaseLost
	}
	return nil
}
