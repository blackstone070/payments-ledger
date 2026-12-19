package webhook_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	stripewebhook "github.com/stripe/stripe-go/v87/webhook"

	"github.com/blackstone070/payments-ledger/internal/payments"
	"github.com/blackstone070/payments-ledger/internal/store"
	"github.com/blackstone070/payments-ledger/internal/stripefake"
	"github.com/blackstone070/payments-ledger/internal/stripegw"
	"github.com/blackstone070/payments-ledger/internal/testdb"
	"github.com/blackstone070/payments-ledger/internal/webhook"
)

const secret = "whsec_test"

type env struct {
	pool    *pgxpool.Pool
	store   *store.Store
	stripe  *stripefake.Server
	handler http.Handler
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := testdb.New(t)
	fake := stripefake.New()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	log := slog.New(slog.DiscardHandler)
	db := store.New(pool)
	processor := webhook.NewProcessor(db, stripegw.New("sk_test_fake", srv.URL), log)
	return &env{pool, db, fake, webhook.NewHandler(secret, processor, log)}
}

// deliver signs and posts an event as Stripe would, and returns the status.
func (e *env) deliver(payload string) int {
	signed := stripewebhook.GenerateTestSignedPayload(&stripewebhook.UnsignedPayload{
		Payload: []byte(payload), Secret: secret, Timestamp: time.Now(),
	})
	req := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(signed.Payload))
	req.Header.Set("Stripe-Signature", signed.Header)
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec.Code
}

func (e *env) mustDeliver(t *testing.T, payloads ...string) {
	t.Helper()
	for _, p := range payloads {
		if status := e.deliver(p); status != http.StatusOK {
			t.Fatalf("status = %d for %s", status, p)
		}
	}
}

func event(id, eventType, object string) string {
	return fmt.Sprintf(`{"id":%q,"object":"event","type":%q,"created":1766000000,"data":{"object":%s}}`, id, eventType, object)
}

func intent(id, status string) string {
	received := 0
	if status == "succeeded" {
		received = 2000
	}
	return fmt.Sprintf(`{"id":%q,"amount":2000,"amount_received":%d,"currency":"usd","status":%q}`, id, received, status)
}

// chargeJSON describes a charge of 2000. An empty txn means not settled yet.
func chargeJSON(id, pi, txn string, refunded int) string {
	balance := "null"
	if txn != "" {
		balance = fmt.Sprintf("%q", txn)
	}
	return fmt.Sprintf(`{"id":%q,"payment_intent":%q,"currency":"usd","amount":2000,"amount_refunded":%d,"balance_transaction":%s}`,
		id, pi, refunded, balance)
}

func (e *env) settle(txn string) {
	e.stripe.AddBalanceTransaction(stripefake.BalanceTransaction{ID: txn, Amount: 2000, Fee: 88, Net: 1912, Currency: "usd"})
}

