package demo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	stripewebhook "github.com/stripe/stripe-go/v87/webhook"

	"github.com/blackstone070/payments-ledger/internal/stripefake"
)

// deliveryMode is how the simulated Stripe misbehaves.
type deliveryMode string

const (
	deliverNormally   deliveryMode = "normal"
	deliverDuplicates deliveryMode = "duplicates" // every event three times, shuffled
	deliverReversed   deliveryMode = "reversed"   // last event first
	deliverLosingOne  deliveryMode = "lost"       // the last event never arrives
)

// userError is a mistake the visitor can correct.
type userError struct {
	status  int
	message string
}

func (e *userError) Error() string { return e.message }

// simulator plays the customer and Stripe: it settles charges at the fake Stripe
// and sends signed webhooks over HTTP.
type simulator struct {
	pool       *pgxpool.Pool
	stripe     *stripefake.Server
	webhookURL string
	secret     string
	client     *http.Client

	mu      sync.Mutex
	charges map[string]*stripefake.Charge // by payment ID
	lost    []event
	nextID  int
}

type event struct {
	id, eventType string
	body          []byte
}

// delivery is one webhook as the visitor sees it.
type delivery struct {
	EventID string `json:"event_id"`
	Type    string `json:"type"`
	Status  int    `json:"status"` // HTTP status we answered; 0 if it never arrived
	Result  string `json:"result"` // posted, no_entry, duplicate, rejected, failed, lost
	Entry   string `json:"entry,omitempty"`
}

func newSimulator(pool *pgxpool.Pool, stripe *stripefake.Server, webhookURL, secret string) *simulator {
	return &simulator{
		pool: pool, stripe: stripe, webhookURL: webhookURL, secret: secret,
		client:  &http.Client{Timeout: 30 * time.Second},
		charges: map[string]*stripefake.Charge{},
	}
}

func (s *simulator) pay(ctx context.Context, paymentID string, mode deliveryMode) ([]delivery, error) {
	var amount int64
	var currency string
	err := s.pool.QueryRow(ctx, `SELECT amount, currency FROM payments WHERE id = $1`, paymentID).Scan(&amount, &currency)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &userError{http.StatusNotFound, "This payment does not exist. The demo may have been reset."}
	}
	if err != nil {
		return nil, fmt.Errorf("read payment: %w", err)
	}

	s.mu.Lock()
	if s.charges[paymentID] != nil {
		s.mu.Unlock()
		return nil, &userError{http.StatusConflict, "This payment has already been paid."}
	}
	charge := &stripefake.Charge{ID: "ch_" + paymentID, PaymentIntentID: paymentID, Currency: currency}
	s.charges[paymentID] = charge
	fee := amount*29/1000 + 30
	txn := "txn_" + paymentID
	s.stripe.PutCharge(*charge)
	s.stripe.AddBalanceTransaction(stripefake.BalanceTransaction{
		ID: txn, Type: "charge", Amount: amount, Fee: fee, Net: amount - fee,
		Currency: currency, Created: time.Now().Unix(), ChargeID: charge.ID,
	})
	events := []event{
		s.event("payment_intent.succeeded", map[string]any{
			"id": paymentID, "amount": amount, "amount_received": amount, "currency": currency, "status": "succeeded",
		}),
		s.event("charge.succeeded", chargeObject(charge, nil)),
		s.event("charge.updated", chargeObject(charge, &txn)),
	}
	s.mu.Unlock()
	return s.send(ctx, events, mode)
}

func (s *simulator) refund(ctx context.Context, paymentID string, amount int64, mode deliveryMode) ([]delivery, error) {
	var total int64
	err := s.pool.QueryRow(ctx, `SELECT amount FROM payments WHERE id = $1`, paymentID).Scan(&total)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("read payment: %w", err)
	}

	s.mu.Lock()
	charge := s.charges[paymentID]
	if charge == nil {
		s.mu.Unlock()
		return nil, &userError{http.StatusConflict, "Only a paid payment can be refunded."}
	}
	if left := total - charge.AmountRefunded; amount <= 0 || amount > left {
		s.mu.Unlock()
		return nil, &userError{http.StatusBadRequest, fmt.Sprintf("The refund must be between 0.01 and %d.%02d.", left/100, left%100)}
	}
	charge.AmountRefunded += amount
	s.stripe.PutCharge(*charge)
	id := fmt.Sprintf("%s_%d", paymentID, charge.AmountRefunded)
	s.stripe.AddBalanceTransaction(stripefake.BalanceTransaction{
		ID: "txn_re_" + id, Type: "refund", Amount: -amount, Net: -amount,
		Currency: charge.Currency, Created: time.Now().Unix(), ChargeID: charge.ID, RefundID: "re_" + id,
	})
	txn := "txn_" + paymentID
	events := []event{s.event("charge.refunded", chargeObject(charge, &txn))}
	s.mu.Unlock()
	return s.send(ctx, events, mode)
}

