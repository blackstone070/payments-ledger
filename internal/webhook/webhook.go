// Package webhook receives Stripe events, verifies and stores them, and turns
// each one into ledger and payment changes exactly once.
package webhook

import (
	"context"
	"time"

	"github.com/blackstone070/payments-ledger/internal/ledger"
)

// Event is a verified Stripe event.
type Event struct {
	ID      string
	Type    string
	Created time.Time
	Payload []byte // the raw body, stored as received
	Object  []byte // data.object: the PaymentIntent or Charge
}

// Effects is everything one event changes. Nil fields mean no change. Keeping it
// as plain data lets the store apply all of it in a single transaction.
type Effects struct {
	Ignored bool // the event is recorded but is not relevant to us
	Payment *PaymentUpdate
	Entry   *ledger.Entry
	Refund  *RefundTotal
}

type PaymentUpdate struct {
	ID       string
	Amount   int64
	Currency string
	Status   string
}

// RefundTotal is the cumulative refunded amount of a charge. The store posts the
// difference from what the ledger already contains, so a late event with a
// smaller total changes nothing.
type RefundTotal struct {
	PaymentIntentID string
	ChargeID        string
	Currency        string
	Total           int64
	OccurredAt      time.Time
}

// BalanceTransaction is Stripe's record of how a charge changed our balance.
type BalanceTransaction struct {
	ID       string
	Currency string
	Gross    int64
	Fee      int64
	Net      int64
	Created  time.Time
}

type Store interface {
	// SaveEvent stores the raw event if it is new. done reports whether the
	// event was already handled by an earlier delivery.
	SaveEvent(ctx context.Context, event Event) (done bool, err error)

	// ApplyEvent applies effects and marks the event as handled in one
	// transaction. It does nothing if the event has been handled already.
	ApplyEvent(ctx context.Context, eventID string, effects Effects) error

	// RecordFailure notes why a pending event could not be processed.
	RecordFailure(ctx context.Context, eventID string, cause error) error
}

type BalanceTransactionFetcher interface {
	BalanceTransaction(ctx context.Context, id string) (BalanceTransaction, error)
}
