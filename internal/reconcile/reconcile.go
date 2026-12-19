// Package reconcile compares the ledger with Stripe's own record of our balance
// and reports every difference. It never changes the ledger.
package reconcile

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Amounts are in the smallest currency unit.
type Amounts struct {
	Gross int64 `json:"gross"`
	Fee   int64 `json:"fee"`
	Net   int64 `json:"net"`
}

// StripeTransaction is a balance transaction: one change of our Stripe balance.
type StripeTransaction struct {
	ID              string
	Type            string
	Currency        string
	Amounts         Amounts
	ChargeID        string // for charges and refunds
	PaymentIntentID string // for charges
}

// Settlement is a settlement entry in the ledger.
type Settlement struct {
	BalanceTransactionID string
	ChargeID             string
	PaymentIntentID      string
	Currency             string
	Amounts              Amounts
}

// Refunded is the total ever refunded on one charge.
type Refunded struct {
	ChargeID string
	Currency string
	Total    int64
}

// OpenPayment is a payment whose customer_clearing balance is not zero.
type OpenPayment struct {
	PaymentIntentID string
	Currency        string
	Balance         int64
}

type Stripe interface {
	// BalanceTransactions lists those created in [from, to).
	BalanceTransactions(ctx context.Context, from, to time.Time) ([]StripeTransaction, error)
	// RefundedTotal returns a zero total if the charge does not exist.
	RefundedTotal(ctx context.Context, chargeID string) (Refunded, error)
}

type Ledger interface {
	// Settlements returns those that occurred in [from, to), plus any others
	// with one of the given balance transaction IDs.
	Settlements(ctx context.Context, from, to time.Time, ids []string) ([]Settlement, error)
	// Refunds returns lifetime totals for charges refunded in [from, to), plus
	// any of the given charges.
	Refunds(ctx context.Context, from, to time.Time, chargeIDs []string) ([]Refunded, error)
	// OpenPayments returns payments with activity in [from, to) that have not
	// cleared.
	OpenPayments(ctx context.Context, from, to time.Time) ([]OpenPayment, error)
}

type Kind string

const (
	MissingLocally  Kind = "missing_locally"
	MissingInStripe Kind = "missing_in_stripe"
	AmountMismatch  Kind = "amount_mismatch"
	// NotCleared means that one half of a payment (paid or settled) is missing
	// from the ledger, or that the halves have different amounts.
	NotCleared Kind = "payment_not_cleared"
)

type Discrepancy struct {
	Kind                 Kind     `json:"kind"`
	Type                 string   `json:"type"` // Stripe's type, such as charge or refund
	BalanceTransactionID string   `json:"balance_transaction_id,omitempty"`
	ChargeID             string   `json:"charge_id,omitempty"`
	PaymentIntentID      string   `json:"payment_intent_id,omitempty"`
	Currency             string   `json:"currency"`
	Stripe               *Amounts `json:"stripe,omitempty"`
	Ledger               *Amounts `json:"ledger,omitempty"`
}

// Totals compares all settled charges of one currency.
type Totals struct {
	Currency string  `json:"currency"`
	Stripe   Amounts `json:"stripe"`
	Ledger   Amounts `json:"ledger"`
}

type Report struct {
	From               time.Time      `json:"from"`
	To                 time.Time      `json:"to"`
	OK                 bool           `json:"ok"`
	StripeTransactions int            `json:"stripe_transactions"`
	ChargesCompared    int            `json:"charges_compared"`
	RefundsCompared    int            `json:"refunded_charges_compared"`
	ChargeTotals       []Totals       `json:"charge_totals"`
	NotCompared        map[string]int `json:"not_compared"` // payouts, by type
	Discrepancies      []Discrepancy  `json:"discrepancies"`
}

// Run reconciles everything that happened in [from, to).
//
// Charges are matched one to one by balance transaction ID. Refunds are compared
// as lifetime totals per charge, because Stripe's webhooks report running totals.
// Both sides are looked up by ID as well as by time, so an item near the edge of
// the window cannot look missing.
func Run(ctx context.Context, stripe Stripe, ledger Ledger, from, to time.Time) (Report, error) {
	report := Report{From: from, To: to, NotCompared: map[string]int{}, Discrepancies: []Discrepancy{}}

	transactions, err := stripe.BalanceTransactions(ctx, from, to)
	if err != nil {
		return Report{}, fmt.Errorf("list Stripe balance transactions: %w", err)
	}
	report.StripeTransactions = len(transactions)

	charges := map[string]StripeTransaction{}
	refunded := map[string]bool{} // charge IDs
	for _, tx := range transactions {
		switch {
		case tx.Type == "charge" || tx.Type == "payment":
			charges[tx.ID] = tx
		case (tx.Type == "refund" || tx.Type == "payment_refund") && tx.ChargeID != "":
			refunded[tx.ChargeID] = true
			if tx.Amounts.Fee != 0 { // the ledger assumes refunds are free
				report.add(MissingLocally, tx, "refund_fee")
			}
		case strings.HasPrefix(tx.Type, "payout"):
			// Moving our own money to a bank account is outside this ledger.
			report.NotCompared[tx.Type]++
		default:
			// Disputes, failed refunds, Stripe's own fees: our balance changed
			// and the ledger does not know.
			report.add(MissingLocally, tx, tx.Type)
		}
	}

	if err := report.compareCharges(ctx, ledger, charges); err != nil {
		return Report{}, err
	}
	if err := report.compareRefunds(ctx, stripe, ledger, refunded); err != nil {
		return Report{}, err
	}
	if err := report.checkClearing(ctx, ledger); err != nil {
		return Report{}, err
	}
	report.OK = len(report.Discrepancies) == 0
	return report, nil
}

