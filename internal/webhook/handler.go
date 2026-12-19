package webhook

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	stripewebhook "github.com/stripe/stripe-go/v87/webhook"
)

const (
	maxBodyBytes      = 1 << 20
	processingTimeout = 25 * time.Second
)

type Handler struct {
	secret    string
	processor *Processor
	log       *slog.Logger
}

func NewHandler(secret string, processor *Processor, log *slog.Logger) *Handler {
	return &Handler{secret: secret, processor: processor, log: log}
}

// ServeHTTP answers 2xx only when the event is safely applied. Any other answer
// makes Stripe deliver the event again later.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The signature covers the exact bytes, so read the body before parsing it.
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		http.Error(w, "cannot read body", http.StatusBadRequest)
		return
	}
	event, err := h.verify(payload, r.Header.Get("Stripe-Signature"))
	if err != nil {
		h.log.WarnContext(r.Context(), "webhook rejected", "error", err)
		http.Error(w, "invalid webhook signature or payload", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), processingTimeout)
	defer cancel()
	if err := h.processor.Process(ctx, event); err != nil {
		h.log.ErrorContext(ctx, "webhook processing failed",
			"event_id", event.ID, "type", event.Type, "error", err)
		http.Error(w, "processing failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) verify(payload []byte, signature string) (Event, error) {
	// Checks the HMAC, and rejects timestamps older than five minutes so that a
	// captured request cannot be replayed later.
	e, err := stripewebhook.ConstructEventWithOptions(payload, signature, h.secret,
		stripewebhook.ConstructEventOptions{
			// Events use the Stripe account's API version, not the SDK's. We
			// read only a few long-standing fields, so a difference is fine.
			IgnoreAPIVersionMismatch: true,
		})
	if err != nil {
		return Event{}, err
	}
	if e.ID == "" || e.Type == "" || e.Data == nil {
		return Event{}, errors.New("event has no id, type or data")
	}
	return Event{
		ID:      e.ID,
		Type:    string(e.Type),
		Created: time.Unix(e.Created, 0),
		Payload: payload,
		Object:  e.Data.Raw,
	}, nil
}
