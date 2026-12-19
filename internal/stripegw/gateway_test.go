package stripegw

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/blackstone070/payments-ledger/internal/payments"
	"github.com/blackstone070/payments-ledger/internal/stripefake"
	"github.com/blackstone070/payments-ledger/internal/webhook"
)

func newTestGateway(t *testing.T) (*Gateway, *stripefake.Server) {
	t.Helper()
	fake := stripefake.New()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return New("sk_test_fake", srv.URL), fake
}

func TestCreatePaymentSendsKeyAndParameters(t *testing.T) {
	gateway, fake := newTestGateway(t)
	got, err := gateway.CreatePayment(context.Background(), "order-42",
		payments.CreateRequest{Amount: 1999, Currency: "usd", Description: "Book"})
	if err != nil {
		t.Fatal(err)
	}
	want := payments.Payment{
		ID: "pi_fake_1", Amount: 1999, Currency: "usd",
		Status: "requires_payment_method", ClientSecret: "pi_fake_1_secret_fake",
	}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}

	requests := fake.Requests()
	if len(requests) != 1 {
		t.Fatalf("Stripe received %d requests, want 1", len(requests))
	}
	if requests[0].IdempotencyKey != "order-42" {
		t.Errorf("Idempotency-Key = %q", requests[0].IdempotencyKey)
	}
	for field, want := range map[string]string{
		"amount": "1999", "currency": "usd", "description": "Book",
		"automatic_payment_methods[enabled]": "true",
	} {
		if got := requests[0].Form.Get(field); got != want {
			t.Errorf("%s = %q, want %q", field, got, want)
		}
	}
}

func TestOnlyDefinitiveErrorsAreRejections(t *testing.T) {
	tests := []struct {
		name     string
		failure  stripefake.Failure
		wantCode string // empty means the outcome must count as unknown
	}{
		{"invalid request", stripefake.Failure{StatusCode: 400, Type: "invalid_request_error", Code: "amount_too_small"}, "amount_too_small"},
		{"no code falls back to type", stripefake.Failure{StatusCode: 400, Type: "invalid_request_error"}, "invalid_request_error"},
		{"card declined", stripefake.Failure{StatusCode: 402, Type: "card_error", Code: "card_declined"}, "card_declined"},
		{"bad API key", stripefake.Failure{StatusCode: 401, Type: "invalid_request_error"}, ""},
		{"same key in flight", stripefake.Failure{StatusCode: 409, Type: "idempotency_error"}, ""},
		{"rate limited", stripefake.Failure{StatusCode: 429, Type: "invalid_request_error", Code: "rate_limit"}, ""},
		{"Stripe outage", stripefake.Failure{StatusCode: 500, Type: "api_error"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gateway, fake := newTestGateway(t)
			fake.FailNext(tt.failure)
			_, err := gateway.CreatePayment(context.Background(), "k", payments.CreateRequest{Amount: 1, Currency: "usd"})
			if err == nil {
				t.Fatal("expected an error")
			}
			var rejected *payments.RejectedError
			isRejected := errors.As(err, &rejected)
			if isRejected != (tt.wantCode != "") {
				t.Fatalf("rejected = %v for error %v", isRejected, err)
			}
			if isRejected && rejected.Code != tt.wantCode {
				t.Errorf("code = %q, want %q", rejected.Code, tt.wantCode)
			}
		})
	}
}

func TestBalanceTransaction(t *testing.T) {
	gateway, fake := newTestGateway(t)
	fake.AddBalanceTransaction(stripefake.BalanceTransaction{ID: "txn_1", Amount: 1999, Fee: 88, Net: 1911, Currency: "usd", Created: 1766000000})
	got, err := gateway.BalanceTransaction(context.Background(), "txn_1")
	if err != nil {
		t.Fatal(err)
	}
	want := webhook.BalanceTransaction{ID: "txn_1", Currency: "usd", Gross: 1999, Fee: 88, Net: 1911, Created: time.Unix(1766000000, 0)}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if _, err := gateway.BalanceTransaction(context.Background(), "txn_missing"); err == nil {
		t.Error("expected an error for an unknown ID")
	}
}
