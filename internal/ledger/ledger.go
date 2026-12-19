// Package ledger defines double-entry journal entries. It is pure: no SQL and
// no Stripe. Amounts are int64 in the smallest currency unit; a debit is
// positive and a credit is negative, so a balanced entry sums to zero.
package ledger

import (
	"errors"
	"fmt"
	"time"
)

type Account string

const (
	PlatformCash     Account = "platform_cash"     // our balance at Stripe
	CustomerClearing Account = "customer_clearing" // paid, but not settled by Stripe yet
	StripeFees       Account = "stripe_fees"
	RefundsExpense   Account = "refunds_expense"
	Revenue          Account = "revenue"
)

type Kind string

const (
	KindPayment    Kind = "payment"
	KindSettlement Kind = "settlement"
	KindRefund     Kind = "refund"
)

type Line struct {
	Account Account
	Amount  int64
}

// Entry is one immutable business fact. Ref names that fact uniquely, so
// posting the same fact twice has no effect.
type Entry struct {
	Ref                  string
	Kind                 Kind
	Currency             string
	OccurredAt           time.Time // Stripe's time, not ours
	PaymentIntentID      string
	ChargeID             string // empty for payments
	BalanceTransactionID string // set for settlements only
	Lines                []Line
}

var ErrUnbalanced = errors.New("journal entry does not sum to zero")

// Validate checks the rules every entry must satisfy before it is stored.
func (e Entry) Validate() error {
	if e.Ref == "" || e.Currency == "" || e.PaymentIntentID == "" || e.OccurredAt.IsZero() {
		return fmt.Errorf("journal entry %q is missing a reference, currency, payment or time", e.Ref)
	}
	if len(e.Lines) < 2 {
		return fmt.Errorf("journal entry %s has %d lines, need at least 2", e.Ref, len(e.Lines))
	}
	var sum int64
	for _, line := range e.Lines {
		if line.Amount == 0 {
			return fmt.Errorf("journal entry %s has a zero line for %s", e.Ref, line.Account)
		}
		sum += line.Amount
	}
	if sum != 0 {
		return fmt.Errorf("%w: %s sums to %d", ErrUnbalanced, e.Ref, sum)
	}
	return nil
}

// Payment records that a customer paid. The money is not in our Stripe balance
// yet, so it is held in clearing.
func Payment(at time.Time, paymentIntentID, currency string, amount int64) Entry {
	return Entry{
		Ref:             "payment:" + paymentIntentID,
		Kind:            KindPayment,
		Currency:        currency,
		OccurredAt:      at,
		PaymentIntentID: paymentIntentID,
		Lines: []Line{
			{CustomerClearing, amount},
			{Revenue, -amount},
		},
	}
}

// Settlement records that Stripe credited our balance with gross minus fee,
// which empties clearing for this payment.
func Settlement(at time.Time, paymentIntentID, chargeID, balanceTransactionID, currency string, gross, fee, net int64) Entry {
	entry := Entry{
		Ref:                  "settlement:" + chargeID,
		Kind:                 KindSettlement,
		Currency:             currency,
		OccurredAt:           at,
		PaymentIntentID:      paymentIntentID,
		ChargeID:             chargeID,
		BalanceTransactionID: balanceTransactionID,
	}
	// A fee can be zero, and zero lines carry no information. The net amount is
	// taken from Stripe, not computed, so Validate catches inconsistent figures.
	for _, line := range []Line{{PlatformCash, net}, {StripeFees, fee}, {CustomerClearing, -gross}} {
		if line.Amount != 0 {
			entry.Lines = append(entry.Lines, line)
		}
	}
	return entry
}

// Refund records money returned to the customer. Stripe keeps its original fee,
// so stripe_fees does not change. total is the charge's cumulative refunded
// amount including this refund, which makes the reference unique per refund.
func Refund(at time.Time, paymentIntentID, chargeID, currency string, amount, total int64) Entry {
	return Entry{
		Ref:             fmt.Sprintf("refund:%s:%d", chargeID, total),
		Kind:            KindRefund,
		Currency:        currency,
		OccurredAt:      at,
		PaymentIntentID: paymentIntentID,
		ChargeID:        chargeID,
		Lines: []Line{
			{RefundsExpense, amount},
			{PlatformCash, -amount},
		},
	}
}
