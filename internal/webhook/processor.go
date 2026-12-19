package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/blackstone070/payments-ledger/internal/ledger"
)

type Processor struct {
	store  Store
	stripe BalanceTransactionFetcher
	log    *slog.Logger
}

func NewProcessor(store Store, stripe BalanceTransactionFetcher, log *slog.Logger) *Processor {
	return &Processor{store: store, stripe: stripe, log: log}
}

// Process handles one delivery of an event. It is safe to call any number of
// times, concurrently, and for events in any order:
//
//   - The raw event is committed first, so it is kept even if processing fails.
//   - Its effects and its "processed" mark are then committed together.
//   - Each event posts an entry that balances by itself, so no event has to wait
//     for another. Until all have arrived, customer_clearing is not zero.
func (p *Processor) Process(ctx context.Context, event Event) error {
	done, err := p.store.SaveEvent(ctx, event)
	if err != nil {
		return fmt.Errorf("save event: %w", err)
	}
	if done {
		return nil // duplicate delivery
	}

	err = p.apply(ctx, event)
	if err != nil {
		// ctx may be the reason for the failure, so do not depend on it here.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if recordErr := p.store.RecordFailure(recordCtx, event.ID, err); recordErr != nil {
			p.log.WarnContext(ctx, "could not record webhook failure", "event_id", event.ID, "error", recordErr)
		}
	}
	return err
}

func (p *Processor) apply(ctx context.Context, event Event) error {
	// This may call Stripe, so it happens before the transaction starts.
	effects, err := p.effects(ctx, event)
	if err != nil {
		return fmt.Errorf("interpret %s: %w", event.Type, err)
	}
	if err := p.store.ApplyEvent(ctx, event.ID, effects); err != nil {
		return fmt.Errorf("apply %s: %w", event.Type, err)
	}
	return nil
}

type paymentIntent struct {
	ID             string `json:"id"`
	Amount         int64  `json:"amount"`
	AmountReceived int64  `json:"amount_received"`
	Currency       string `json:"currency"`
	Status         string `json:"status"`
}

type charge struct {
	ID                 string  `json:"id"`
	Currency           string  `json:"currency"`
	PaymentIntent      *string `json:"payment_intent"`
	BalanceTransaction *string `json:"balance_transaction"`
	AmountRefunded     int64   `json:"amount_refunded"`
}

func (p *Processor) effects(ctx context.Context, event Event) (Effects, error) {
	switch event.Type {
	case "payment_intent.succeeded", "payment_intent.payment_failed":
		var pi paymentIntent
		if err := json.Unmarshal(event.Object, &pi); err != nil {
			return Effects{}, fmt.Errorf("decode payment intent: %w", err)
		}
		effects := Effects{Payment: &PaymentUpdate{
			ID: pi.ID, Amount: pi.Amount, Currency: pi.Currency, Status: pi.Status,
		}}
		// A failed attempt moves no money, so it has no journal entry.
		if event.Type == "payment_intent.succeeded" {
			entry := ledger.Payment(event.Created, pi.ID, pi.Currency, pi.AmountReceived)
			effects.Entry = &entry
		}
		return effects, nil

	case "charge.succeeded", "charge.updated", "charge.refunded":
		var ch charge
		if err := json.Unmarshal(event.Object, &ch); err != nil {
			return Effects{}, fmt.Errorf("decode charge: %w", err)
		}
		if ch.PaymentIntent == nil {
			return Effects{Ignored: true}, nil // not created through PaymentIntents
		}
		if event.Type == "charge.refunded" {
			return Effects{Refund: &RefundTotal{
				PaymentIntentID: *ch.PaymentIntent,
				ChargeID:        ch.ID,
				Currency:        ch.Currency,
				Total:           ch.AmountRefunded,
				OccurredAt:      event.Created,
			}}, nil
		}
		return p.settlement(ctx, ch)

	default:
		return Effects{Ignored: true}, nil
	}
}

// settlement handles charge.succeeded and charge.updated. With asynchronous
// capture, Stripe's default, the balance transaction may not exist yet when the
// charge succeeds; charge.updated then delivers it.
func (p *Processor) settlement(ctx context.Context, ch charge) (Effects, error) {
	if ch.BalanceTransaction == nil {
		return Effects{}, nil
	}
	bt, err := p.stripe.BalanceTransaction(ctx, *ch.BalanceTransaction)
	if err != nil {
		return Effects{}, err
	}
	if bt.Currency != ch.Currency {
		// Booking this needs exchange-rate accounts. Stop rather than guess.
		return Effects{}, fmt.Errorf("charge %s is in %s but settles in %s: currency conversion is not supported",
			ch.ID, ch.Currency, bt.Currency)
	}
	entry := ledger.Settlement(bt.Created, *ch.PaymentIntent, ch.ID, bt.ID, bt.Currency, bt.Gross, bt.Fee, bt.Net)
	return Effects{Entry: &entry}, nil
}
