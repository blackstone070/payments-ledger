// Package stripefake is an in-memory HTTP stand-in for the part of Stripe's API
// that this project uses. The tests and the public demo point the real SDK at
// it, so they use real headers, encoding and error parsing without an API key.
package stripefake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync"
)

// Request is what the fake received for one PaymentIntent creation.
type Request struct {
	IdempotencyKey string
	Form           url.Values
}

// Failure describes how the next request should fail.
type Failure struct {
	StatusCode int
	Type       string
	Code       string
	Message    string
	// AfterCreate creates the PaymentIntent before failing, like a connection
	// that drops after Stripe has already done the work.
	AfterCreate bool
}

type Server struct {
	mu       sync.Mutex
	byKey    map[string]map[string]any
	requests []Request
	failures []Failure
	balances map[string]BalanceTransaction
	charges  map[string]Charge
}

// BalanceTransaction is one change of the Stripe balance.
type BalanceTransaction struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Amount   int64  `json:"amount"`
	Fee      int64  `json:"fee"`
	Net      int64  `json:"net"`
	Currency string `json:"currency"`
	Created  int64  `json:"created"`

	// ChargeID is the source of a charge. With RefundID, the source is a refund
	// of that charge.
	ChargeID string `json:"-"`
	RefundID string `json:"-"`
}

type Charge struct {
	ID              string `json:"id"`
	PaymentIntentID string `json:"payment_intent"`
	Currency        string `json:"currency"`
	AmountRefunded  int64  `json:"amount_refunded"`
}

func New() *Server {
	return &Server{
		byKey:    make(map[string]map[string]any),
		balances: make(map[string]BalanceTransaction),
		charges:  make(map[string]Charge),
	}
}

// AddBalanceTransaction adds bt, or replaces the one with the same ID.
func (s *Server) AddBalanceTransaction(bt BalanceTransaction) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.balances[bt.ID] = bt
}

// PutCharge adds c, or replaces the one with the same ID.
func (s *Server) PutCharge(c Charge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.charges[c.ID] = c
}

// FailNext queues a failure for the next request.
func (s *Server) FailNext(f Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = append(s.failures, f)
}

// Created returns how many distinct PaymentIntents exist.
func (s *Server) Created() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byKey)
}

// Requests returns a copy of all creation requests received.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/payment_intents", s.createPaymentIntent)
	mux.HandleFunc("GET /v1/balance_transactions", s.listBalanceTransactions)
	mux.HandleFunc("GET /v1/balance_transactions/{id}", func(w http.ResponseWriter, r *http.Request) {
		get(s, w, s.balances, r.PathValue("id"))
	})
	mux.HandleFunc("GET /v1/charges/{id}", func(w http.ResponseWriter, r *http.Request) {
		get(s, w, s.charges, r.PathValue("id"))
	})
	mux.ServeHTTP(w, r)
}

func (s *Server) createPaymentIntent(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	key := r.Header.Get("Idempotency-Key")

	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, Request{IdempotencyKey: key, Form: r.PostForm})

	failure := s.nextFailure()
	if failure != nil && !failure.AfterCreate {
		writeFailure(w, *failure)
		return
	}

	intent, exists := s.byKey[key]
	if !exists {
		amount, err := strconv.ParseInt(r.PostForm.Get("amount"), 10, 64)
		if err != nil {
			writeFailure(w, Failure{StatusCode: 400, Type: "invalid_request_error", Message: "Invalid integer: amount"})
			return
		}
		id := fmt.Sprintf("pi_fake_%d", len(s.byKey)+1)
		intent = map[string]any{
			"id":            id,
			"object":        "payment_intent",
			"amount":        amount,
			"currency":      r.PostForm.Get("currency"),
			"status":        "requires_payment_method",
			"client_secret": id + "_secret_fake",
		}
		s.byKey[key] = intent
	}
	if failure != nil {
		writeFailure(w, *failure)
		return
	}
	writeJSON(w, http.StatusOK, intent)
}

// get answers a request for one object by ID.
func get[T any](s *Server, w http.ResponseWriter, objects map[string]T, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if failure := s.nextFailure(); failure != nil {
		writeFailure(w, *failure)
		return
	}
	object, ok := objects[id]
	if !ok {
		writeFailure(w, Failure{StatusCode: 404, Type: "invalid_request_error", Code: "resource_missing"})
		return
	}
	writeJSON(w, http.StatusOK, object)
}

// nextFailure removes and returns the next queued failure, or nil. The caller
// must hold s.mu.
func (s *Server) nextFailure() *Failure {
	if len(s.failures) == 0 {
		return nil
	}
	failure := s.failures[0]
	s.failures = s.failures[1:]
	return &failure
}

func writeFailure(w http.ResponseWriter, f Failure) {
	// A real Stripe header. It switches off the SDK's own retries, so one
	// queued failure is one failed call and tests do not wait for backoff.
	w.Header().Set("Stripe-Should-Retry", "false")
	writeJSON(w, f.StatusCode, map[string]any{
		"error": map[string]any{"type": f.Type, "code": f.Code, "message": f.Message},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
