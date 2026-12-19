package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/blackstone070/payments-ledger/internal/payments"
)

type creatorFunc func(context.Context, string, payments.CreateRequest) (payments.Response, bool, error)

func (f creatorFunc) Create(ctx context.Context, key string, req payments.CreateRequest) (payments.Response, bool, error) {
	return f(ctx, key, req)
}

func TestInvalidRequestsNeverReachTheService(t *testing.T) {
	creator := creatorFunc(func(context.Context, string, payments.CreateRequest) (payments.Response, bool, error) {
		t.Error("service called for an invalid request")
		return payments.Response{StatusCode: 201}, false, nil
	})
	handler := NewHandler(creator, http.NotFoundHandler(), nil, slog.New(slog.DiscardHandler))

	const valid = `{"amount":1999,"currency":"usd"}`
	tests := []struct{ name, key, body, wantCode string }{
		{"missing key", "", valid, "invalid_idempotency_key"},
		{"key with space", "a b", valid, "invalid_idempotency_key"},
		{"key too long", strings.Repeat("k", 256), valid, "invalid_idempotency_key"},
		{"empty body", "k", "", "invalid_request"},
		{"malformed JSON", "k", `{"amount":`, "invalid_request"},
		{"two objects", "k", valid + valid, "invalid_request"},
		{"unknown field", "k", `{"ammount":1999,"currency":"usd"}`, "invalid_request"},
		{"fractional amount", "k", `{"amount":19.99,"currency":"usd"}`, "invalid_request"},
		{"zero amount", "k", `{"amount":0,"currency":"usd"}`, "invalid_request"},
		{"negative amount", "k", `{"amount":-5,"currency":"usd"}`, "invalid_request"},
		{"amount too large", "k", `{"amount":100000000,"currency":"usd"}`, "invalid_request"},
		{"bad currency", "k", `{"amount":1999,"currency":"dollars"}`, "invalid_request"},
		{"body too large", "k", `{"amount":1,"currency":"usd","description":"` + strings.Repeat("x", maxBodyBytes) + `"}`, "invalid_request"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/payments", strings.NewReader(tt.body))
			if tt.key != "" {
				req.Header.Set("Idempotency-Key", tt.key)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tt.wantCode) {
				t.Errorf("got %d %s, want 400 %s", rec.Code, rec.Body, tt.wantCode)
			}
		})
	}
}
