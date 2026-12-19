// Package api is the HTTP layer: routing, input validation, and mapping errors
// to status codes.
package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/blackstone070/payments-ledger/internal/payments"
)

// PaymentCreator is the part of payments.Service that this package needs.
type PaymentCreator interface {
	Create(ctx context.Context, key string, req payments.CreateRequest) (payments.Response, bool, error)
}

type Server struct {
	payments PaymentCreator
	ping     func(context.Context) error
	log      *slog.Logger
}

// NewHandler returns the service's HTTP handler. ping reports whether the
// database is reachable.
func NewHandler(creator PaymentCreator, stripeWebhook http.Handler, ping func(context.Context) error, log *slog.Logger) http.Handler {
	s := &Server{payments: creator, ping: ping, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("POST /v1/payments", s.createPayment)
	mux.Handle("POST /webhooks/stripe", stripeWebhook)
	return mux
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.ping(ctx); err != nil {
		s.log.ErrorContext(ctx, "health check failed", "error", err)
		s.writeError(w, http.StatusServiceUnavailable, "database_unavailable", "The database is unreachable.")
		return
	}
	s.write(w, payments.Response{StatusCode: http.StatusOK, Body: []byte(`{"status":"ok"}`)})
}

func (s *Server) writeError(w http.ResponseWriter, status int, code, message string) {
	s.write(w, payments.ErrorResponse(status, code, message))
}

func (s *Server) write(w http.ResponseWriter, resp payments.Response) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(resp.Body); err != nil {
		s.log.Warn("write response", "error", err) // the client has gone away
	}
}
