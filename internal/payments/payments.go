// Package payments contains the payment-creation workflow and its idempotency
// rules. It knows nothing about SQL or the Stripe SDK: it declares the
// interfaces it needs, and other packages implement them.
package payments

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// CreateRequest is a validated request. Amount is in the smallest currency
// unit (cents, paise).
type CreateRequest struct {
	Amount      int64  `json:"amount"`
	Currency    string `json:"currency"`
	Description string `json:"description,omitempty"`
}

// Payment is the public representation of a PaymentIntent.
type Payment struct {
	ID           string `json:"id"`
	Amount       int64  `json:"amount"`
	Currency     string `json:"currency"`
	Status       string `json:"status"`
	ClientSecret string `json:"client_secret"`
}

// Response is an HTTP response that can be stored and replayed verbatim.
type Response struct {
	StatusCode int
	Body       []byte
}

type Status string

const (
	StatusInProgress Status = "in_progress" // claimed; the outcome is not known yet
	StatusCompleted  Status = "completed"   // succeeded; response stored
	StatusFailed     Status = "failed"      // definitively rejected; response stored
)

// Claim is the result of trying to take ownership of an idempotency key.
// Exactly one of these holds: Replay is set (the key is finished), or the
// caller now owns the key and must call Finish or Release with Attempt.
type Claim struct {
	Attempt int
	Replay  *Response
}

var (
	ErrKeyReused   = errors.New("idempotency key was used with a different request")
	ErrKeyBusy     = errors.New("a request with this idempotency key is in progress")
	ErrKeyExpired  = errors.New("unfinished idempotency key is too old to retry safely")
	ErrLeaseLost   = errors.New("idempotency key was taken over by another request")
	ErrUnavailable = errors.New("payment outcome is unknown")
)

// RejectedError is a definitive "no" from the gateway: sending the same request
// again would give the same answer. Any other gateway error is treated as
// having an unknown outcome.
type RejectedError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *RejectedError) Error() string {
	return fmt.Sprintf("payment rejected (%d %s): %s", e.StatusCode, e.Code, e.Message)
}

// Gateway creates payments at the payment provider. Implementations must pass
// idempotencyKey on, so that repeating a call returns the original payment.
type Gateway interface {
	CreatePayment(ctx context.Context, idempotencyKey string, req CreateRequest) (Payment, error)
}

// Store persists idempotency keys and payments.
type Store interface {
	// Claim takes ownership of key for the lease duration, or explains why not
	// with ErrKeyReused, ErrKeyBusy or ErrKeyExpired.
	Claim(ctx context.Context, key string, requestHash []byte, lease time.Duration) (Claim, error)

	// Finish stores the final response and, if payment is not nil, the payment
	// in the same transaction. It returns ErrLeaseLost if attempt is stale.
	Finish(ctx context.Context, key string, attempt int, status Status, resp Response, payment *Payment) error

	// Release ends the lease early so that a retry need not wait for it.
	Release(ctx context.Context, key string, attempt int) error
}
