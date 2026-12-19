// Package stripegw implements the Stripe calls this service makes, using the official Stripe SDK.
package stripegw

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/stripe/stripe-go/v87"

	"github.com/blackstone070/payments-ledger/internal/payments"
	"github.com/blackstone070/payments-ledger/internal/webhook"
)

type Gateway struct {
	client *stripe.Client
}

// Compile-time checks that Gateway satisfies the interfaces.
var (
	_ payments.Gateway                  = (*Gateway)(nil)
	_ webhook.BalanceTransactionFetcher = (*Gateway)(nil)
)

// New returns a Gateway. apiBase overrides the Stripe URL for tests; leave it
// empty to use api.stripe.com.
func New(secretKey, apiBase string) *Gateway {
	cfg := &stripe.BackendConfig{
		// Safe because every request carries an idempotency key.
		MaxNetworkRetries: stripe.Int64(2),
		// Errors are returned and logged by the caller.
		LeveledLogger: &stripe.LeveledLogger{Level: stripe.LevelNull},
	}
	if apiBase != "" {
		cfg.URL = stripe.String(apiBase)
	}
	backends := stripe.NewBackendsWithConfig(cfg)
	return &Gateway{client: stripe.NewClient(secretKey, stripe.WithBackends(backends))}
}

func (g *Gateway) CreatePayment(ctx context.Context, idempotencyKey string, req payments.CreateRequest) (payments.Payment, error) {
	params := &stripe.PaymentIntentCreateParams{
		Amount:   stripe.Int64(req.Amount),
		Currency: stripe.String(req.Currency),
		AutomaticPaymentMethods: &stripe.PaymentIntentCreateAutomaticPaymentMethodsParams{
			Enabled: stripe.Bool(true),
			// No redirect-based methods, so a payment can be confirmed from the
			// Stripe CLI without a browser or return_url.
			AllowRedirects: stripe.String("never"),
		},
	}
	if req.Description != "" {
		params.Description = stripe.String(req.Description)
	}
	params.SetIdempotencyKey(idempotencyKey)

	pi, err := g.client.V1PaymentIntents.Create(ctx, params)
	if err != nil {
		return payments.Payment{}, translateError(err)
	}
	return payments.Payment{
		ID:           pi.ID,
		Amount:       pi.Amount,
		Currency:     string(pi.Currency),
		Status:       string(pi.Status),
		ClientSecret: pi.ClientSecret,
	}, nil
}

// BalanceTransaction returns the settled amounts and fee of a charge.
func (g *Gateway) BalanceTransaction(ctx context.Context, id string) (webhook.BalanceTransaction, error) {
	bt, err := g.client.V1BalanceTransactions.Retrieve(ctx, id, nil)
	if err != nil {
		return webhook.BalanceTransaction{}, fmt.Errorf("stripe get balance transaction %s: %w", id, err)
	}
	return webhook.BalanceTransaction{
		ID:       bt.ID,
		Currency: string(bt.Currency),
		Gross:    bt.Amount,
		Fee:      bt.Fee,
		Net:      bt.Net,
		Created:  time.Unix(bt.Created, 0),
	}, nil
}

// translateError separates definitive rejections from unknown outcomes. Only
// 400 and 402 describe the request itself; 401/403 mean our key is wrong, and
// 409/429/5xx are temporary, so none of those may be stored as the answer.
func translateError(err error) error {
	var stripeErr *stripe.Error
	if errors.As(err, &stripeErr) {
		switch stripeErr.HTTPStatusCode {
		case http.StatusBadRequest, http.StatusPaymentRequired:
			code := string(stripeErr.Code)
			if code == "" {
				code = string(stripeErr.Type)
			}
			return &payments.RejectedError{
				StatusCode: stripeErr.HTTPStatusCode,
				Code:       code,
				Message:    stripeErr.Msg,
			}
		}
	}
	return fmt.Errorf("stripe create payment intent: %w", err)
}
