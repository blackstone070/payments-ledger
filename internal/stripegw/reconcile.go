package stripegw

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/stripe/stripe-go/v87"

	"github.com/blackstone070/payments-ledger/internal/reconcile"
)

var _ reconcile.Stripe = (*Gateway)(nil)

func (g *Gateway) BalanceTransactions(ctx context.Context, from, to time.Time) ([]reconcile.StripeTransaction, error) {
	params := &stripe.BalanceTransactionListParams{
		CreatedRange: &stripe.RangeQueryParams{GreaterThanOrEqual: from.Unix(), LesserThan: to.Unix()},
	}
	params.Limit = stripe.Int64(100) // page size; All fetches every page
	params.AddExpand("data.source")  // a refund names its charge only here

	var result []reconcile.StripeTransaction
	for bt, err := range g.client.V1BalanceTransactions.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("stripe list balance transactions: %w", err)
		}
		tx := reconcile.StripeTransaction{
			ID:       bt.ID,
			Type:     string(bt.Type),
			Currency: string(bt.Currency),
			Amounts:  reconcile.Amounts{Gross: bt.Amount, Fee: bt.Fee, Net: bt.Net},
		}
		if bt.Source != nil {
			switch {
			case bt.Source.Charge != nil:
				tx.ChargeID = bt.Source.Charge.ID
				if pi := bt.Source.Charge.PaymentIntent; pi != nil {
					tx.PaymentIntentID = pi.ID
				}
			case bt.Source.Refund != nil && bt.Source.Refund.Charge != nil:
				tx.ChargeID = bt.Source.Refund.Charge.ID
			}
		}
		result = append(result, tx)
	}
	return result, nil
}

func (g *Gateway) RefundedTotal(ctx context.Context, chargeID string) (reconcile.Refunded, error) {
	charge, err := g.client.V1Charges.Retrieve(ctx, chargeID, nil)
	var stripeErr *stripe.Error
	if errors.As(err, &stripeErr) && stripeErr.HTTPStatusCode == http.StatusNotFound {
		return reconcile.Refunded{ChargeID: chargeID}, nil
	}
	if err != nil {
		return reconcile.Refunded{}, fmt.Errorf("stripe get charge %s: %w", chargeID, err)
	}
	return reconcile.Refunded{ChargeID: chargeID, Currency: string(charge.Currency), Total: charge.AmountRefunded}, nil
}