func (e *env) balances(t *testing.T) map[string]int64 {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT account, balance FROM trial_balance`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]int64{}
	for rows.Next() {
		var account string
		var balance int64
		if err := rows.Scan(&account, &balance); err != nil {
			t.Fatal(err)
		}
		if balance != 0 {
			got[account] = balance
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// assertLedger checks the balances and that the whole ledger sums to zero.
func (e *env) assertLedger(t *testing.T, want map[string]int64) {
	t.Helper()
	if got := e.balances(t); !maps.Equal(got, want) {
		t.Errorf("balances = %v, want %v", got, want)
	}
	var sum, unbalanced int64
	if err := e.pool.QueryRow(context.Background(), `
		SELECT coalesce(sum(abs(ledger_sum)), 0)::bigint, coalesce(sum(unbalanced_entries), 0)::bigint
		FROM ledger_check`).Scan(&sum, &unbalanced); err != nil {
		t.Fatal(err)
	}
	if sum != 0 || unbalanced != 0 {
		t.Errorf("ledger sum = %d, unbalanced entries = %d", sum, unbalanced)
	}
}

func (e *env) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) paymentStatus(t *testing.T, id string) string {
	t.Helper()
	var status string
	if err := e.pool.QueryRow(context.Background(), `SELECT status FROM payments WHERE id = $1`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestPaymentLifecycle(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.settle("txn_1")

	e.mustDeliver(t, event("evt_1", "payment_intent.succeeded", intent("pi_1", "succeeded")))
	e.assertLedger(t, map[string]int64{"customer_clearing": 2000, "revenue": -2000})

	e.mustDeliver(t, event("evt_2", "charge.succeeded", chargeJSON("ch_1", "pi_1", "txn_1", 0)))
	e.assertLedger(t, map[string]int64{"platform_cash": 1912, "stripe_fees": 88, "revenue": -2000})

	e.mustDeliver(t, event("evt_3", "charge.refunded", chargeJSON("ch_1", "pi_1", "txn_1", 500)))
	e.assertLedger(t, map[string]int64{"platform_cash": 1412, "stripe_fees": 88, "refunds_expense": 500, "revenue": -2000})

	e.mustDeliver(t, event("evt_4", "charge.refunded", chargeJSON("ch_1", "pi_1", "txn_1", 2000)))
	e.assertLedger(t, map[string]int64{"platform_cash": -88, "stripe_fees": 88, "refunds_expense": 2000, "revenue": -2000})
}

func permutations(items []string) [][]string {
	if len(items) <= 1 {
		return [][]string{items}
	}
	var result [][]string
	for i := range items {
		rest := append(append([]string{}, items[:i]...), items[i+1:]...)
		for _, p := range permutations(rest) {
			result = append(result, append([]string{items[i]}, p...))
		}
	}
	return result
}

// Every delivery order of a full history, with every event delivered twice, must
// end in the same state. Six events give 720 orders, spread over a few workers.
func TestEveryDeliveryOrderGivesTheSameLedger(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	orders := permutations([]string{"failed", "paid", "charged", "settled", "refund500", "refund2000"})

	var wg sync.WaitGroup
	next := make(chan int)
	for range 8 {
		wg.Go(func() {
			for n := range next {
				pi, ch, txn := fmt.Sprintf("pi_%d", n), fmt.Sprintf("ch_%d", n), fmt.Sprintf("txn_%d", n)
				e.settle(txn)
				payloads := map[string]string{
					"failed":     event("evt_failed_"+pi, "payment_intent.payment_failed", intent(pi, "requires_payment_method")),
					"paid":       event("evt_paid_"+pi, "payment_intent.succeeded", intent(pi, "succeeded")),
					"charged":    event("evt_charged_"+pi, "charge.succeeded", chargeJSON(ch, pi, "", 0)),
					"settled":    event("evt_settled_"+pi, "charge.updated", chargeJSON(ch, pi, txn, 0)),
					"refund500":  event("evt_refund500_"+pi, "charge.refunded", chargeJSON(ch, pi, txn, 500)),
					"refund2000": event("evt_refund2000_"+pi, "charge.refunded", chargeJSON(ch, pi, txn, 2000)),
				}
				for _, name := range orders[n] {
					for range 2 {
						if status := e.deliver(payloads[name]); status != http.StatusOK {
							t.Errorf("order %v: %s returned %d", orders[n], name, status)
						}
					}
				}
			}
		})
	}
	for n := range orders {
		next <- n
	}
	close(next)
	wg.Wait()

	// Check each payment by itself, so that errors cannot cancel out.
	n := len(orders)
	bad := e.count(t, `
		SELECT count(*) FROM (
			SELECT e.payment_intent_id
			FROM journal_entries e JOIN ledger_lines l ON l.entry_id = e.id
			GROUP BY e.payment_intent_id
			HAVING sum(l.amount) FILTER (WHERE l.account = 'platform_cash')     IS DISTINCT FROM -88
			    OR sum(l.amount) FILTER (WHERE l.account = 'customer_clearing') IS DISTINCT FROM 0
			    OR sum(l.amount) FILTER (WHERE l.account = 'stripe_fees')       IS DISTINCT FROM 88
			    OR sum(l.amount) FILTER (WHERE l.account = 'refunds_expense')   IS DISTINCT FROM 2000
			    OR sum(l.amount) FILTER (WHERE l.account = 'revenue')           IS DISTINCT FROM -2000
		) wrong`)
	if bad != 0 {
		t.Errorf("%d of %d delivery orders ended with wrong balances", bad, n)
	}
	if got := e.count(t, `SELECT count(*) FROM payments WHERE status = 'succeeded'`); got != n {
		t.Errorf("succeeded payments = %d, want %d", got, n)
	}
	if got := e.count(t, `SELECT count(*) FROM webhook_events WHERE status = 'processed'`); got != 6*n {
		t.Errorf("processed events = %d, want %d", got, 6*n)
	}
	e.assertLedger(t, map[string]int64{
		"platform_cash": int64(-88 * n), "stripe_fees": int64(88 * n),
		"refunds_expense": int64(2000 * n), "revenue": int64(-2000 * n),
	})
}

func TestConcurrentDeliveries(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.settle("txn_1")
	// Duplicates of each event, and different refund events for the same charge,
	// all at the same time.
	payloads := []string{
		event("evt_1", "payment_intent.succeeded", intent("pi_1", "succeeded")),
		event("evt_2", "charge.succeeded", chargeJSON("ch_1", "pi_1", "txn_1", 0)),
	}
	for total := 100; total <= 1000; total += 100 {
		payloads = append(payloads, event(fmt.Sprintf("evt_r%d", total), "charge.refunded", chargeJSON("ch_1", "pi_1", "txn_1", total)))
	}
	var wg sync.WaitGroup
	for _, p := range payloads {
		for range 5 {
			wg.Go(func() {
				if status := e.deliver(p); status != http.StatusOK {
					t.Errorf("status = %d for %s", status, p)
				}
			})
		}
	}
	wg.Wait()
	e.assertLedger(t, map[string]int64{"platform_cash": 912, "stripe_fees": 88, "refunds_expense": 1000, "revenue": -2000})
}

// Stripe can occasionally create two events, with different IDs, for one fact.
func TestTwoEventsForOneFactPostOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustDeliver(t,
		event("evt_1", "payment_intent.succeeded", intent("pi_1", "succeeded")),
		event("evt_2", "payment_intent.succeeded", intent("pi_1", "succeeded")))
	e.assertLedger(t, map[string]int64{"customer_clearing": 2000, "revenue": -2000})
}

func TestFailedPaymentPostsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustDeliver(t, event("evt_1", "payment_intent.payment_failed", intent("pi_1", "requires_payment_method")))
	e.assertLedger(t, map[string]int64{})
	if got := e.paymentStatus(t, "pi_1"); got != "requires_payment_method" {
		t.Errorf("status = %q", got)
	}
}

// A crash halfway through must undo the payment update, the entry and the
// "processed" mark together, and keep the raw event for the retry.
func TestCrashDuringProcessingRollsBackAndRetries(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `
		CREATE FUNCTION crash() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'simulated crash'; END $$;
		CREATE TRIGGER crash BEFORE INSERT ON ledger_lines FOR EACH ROW
			WHEN (NEW.account = 'revenue') EXECUTE FUNCTION crash()`); err != nil {
		t.Fatal(err)
	}
	payload := event("evt_1", "payment_intent.succeeded", intent("pi_1", "succeeded"))
	if status := e.deliver(payload); status != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", status)
	}
	if n := e.count(t, `SELECT (SELECT count(*) FROM payments) + (SELECT count(*) FROM journal_entries)`); n != 0 {
		t.Errorf("%d rows survived the rollback", n)
	}
	if n := e.count(t, `SELECT count(*) FROM webhook_events WHERE status = 'pending' AND last_error LIKE '%simulated crash%'`); n != 1 {
		t.Error("the event is not stored as pending with its error")
	}

	if _, err := e.pool.Exec(ctx, `DROP TRIGGER crash ON ledger_lines`); err != nil {
		t.Fatal(err)
	}
	e.mustDeliver(t, payload)
	e.assertLedger(t, map[string]int64{"customer_clearing": 2000, "revenue": -2000})
}

func TestStripeOutageWhileFetchingFeeIsRetried(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.settle("txn_1")
	e.stripe.FailNext(stripefake.Failure{StatusCode: 500, Type: "api_error"})
	payload := event("evt_1", "charge.succeeded", chargeJSON("ch_1", "pi_1", "txn_1", 0))
	if status := e.deliver(payload); status != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", status)
	}
	e.assertLedger(t, map[string]int64{})
	e.mustDeliver(t, payload)
	e.assertLedger(t, map[string]int64{"platform_cash": 1912, "stripe_fees": 88, "customer_clearing": -2000})
}

func TestCurrencyConversionIsNotBooked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.stripe.AddBalanceTransaction(stripefake.BalanceTransaction{ID: "txn_1", Amount: 166000, Fee: 7000, Net: 159000, Currency: "inr"})
	if status := e.deliver(event("evt_1", "charge.succeeded", chargeJSON("ch_1", "pi_1", "txn_1", 0))); status != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", status)
	}
	e.assertLedger(t, map[string]int64{})
}

// The webhook can overtake our own API call, which then must not reset the
// status or fail.
func TestWebhookBeforePaymentIsStored(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	claim, err := e.store.Claim(ctx, "key-1", []byte("hash"), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	e.mustDeliver(t, event("evt_1", "payment_intent.succeeded", intent("pi_1", "succeeded")))
	err = e.store.Finish(ctx, "key-1", claim.Attempt, payments.StatusCompleted,
		payments.Response{StatusCode: 201, Body: []byte("{}")},
		&payments.Payment{ID: "pi_1", Amount: 2000, Currency: "usd", Status: "requires_payment_method"})
	if err != nil {
		t.Fatal(err)
	}
	if got := e.paymentStatus(t, "pi_1"); got != "succeeded" {
		t.Errorf("status = %q, want succeeded", got)
	}
	if n := e.count(t, `SELECT count(*) FROM payments WHERE idempotency_key = 'key-1'`); n != 1 {
		t.Error("the idempotency key was not linked to the payment")
	}
}

// The database itself refuses to break the ledger rules, whatever the code does.
func TestDatabaseEnforcesLedgerRules(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustDeliver(t, event("evt_1", "payment_intent.succeeded", intent("pi_1", "succeeded")))

	const newEntry = `INSERT INTO journal_entries (external_ref, kind, currency, payment_intent_id, stripe_event_id, occurred_at)
		VALUES ('bad', 'payment', 'usd', 'pi_1', 'evt_1', now())`
	tests := []struct{ name, sql, wantErr string }{
		{"unbalanced entry", `WITH e AS (` + newEntry + ` RETURNING id)
			INSERT INTO ledger_lines (entry_id, account, amount)
			SELECT id, a, n FROM e, (VALUES ('platform_cash', 100), ('revenue', -99)) v(a, n)`, "not balanced"},
		{"entry without lines", newEntry, "not balanced"},
		{"extra line on an old entry", `INSERT INTO ledger_lines (entry_id, account, amount)
			SELECT id, 'revenue', -1 FROM journal_entries`, "not balanced"},
		{"update", `UPDATE ledger_lines SET amount = 1`, "append-only"},
		{"delete", `DELETE FROM ledger_lines`, "append-only"},
		{"truncate", `TRUNCATE journal_entries, ledger_lines`, "append-only"},
		{"update entry", `UPDATE journal_entries SET currency = 'eur'`, "append-only"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := e.pool.Exec(context.Background(), tt.sql)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
	e.assertLedger(t, map[string]int64{"customer_clearing": 2000, "revenue": -2000})
}