// redeliver sends the lost events again, as Stripe does until it gets a 2xx.
func (s *simulator) redeliver(ctx context.Context) ([]delivery, error) {
	s.mu.Lock()
	events := s.lost
	s.lost = nil
	s.mu.Unlock()
	if len(events) == 0 {
		return nil, &userError{http.StatusConflict, "No webhook has been lost."}
	}
	return s.send(ctx, events, deliverNormally)
}

// forge sends an event signed with the wrong secret.
func (s *simulator) forge(ctx context.Context) ([]delivery, error) {
	s.mu.Lock()
	e := s.event("payment_intent.succeeded", map[string]any{
		"id": "pi_forged", "amount": 1_000_000, "amount_received": 1_000_000, "currency": "usd", "status": "succeeded",
	})
	s.mu.Unlock()
	d, err := s.deliver(ctx, e, "whsec_attacker")
	return []delivery{d}, err
}

func (s *simulator) lostCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.lost)
}

func (s *simulator) send(ctx context.Context, events []event, mode deliveryMode) ([]delivery, error) {
	var results, missing []delivery
	switch mode {
	case deliverDuplicates:
		events = slices.Repeat(events, 3)
		rand.Shuffle(len(events), func(i, j int) { events[i], events[j] = events[j], events[i] })
	case deliverReversed:
		slices.Reverse(events)
	case deliverLosingOne:
		last := events[len(events)-1]
		events = events[:len(events)-1]
		s.mu.Lock()
		s.lost = append(s.lost, last)
		s.mu.Unlock()
		missing = []delivery{{EventID: last.id, Type: last.eventType, Result: "lost"}}
	}
	for _, e := range events {
		d, err := s.deliver(ctx, e, s.secret)
		if err != nil {
			return nil, err
		}
		results = append(results, d)
	}
	return append(results, missing...), nil
}

// deliver posts one event and looks up in the database what it changed.
func (s *simulator) deliver(ctx context.Context, e event, secret string) (delivery, error) {
	result := delivery{EventID: e.id, Type: e.eventType}
	var seen bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM webhook_events WHERE stripe_event_id = $1 AND status <> 'pending')`,
		e.id).Scan(&seen); err != nil {
		return result, fmt.Errorf("look up event: %w", err)
	}

	signed := stripewebhook.GenerateTestSignedPayload(&stripewebhook.UnsignedPayload{Payload: e.body, Secret: secret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.webhookURL, bytes.NewReader(signed.Payload))
	if err != nil {
		return result, err
	}
	req.Header.Set("Stripe-Signature", signed.Header)
	resp, err := s.client.Do(req)
	if err != nil {
		return result, fmt.Errorf("deliver webhook: %w", err)
	}
	resp.Body.Close()
	result.Status = resp.StatusCode

	switch {
	case resp.StatusCode == http.StatusBadRequest:
		result.Result = "rejected"
	case resp.StatusCode != http.StatusOK:
		result.Result = "failed"
	case seen:
		result.Result = "duplicate"
	default:
		err := s.pool.QueryRow(ctx, `SELECT external_ref FROM journal_entries WHERE stripe_event_id = $1`, e.id).Scan(&result.Entry)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			result.Result = "no_entry"
		case err != nil:
			return result, fmt.Errorf("look up entry: %w", err)
		default:
			result.Result = "posted"
		}
	}
	return result, nil
}

// event builds a Stripe event. The caller must hold s.mu.
func (s *simulator) event(eventType string, object map[string]any) event {
	s.nextID++
	id := fmt.Sprintf("evt_%d", s.nextID)
	// Marshalling maps of plain values cannot fail.
	body, _ := json.Marshal(map[string]any{
		"id": id, "object": "event", "type": eventType, "created": time.Now().Unix(),
		"data": map[string]any{"object": object},
	})
	return event{id: id, eventType: eventType, body: body}
}

func chargeObject(c *stripefake.Charge, txn *string) map[string]any {
	return map[string]any{
		"id": c.ID, "payment_intent": c.PaymentIntentID, "currency": c.Currency,
		"amount_refunded": c.AmountRefunded, "balance_transaction": txn,
	}
}