func (r *Report) add(kind Kind, tx StripeTransaction, txType string) {
	r.Discrepancies = append(r.Discrepancies, Discrepancy{
		Kind: kind, Type: txType, BalanceTransactionID: tx.ID, ChargeID: tx.ChargeID,
		PaymentIntentID: tx.PaymentIntentID, Currency: tx.Currency, Stripe: &tx.Amounts,
	})
}

func (r *Report) compareCharges(ctx context.Context, ledger Ledger, charges map[string]StripeTransaction) error {
	settlements, err := ledger.Settlements(ctx, r.From, r.To, sortedKeys(charges))
	if err != nil {
		return fmt.Errorf("read settlements: %w", err)
	}
	totals := map[string]*Totals{}
	totalFor := func(currency string) *Totals {
		if totals[currency] == nil {
			totals[currency] = &Totals{Currency: currency}
		}
		return totals[currency]
	}

	local := map[string]bool{}
	for _, s := range settlements {
		local[s.BalanceTransactionID] = true
		totalFor(s.Currency).Ledger.add(s.Amounts)

		d := Discrepancy{
			Type: "charge", BalanceTransactionID: s.BalanceTransactionID, ChargeID: s.ChargeID,
			PaymentIntentID: s.PaymentIntentID, Currency: s.Currency, Ledger: &s.Amounts,
		}
		tx, found := charges[s.BalanceTransactionID]
		switch {
		case !found:
			d.Kind = MissingInStripe
		case tx.Amounts != s.Amounts || tx.Currency != s.Currency:
			d.Kind = AmountMismatch
			d.Stripe = &tx.Amounts
		default:
			continue
		}
		r.Discrepancies = append(r.Discrepancies, d)
	}
	for _, id := range sortedKeys(charges) {
		tx := charges[id]
		totalFor(tx.Currency).Stripe.add(tx.Amounts)
		if !local[id] {
			r.add(MissingLocally, tx, tx.Type)
		}
	}
	r.ChargesCompared = len(charges)
	r.ChargeTotals = []Totals{}
	for _, currency := range sortedKeys(totals) {
		r.ChargeTotals = append(r.ChargeTotals, *totals[currency])
	}
	return nil
}

func (r *Report) compareRefunds(ctx context.Context, stripe Stripe, ledger Ledger, chargeIDs map[string]bool) error {
	refunds, err := ledger.Refunds(ctx, r.From, r.To, sortedKeys(chargeIDs))
	if err != nil {
		return fmt.Errorf("read refunds: %w", err)
	}
	local := map[string]Refunded{}
	for _, refund := range refunds {
		local[refund.ChargeID] = refund
		chargeIDs[refund.ChargeID] = true
	}
	for _, id := range sortedKeys(chargeIDs) {
		remote, err := stripe.RefundedTotal(ctx, id)
		if err != nil {
			return fmt.Errorf("read refunds of charge %s: %w", id, err)
		}
		ours := local[id]
		if remote.Total == ours.Total {
			continue
		}
		d := Discrepancy{
			Kind: AmountMismatch, Type: "refund", ChargeID: id,
			Currency: cmp.Or(remote.Currency, ours.Currency),
			Stripe:   &Amounts{Gross: -remote.Total, Net: -remote.Total},
			Ledger:   &Amounts{Gross: -ours.Total, Net: -ours.Total},
		}
		switch {
		case ours.Total == 0:
			d.Kind, d.Ledger = MissingLocally, nil
		case remote.Total == 0:
			d.Kind, d.Stripe = MissingInStripe, nil
		}
		r.Discrepancies = append(r.Discrepancies, d)
	}
	r.RefundsCompared = len(chargeIDs)
	return nil
}

// checkClearing finds payments whose payment_intent.succeeded event was lost.
// Comparing with Stripe's balance cannot reveal that, because settlement works
// without it.
func (r *Report) checkClearing(ctx context.Context, ledger Ledger) error {
	open, err := ledger.OpenPayments(ctx, r.From, r.To)
	if err != nil {
		return fmt.Errorf("read open payments: %w", err)
	}
	reported := map[string]bool{}
	for _, d := range r.Discrepancies {
		if d.Type != "refund" {
			reported[d.PaymentIntentID] = true
		}
	}
	for _, p := range open {
		if reported[p.PaymentIntentID] {
			continue // already explained by a missing or wrong settlement
		}
		r.Discrepancies = append(r.Discrepancies, Discrepancy{
			Kind: NotCleared, Type: "payment", PaymentIntentID: p.PaymentIntentID,
			Currency: p.Currency, Ledger: &Amounts{Gross: p.Balance, Net: p.Balance},
		})
	}
	return nil
}

func (a *Amounts) add(b Amounts) {
	a.Gross += b.Gross
	a.Fee += b.Fee
	a.Net += b.Net
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}
