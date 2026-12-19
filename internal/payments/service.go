package payments

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

const (
	// The lease must outlast the gateway call plus the final write. Otherwise a
	// healthy but slow request could be taken over. (That would still be safe,
	// because Stripe de-duplicates on the key, but it would be wasteful.)
	gatewayTimeout = 25 * time.Second
	storeTimeout   = 5 * time.Second
	leaseDuration  = 60 * time.Second
)

type Service struct {
	store   Store
	gateway Gateway
	log     *slog.Logger
}

func NewService(store Store, gateway Gateway, log *slog.Logger) *Service {
	return &Service{store: store, gateway: gateway, log: log}
}

// Create makes a payment at most once per idempotency key. The bool reports
// whether the response is a replay of an earlier one.
//
// The steps are: claim the key (committed), call Stripe, store the result
// (committed). No database transaction is open during the Stripe call. A crash
// between the steps leaves the key in_progress, and a retry after the lease
// expires sends the same key to Stripe, which returns the original
// PaymentIntent instead of creating a second one.
func (s *Service) Create(ctx context.Context, key string, req CreateRequest) (Response, bool, error) {
	hash, err := requestHash(req)
	if err != nil {
		return Response{}, false, err
	}
	claim, err := s.store.Claim(ctx, key, hash, leaseDuration)
	if err != nil {
		return Response{}, false, fmt.Errorf("claim idempotency key: %w", err)
	}
	if claim.Replay != nil {
		return *claim.Replay, true, nil
	}

	// From here on, finish the work even if the client disconnects: abandoning
	// a request already sent to Stripe would only leave the outcome unknown.
	ctx = context.WithoutCancel(ctx)

	gatewayCtx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	payment, err := s.gateway.CreatePayment(gatewayCtx, key, req)

	var rejected *RejectedError
	switch {
	case err == nil:
		body, err := json.Marshal(payment)
		if err != nil {
			return Response{}, false, fmt.Errorf("encode payment: %w", err)
		}
		resp := Response{StatusCode: http.StatusCreated, Body: body}
		return s.finish(ctx, key, claim.Attempt, StatusCompleted, resp, &payment)

	case errors.As(err, &rejected):
		resp := ErrorResponse(rejected.StatusCode, rejected.Code, rejected.Message)
		return s.finish(ctx, key, claim.Attempt, StatusFailed, resp, nil)

	default:
		// Timeout, network error or Stripe outage: the payment may or may not
		// exist. Never store this as the answer; let the client retry the key.
		releaseCtx, cancel := context.WithTimeout(ctx, storeTimeout)
		defer cancel()
		if releaseErr := s.store.Release(releaseCtx, key, claim.Attempt); releaseErr != nil {
			s.log.WarnContext(ctx, "could not release idempotency key; it will expire", "error", releaseErr)
		}
		return Response{}, false, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
}

func (s *Service) finish(ctx context.Context, key string, attempt int, status Status, resp Response, p *Payment) (Response, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	if err := s.store.Finish(ctx, key, attempt, status, resp, p); err != nil {
		// Do not report success that is not recorded. The client retries with
		// the same key and gets the same PaymentIntent.
		return Response{}, false, fmt.Errorf("%w: store result: %w", ErrUnavailable, err)
	}
	return resp, false, nil
}

// requestHash hashes the parsed request rather than the raw body, so changes in
// whitespace or field order do not look like a different payload. New fields
// must use omitempty, or a deploy would change the hash of existing requests.
func requestHash(req CreateRequest) ([]byte, error) {
	canonical, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	sum := sha256.Sum256(append([]byte("POST /v1/payments\n"), canonical...))
	return sum[:], nil
}

// ErrorResponse builds the JSON error format used by the whole API.
func ErrorResponse(statusCode int, code, message string) Response {
	type detail struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	// Marshalling a struct of plain strings cannot fail.
	body, _ := json.Marshal(struct {
		Error detail `json:"error"`
	}{detail{Code: code, Message: message}})
	return Response{StatusCode: statusCode, Body: body}
}
