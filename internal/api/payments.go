package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/blackstone070/payments-ledger/internal/payments"
)

const (
	maxBodyBytes         = 64 << 10
	maxAmount            = 99_999_999 // Stripe's general limit of eight digits
	maxDescriptionLength = 500
)

var (
	// 1 to 255 printable ASCII characters without spaces; 255 is Stripe's limit.
	keyPattern      = regexp.MustCompile(`^[!-~]{1,255}$`)
	currencyPattern = regexp.MustCompile(`^[a-z]{3}$`)
)

func (s *Server) createPayment(w http.ResponseWriter, r *http.Request) {
	// Invalid requests are refused before the key is claimed, so the client can
	// fix the request and use the same key again.
	key := r.Header.Get("Idempotency-Key")
	if !keyPattern.MatchString(key) {
		s.writeError(w, http.StatusBadRequest, "invalid_idempotency_key",
			"The Idempotency-Key header is required: 1 to 255 printable ASCII characters, no spaces.")
		return
	}
	req, err := decodeCreateRequest(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	resp, replayed, err := s.payments.Create(r.Context(), key, req)
	if err != nil {
		s.writeCreateError(w, r, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	s.write(w, resp)
}

func (s *Server) writeCreateError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, payments.ErrKeyReused):
		s.writeError(w, http.StatusConflict, "idempotency_key_reused",
			"This Idempotency-Key was already used with a different request.")
	case errors.Is(err, payments.ErrKeyBusy):
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusConflict, "idempotency_key_in_progress",
			"A request with this Idempotency-Key is still being processed. Retry shortly.")
	case errors.Is(err, payments.ErrKeyExpired):
		s.writeError(w, http.StatusConflict, "idempotency_key_expired",
			"This unfinished request is too old to retry safely. Check its outcome in Stripe before using a new key.")
	case errors.Is(err, payments.ErrUnavailable):
		s.log.ErrorContext(r.Context(), "payment outcome unknown", "error", err)
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusServiceUnavailable, "payment_outcome_unknown",
			"The payment could not be confirmed. Retry with the same Idempotency-Key.")
	default:
		s.log.ErrorContext(r.Context(), "create payment failed", "error", err)
		s.writeError(w, http.StatusInternalServerError, "internal_error",
			"Internal error. Retry with the same Idempotency-Key.")
	}
}

func decodeCreateRequest(body io.Reader) (payments.CreateRequest, error) {
	var req payments.CreateRequest
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields() // catch typos such as "ammount"
	if err := dec.Decode(&req); err != nil {
		return req, errors.New("The body must be a JSON object with an integer amount, a currency, and an optional description.")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return req, errors.New("The body must contain a single JSON object.")
	}

	req.Currency = strings.ToLower(req.Currency)
	switch {
	case req.Amount <= 0 || req.Amount > maxAmount:
		return req, errors.New("amount must be between 1 and 99999999, in the smallest currency unit.")
	case !currencyPattern.MatchString(req.Currency):
		return req, errors.New("currency must be a three-letter ISO code such as usd.")
	case utf8.RuneCountInString(req.Description) > maxDescriptionLength:
		return req, errors.New("description must be at most 500 characters.")
	}
	return req, nil
}
