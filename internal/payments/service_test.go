package payments

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"
)

// stubStore records what the service asks for. The real rules for keys live in
// SQL and are tested against PostgreSQL in the store package.
type stubStore struct {
	claim     Claim
	claimErr  error
	finishErr error

	finished *finishCall
	released bool
}

type finishCall struct {
	status  Status
	resp    Response
	payment *Payment
}

func (s *stubStore) Claim(context.Context, string, []byte, time.Duration) (Claim, error) {
	return s.claim, s.claimErr
}

func (s *stubStore) Finish(ctx context.Context, _ string, _ int, status Status, resp Response, p *Payment) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.finished = &finishCall{status, resp, p}
	return s.finishErr
}

func (s *stubStore) Release(context.Context, string, int) error {
	s.released = true
	return nil
}

// gatewayFunc lets a plain function act as a Gateway.
type gatewayFunc func(ctx context.Context, key string, req CreateRequest) (Payment, error)

func (f gatewayFunc) CreatePayment(ctx context.Context, key string, req CreateRequest) (Payment, error) {
	return f(ctx, key, req)
}

var testRequest = CreateRequest{Amount: 1999, Currency: "usd"}

func succeed(context.Context, string, CreateRequest) (Payment, error) {
	return Payment{ID: "pi_1", Amount: 1999, Currency: "usd", Status: "requires_payment_method"}, nil
}

func newService(store Store, gateway gatewayFunc) *Service {
	return NewService(store, gateway, slog.New(slog.DiscardHandler))
}

func TestCreateStoresSuccess(t *testing.T) {
	store := &stubStore{claim: Claim{Attempt: 1}}
	resp, replayed, err := newService(store, succeed).Create(context.Background(), "k", testRequest)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusCreated || replayed {
		t.Errorf("got status %d, replayed %v", resp.StatusCode, replayed)
	}
	if store.finished == nil || store.finished.status != StatusCompleted || store.finished.payment == nil {
		t.Errorf("finished = %+v, want a completed payment", store.finished)
	}
}

func TestCreateReplaysWithoutCallingGateway(t *testing.T) {
	want := Response{StatusCode: 201, Body: []byte(`{"id":"pi_1"}`)}
	store := &stubStore{claim: Claim{Replay: &want}}
	gateway := func(context.Context, string, CreateRequest) (Payment, error) {
		t.Error("gateway called during a replay")
		return Payment{}, nil
	}
	got, replayed, err := newService(store, gateway).Create(context.Background(), "k", testRequest)
	if err != nil {
		t.Fatal(err)
	}
	if !replayed || got.StatusCode != want.StatusCode || !bytes.Equal(got.Body, want.Body) {
		t.Errorf("got %+v, replayed %v", got, replayed)
	}
}

func TestCreateStoresRejectionAsFailed(t *testing.T) {
	store := &stubStore{claim: Claim{Attempt: 1}}
	gateway := func(context.Context, string, CreateRequest) (Payment, error) {
		return Payment{}, &RejectedError{StatusCode: 400, Code: "amount_too_small", Message: "too small"}
	}
	resp, _, err := newService(store, gateway).Create(context.Background(), "k", testRequest)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 400 {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	if store.finished == nil || store.finished.status != StatusFailed || store.finished.payment != nil {
		t.Errorf("finished = %+v, want failed without a payment", store.finished)
	}
}

func TestCreateDoesNotStoreUnknownOutcome(t *testing.T) {
	store := &stubStore{claim: Claim{Attempt: 1}}
	gateway := func(context.Context, string, CreateRequest) (Payment, error) {
		return Payment{}, context.DeadlineExceeded
	}
	_, _, err := newService(store, gateway).Create(context.Background(), "k", testRequest)
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want it to wrap ErrUnavailable and the cause", err)
	}
	if store.finished != nil || !store.released {
		t.Errorf("finished = %+v, released = %v; want only a release", store.finished, store.released)
	}
}

func TestCreateReportsUnknownOutcomeWhenResultIsNotStored(t *testing.T) {
	store := &stubStore{claim: Claim{Attempt: 1}, finishErr: errors.New("connection lost")}
	_, _, err := newService(store, succeed).Create(context.Background(), "k", testRequest)
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

func TestCreateFinishesAfterClientDisconnects(t *testing.T) {
	ctx, disconnect := context.WithCancel(context.Background())
	store := &stubStore{claim: Claim{Attempt: 1}}
	gateway := func(gatewayCtx context.Context, key string, req CreateRequest) (Payment, error) {
		disconnect() // the client goes away while Stripe is working
		if err := gatewayCtx.Err(); err != nil {
			return Payment{}, err
		}
		return succeed(gatewayCtx, key, req)
	}
	if _, _, err := newService(store, gateway).Create(ctx, "k", testRequest); err != nil {
		t.Fatal(err)
	}
	if store.finished == nil {
		t.Error("result was not stored")
	}
}
