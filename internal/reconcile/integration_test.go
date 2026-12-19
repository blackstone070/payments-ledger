package reconcile_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blackstone070/payments-ledger/internal/reconcile"
	"github.com/blackstone070/payments-ledger/internal/store"
	"github.com/blackstone070/payments-ledger/internal/stripefake"
	"github.com/blackstone070/payments-ledger/internal/stripegw"
	"github.com/blackstone070/payments-ledger/internal/testdb"
	"github.com/blackstone070/payments-ledger/internal/webhook"
)

var (
	from   = time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	to     = from.Add(24 * time.Hour)
	inside = from.Add(time.Hour)
)

// env has a ledger filled through the real webhook processor, and a fake Stripe
// account. Each test makes the two disagree in some way.
type env struct {
	t         *testing.T
	stripe    *stripefake.Server
	gateway   *stripegw.Gateway
	store     *store.Store
	processor *webhook.Processor
	events    int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	fake := stripefake.New()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	gateway := stripegw.New("sk_test_fake", srv.URL)
	db := store.New(testdb.New(t))
	return &env{
		t: t, stripe: fake, gateway: gateway, store: db,
		processor: webhook.NewProcessor(db, gateway, slog.New(slog.DiscardHandler)),
	}
}

func (e *env) event(eventType string, at time.Time, object string) {
	e.t.Helper()
	e.events++
	err := e.processor.Process(context.Background(), webhook.Event{
		ID: fmt.Sprintf("evt_%d", e.events), Type: eventType, Created: at, Payload: []byte(object), Object: []byte(object),
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// chargeAtStripe makes a charge of 2000 exist at Stripe only.
func (e *env) chargeAtStripe(n string, at time.Time) stripefake.BalanceTransaction {
	e.stripe.PutCharge(stripefake.Charge{ID: "ch_" + n, PaymentIntentID: "pi_" + n, Currency: "usd"})
	bt := stripefake.BalanceTransaction{
		ID: "txn_" + n, Type: "charge", Amount: 2000, Fee: 88, Net: 1912,
		Currency: "usd", Created: at.Unix(), ChargeID: "ch_" + n,
	}
	e.stripe.AddBalanceTransaction(bt)
	return bt
}

func (e *env) paidEvent(n string, at time.Time) {
	e.t.Helper()
	e.event("payment_intent.succeeded", at, fmt.Sprintf(
		`{"id":"pi_%s","amount":2000,"amount_received":2000,"currency":"usd","status":"succeeded"}`, n))
}

func (e *env) chargedEvent(n string, at time.Time) {
	e.t.Helper()
	e.event("charge.succeeded", at, fmt.Sprintf(
		`{"id":"ch_%s","payment_intent":"pi_%s","currency":"usd","balance_transaction":"txn_%s"}`, n, n, n))
}

// payment exists at Stripe and in the ledger.
func (e *env) payment(n string, at time.Time) stripefake.BalanceTransaction {
	e.t.Helper()
	bt := e.chargeAtStripe(n, at)
	e.paidEvent(n, at)
	e.chargedEvent(n, at)
	return bt
}

func (e *env) refundAtStripe(n string, amount, total int64, at time.Time) {
	e.stripe.PutCharge(stripefake.Charge{ID: "ch_" + n, PaymentIntentID: "pi_" + n, Currency: "usd", AmountRefunded: total})
	e.stripe.AddBalanceTransaction(stripefake.BalanceTransaction{
		ID: fmt.Sprintf("txn_r_%s_%d", n, total), Type: "refund", Amount: -amount, Net: -amount,
		Currency: "usd", Created: at.Unix(), ChargeID: "ch_" + n, RefundID: fmt.Sprintf("re_%s_%d", n, total),
	})
}

func (e *env) refundEvent(n string, total int64, at time.Time) {
	e.t.Helper()
	e.event("charge.refunded", at, fmt.Sprintf(
		`{"id":"ch_%s","payment_intent":"pi_%s","currency":"usd","amount_refunded":%d}`, n, n, total))
}

func (e *env) run() reconcile.Report {
	e.t.Helper()
	report, err := reconcile.Run(context.Background(), e.gateway, e.store, from, to)
	if err != nil {
		e.t.Fatal(err)
	}
	return report
}

func (e *env) assertFound(want ...string) {
	e.t.Helper()
	report := e.run()
	got := []string{}
	for _, d := range report.Discrepancies {
		id := d.ChargeID
		if id == "" {
			id = d.PaymentIntentID + d.BalanceTransactionID
		}
		got = append(got, fmt.Sprintf("%s %s %s stripe=%s ledger=%s", d.Kind, d.Type, id, d.Stripe, d.Ledger))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		e.t.Errorf("got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if report.OK != (len(want) == 0) {
		e.t.Errorf("OK = %v with %d discrepancies", report.OK, len(want))
	}
}

func TestMatchingRecords(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	const n = 120 // more than one page of 100
	for i := range n {
		e.payment(fmt.Sprint(i), inside.Add(time.Duration(i)*time.Second))
	}
	e.refundAtStripe("1", 500, 500, inside)
	e.refundEvent("1", 500, inside)
	e.refundAtStripe("1", 300, 800, inside.Add(time.Minute))
	e.refundEvent("1", 800, inside.Add(time.Minute))
	e.stripe.AddBalanceTransaction(stripefake.BalanceTransaction{
		ID: "txn_payout", Type: "payout", Amount: -5000, Net: -5000, Currency: "usd", Created: inside.Unix(),
	})

	e.assertFound()
	report := e.run()
	want := reconcile.Amounts{Gross: 2000 * n, Fee: 88 * n, Net: 1912 * n}
	if report.ChargesCompared != n || report.RefundsCompared != 1 || report.NotCompared["payout"] != 1 {
		t.Errorf("report = %+v", report)
	}
	if len(report.ChargeTotals) != 1 || report.ChargeTotals[0].Stripe != want || report.ChargeTotals[0].Ledger != want {
		t.Errorf("totals = %+v, want %+v on both sides", report.ChargeTotals, want)
	}
}

func TestEveryKindOfDiscrepancyIsFound(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.payment("fine", inside)

	e.chargeAtStripe("nothing_local", inside)

	e.chargeAtStripe("settlement_lost", inside)
	e.paidEvent("settlement_lost", inside)

	e.chargeAtStripe("paid_event_lost", inside)
	e.chargedEvent("paid_event_lost", inside)

	bt := e.payment("not_at_stripe", inside)
	bt.Created = from.Add(-time.Hour).Unix() // moves it out of Stripe's list
	e.stripe.AddBalanceTransaction(bt)

	bt = e.payment("wrong_fee", inside)
	bt.Fee, bt.Net = 100, 1900
	e.stripe.AddBalanceTransaction(bt)

	e.payment("refund_lost", inside)
	e.refundAtStripe("refund_lost", 700, 700, inside)

	e.payment("refund_partly_lost", inside)
	e.refundAtStripe("refund_partly_lost", 500, 500, inside)
	e.refundEvent("refund_partly_lost", 500, inside)
	e.refundAtStripe("refund_partly_lost", 300, 800, inside)

	e.payment("refund_not_at_stripe", inside)
	e.refundEvent("refund_not_at_stripe", 400, inside)

	e.stripe.AddBalanceTransaction(stripefake.BalanceTransaction{
		ID: "txn_dispute", Type: "adjustment", Amount: -2000, Fee: 1500, Net: -3500, Currency: "usd", Created: inside.Unix(),
	})

	e.assertFound(
		"missing_locally charge ch_nothing_local stripe=2000/88/1912 ledger=-",
		"missing_locally charge ch_settlement_lost stripe=2000/88/1912 ledger=-",
		"payment_not_cleared payment pi_paid_event_lost stripe=- ledger=-2000/0/-2000",
		"missing_in_stripe charge ch_not_at_stripe stripe=- ledger=2000/88/1912",
		"amount_mismatch charge ch_wrong_fee stripe=2000/100/1900 ledger=2000/88/1912",
		"missing_locally refund ch_refund_lost stripe=-700/0/-700 ledger=-",
		"amount_mismatch refund ch_refund_partly_lost stripe=-800/0/-800 ledger=-500/0/-500",
		"missing_in_stripe refund ch_refund_not_at_stripe stripe=- ledger=-400/0/-400",
		"missing_locally adjustment txn_dispute stripe=-2000/1500/-3500 ledger=-",
	)
}

// Our time and Stripe's can fall on different sides of a window edge.
func TestWindowEdgesCauseNoFalseAlarms(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.payment("first", from)
	e.payment("last", to.Add(-time.Second))
	e.payment("before", from.Add(-time.Second))
	e.payment("after", to)

	// Delivered long after the window: Stripe's time counts, not ours.
	e.chargeAtStripe("late", inside)
	e.paidEvent("late", inside)
	e.chargedEvent("late", to.Add(time.Hour))

	// Settled just before the window starts, reported just after.
	e.chargeAtStripe("settled_before", from.Add(-time.Second))
	e.paidEvent("settled_before", from.Add(-time.Second))
	e.chargedEvent("settled_before", from)

	// Refunded just before the window starts, reported just after.
	e.payment("edge", from.Add(-time.Hour))
	e.refundAtStripe("edge", 500, 500, from.Add(-time.Second))
	e.refundEvent("edge", 500, from)

	// Refunded just before the window ends, reported just after.
	e.payment("late_refund", from.Add(-time.Hour))
	e.refundAtStripe("late_refund", 500, 500, to.Add(-time.Second))
	e.refundEvent("late_refund", 500, to)

	e.assertFound()
	if got := e.run().ChargesCompared; got != 3 {
		t.Errorf("charges compared = %d, want 3 (first, last, late)", got)
	}
}

func TestStripeErrorIsNotAnEmptyReport(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.stripe.FailNext(stripefake.Failure{StatusCode: 500, Type: "api_error"})
	if _, err := reconcile.Run(context.Background(), e.gateway, e.store, from, to); err == nil {
		t.Error("expected an error")
	}
}

func TestWriteText(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.chargeAtStripe("x", inside)
	var out bytes.Buffer
	if err := e.run().WriteText(&out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"missing_locally", "2000/88/1912", "ch_x", "1 discrepancies"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report does not contain %q:\n%s", want, out.String())
		}
	}
}
