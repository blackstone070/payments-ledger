// Package faultinject stress-tests webhook processing with duplicate, shuffled
// and crashing deliveries, and measures the result. Configure a run with:
//
//	go test ./internal/faultinject -v -count=1 -args -events=20000 -duplicates=30 -crashes=5 -seed=1
package faultinject

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	stripewebhook "github.com/stripe/stripe-go/v87/webhook"

	"github.com/blackstone070/payments-ledger/internal/store"
	"github.com/blackstone070/payments-ledger/internal/stripefake"
	"github.com/blackstone070/payments-ledger/internal/stripegw"
	"github.com/blackstone070/payments-ledger/internal/testdb"
	"github.com/blackstone070/payments-ledger/internal/webhook"
)

var (
	numEvents    = flag.Int("events", 5000, "number of unique events")
	duplicatePct = flag.Int("duplicates", 30, "extra duplicate deliveries, as a percentage of unique events")
	crashPct     = flag.Int("crashes", 5, "percentage of unique events whose transaction is killed at commit")
	workers      = flag.Int("workers", 16, "concurrent deliveries")
	seed         = flag.Uint64("seed", 1, "random seed; the same seed sends the same events in the same order")
)

const secret = "whsec_test"

type event struct {
	id      string
	payment int // index into expectations
	step    int // position in the payment's true history
	body    []byte
	posts   bool // always creates a journal entry, whatever arrived before it
}

// expectation is what the ledger must contain for one payment. It is computed
// from the generated history, independently of the code under test.
type expectation struct {
	revenue, fees, refunds int64
}

type stats struct {
	totalSent, uniqueEvents, duplicatesIgnored int
	crashes, outOfOrder, doubleCounted, lost   int
	ledgerSum, unbalanced                      int64
	elapsed                                    time.Duration
}

func TestFaultInjection(t *testing.T) {
	pool := testdb.New(t)
	fake := stripefake.New()
	stripeServer := httptest.NewServer(fake)
	defer stripeServer.Close()
	log := slog.New(slog.DiscardHandler)
	processor := webhook.NewProcessor(store.New(pool), stripegw.New("sk_test_fake", stripeServer.URL), log)
	server := httptest.NewServer(webhook.NewHandler(secret, processor, log))
	defer server.Close()

	rng := rand.New(rand.NewPCG(*seed, 0))
	events, expected := generate(rng, fake, *numEvents)
	crashing := installCrashes(t, pool, rng, events)

	deliveries := append([]event{}, events...)
	for range len(events) * *duplicatePct / 100 {
		deliveries = append(deliveries, events[rng.IntN(len(events))])
	}
	rng.Shuffle(len(deliveries), func(i, j int) { deliveries[i], deliveries[j] = deliveries[j], deliveries[i] })

	start := time.Now()
	accepted, failed := deliver(t, server.URL, deliveries)
	if len(failed) < crashing {
		t.Errorf("only %d deliveries failed, but %d events were set to crash", len(failed), crashing)
	}
	s := stats{crashes: len(failed), uniqueEvents: len(events)}

	// The "process" is healthy again. Stripe redelivers everything that failed.
	if _, err := pool.Exec(context.Background(), `DELETE FROM crash_events`); err != nil {
		t.Fatal(err)
	}
	acceptedRetries, stillFailing := deliver(t, server.URL, failed)
	s.elapsed = time.Since(start)
	if len(stillFailing) > 0 {
		t.Errorf("%d retries failed", len(stillFailing))
	}

	s.totalSent = len(deliveries) + len(failed)
	measure(t, pool, events, expected, accepted+acceptedRetries, &s)
	report(t, s)

	if s.doubleCounted != 0 || s.lost != 0 || s.ledgerSum != 0 || s.unbalanced != 0 {
		t.Error("the ledger is wrong")
	}
	if s.totalSent != s.uniqueEvents+s.duplicatesIgnored+s.crashes {
		t.Error("the numbers of deliveries do not add up")
	}
}

// generate creates exactly n events, as histories of separate payments, and
// registers their settlements at the fake Stripe.
func generate(rng *rand.Rand, fake *stripefake.Server, n int) ([]event, []expectation) {
	var events []event
	var expected []expectation
	for len(events) < n {
		p := len(expected)
		var want expectation
		step := 0
		add := func(eventType, object string, posts bool, effect func()) {
			if len(events) == n {
				return // the last history may be cut short
			}
			id := fmt.Sprintf("evt_%d_%d", p, step)
			body := fmt.Sprintf(`{"id":%q,"object":"event","type":%q,"created":%d,"data":{"object":%s}}`,
				id, eventType, 1766000000+step, object)
			events = append(events, event{id: id, payment: p, step: step, body: []byte(body), posts: posts})
			step++
			effect()
		}
		noEffect := func() {}

		gross := 100 + rng.Int64N(100_000)
		fee := gross*29/1000 + 30
		intent := func(status string, received int64) string {
			return fmt.Sprintf(`{"id":"pi_%d","amount":%d,"amount_received":%d,"currency":"usd","status":%q}`, p, gross, received, status)
		}
		charge := func(txn string, refunded int64) string {
			return fmt.Sprintf(`{"id":"ch_%d","payment_intent":"pi_%d","currency":"usd","balance_transaction":%s,"amount_refunded":%d}`, p, p, txn, refunded)
		}
		txn := fmt.Sprintf("txn_%d", p)
		quoted := `"` + txn + `"`
		fake.AddBalanceTransaction(stripefake.BalanceTransaction{
			ID: txn, Type: "charge", Amount: gross, Fee: fee, Net: gross - fee, Currency: "usd", Created: 1766000000,
		})

		if rng.IntN(5) == 0 { // a declined first attempt
			add("payment_intent.payment_failed", intent("requires_payment_method", 0), false, noEffect)
		}
		if rng.IntN(2) == 0 { // settled at once, or a moment later
			add("charge.succeeded", charge(quoted, 0), true, func() { want.fees = fee })
		} else {
			add("charge.succeeded", charge("null", 0), false, noEffect)
			add("charge.updated", charge(quoted, 0), true, func() { want.fees = fee })
		}
		add("payment_intent.succeeded", intent("succeeded", gross), true, func() { want.revenue = -gross })
		if rng.IntN(3) == 0 { // up to three partial refunds
			refunded := int64(0)
			for range 1 + rng.IntN(3) {
				refunded += 1 + rng.Int64N(gross/4)
				add("charge.refunded", charge(quoted, refunded), false, func() { want.refunds = refunded })
			}
		}
		expected = append(expected, want)
	}
	return events, expected
}

// installCrashes makes PostgreSQL kill the connection of chosen events during
// COMMIT, after the event is marked processed and all ledger lines are written. To
// the service this looks like a crash, and all of the work must disappear.
//
// Some crashes are tied to the event row and some to the journal entry. If the two
// were ever written in separate transactions, one of them would survive.
func installCrashes(t *testing.T, pool *pgxpool.Pool, rng *rand.Rand, events []event) int {
	t.Helper()
	ids, tables := []string{}, []string{}
	for _, i := range rng.Perm(len(events))[:len(events)**crashPct/100] {
		table := "webhook_events"
		if events[i].posts && rng.IntN(2) == 0 {
			table = "journal_entries"
		}
		ids = append(ids, events[i].id)
		tables = append(tables, table)
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		CREATE TABLE crash_events (id TEXT PRIMARY KEY, at_table TEXT NOT NULL);
		CREATE FUNCTION crash_at_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF EXISTS (SELECT 1 FROM crash_events WHERE id = NEW.stripe_event_id AND at_table = TG_TABLE_NAME) THEN
				PERFORM pg_terminate_backend(pg_backend_pid());
				PERFORM pg_sleep(5); -- wait for the termination to arrive
			END IF;
			RETURN NULL;
		END $$;
		CREATE CONSTRAINT TRIGGER crash_at_commit AFTER UPDATE ON webhook_events
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
			WHEN (NEW.status = 'processed') EXECUTE FUNCTION crash_at_commit();
		CREATE CONSTRAINT TRIGGER crash_at_commit AFTER INSERT ON journal_entries
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION crash_at_commit()`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO crash_events SELECT * FROM unnest($1::text[], $2::text[])`, ids, tables); err != nil {
		t.Fatal(err)
	}
	return len(ids)
}

// deliver posts all events concurrently over HTTP. It returns how many were
// accepted, and those that were answered with a 500.
func deliver(t *testing.T, url string, events []event) (int, []event) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: *workers}}
	defer client.CloseIdleConnections()

	var (
		accepted atomic.Int64
		mu       sync.Mutex
		failed   []event
		wg       sync.WaitGroup
	)
	queue := make(chan event)
	for range *workers {
		wg.Go(func() {
			for e := range queue {
				switch status, err := post(client, url, e.body); {
				case err != nil:
					t.Errorf("deliver %s: %v", e.id, err)
				case status == http.StatusOK:
					accepted.Add(1)
				case status == http.StatusInternalServerError:
					mu.Lock()
					failed = append(failed, e)
					mu.Unlock()
				default:
					t.Errorf("deliver %s: status %d", e.id, status)
				}
			}
		})
	}
	for _, e := range events {
		queue <- e
	}
	close(queue)
	wg.Wait()
	return int(accepted.Load()), failed
}

func post(client *http.Client, url string, body []byte) (int, error) {
	signed := stripewebhook.GenerateTestSignedPayload(&stripewebhook.UnsignedPayload{Payload: body, Secret: secret})
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(signed.Payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Stripe-Signature", signed.Header)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, err
}

// measure reads the results back from the database.
func measure(t *testing.T, pool *pgxpool.Pool, events []event, expected []expectation, accepted int, s *stats) {
	t.Helper()
	ctx := context.Background()

	// An event was out of order if an earlier event of the same payment was
	// processed after it.
	processedAt := map[string]time.Time{}
	rows, err := pool.Query(ctx, `SELECT stripe_event_id, processed_at FROM webhook_events WHERE status = 'processed'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			t.Fatal(err)
		}
		processedAt[id] = at
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	s.duplicatesIgnored = accepted - len(processedAt)

	latePredecessor := map[int]time.Time{} // per payment: latest processing time of the steps so far
	for _, e := range events {             // generated in true order within each payment
		at, ok := processedAt[e.id]
		if !ok {
			s.lost++
			continue
		}
		if latest := latePredecessor[e.payment]; latest.After(at) {
			s.outOfOrder++
		} else {
			latePredecessor[e.payment] = at
		}
	}

	// Compare each payment with its expected amounts. Each of these accounts is
	// touched by one kind of event only, so too much means double-counted and
	// too little means lost. The other two accounts follow from the zero sum,
	// and are checked as totals below.
	got := make([]expectation, len(expected))
	rows, err = pool.Query(ctx, `
		SELECT substr(e.payment_intent_id, 4)::int,
		       coalesce(sum(l.amount) FILTER (WHERE l.account = 'revenue'), 0)::bigint,
		       coalesce(sum(l.amount) FILTER (WHERE l.account = 'stripe_fees'), 0)::bigint,
		       coalesce(sum(l.amount) FILTER (WHERE l.account = 'refunds_expense'), 0)::bigint
		FROM journal_entries e JOIN ledger_lines l ON l.entry_id = e.id
		GROUP BY e.payment_intent_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p int
		var x expectation
		if err := rows.Scan(&p, &x.revenue, &x.fees, &x.refunds); err != nil {
			t.Fatal(err)
		}
		got[p] = x
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for p, want := range expected {
		for _, pair := range [][2]int64{
			{-got[p].revenue, -want.revenue}, {got[p].fees, want.fees}, {got[p].refunds, want.refunds},
		} {
			switch {
			case pair[0] > pair[1]:
				s.doubleCounted++
			case pair[0] < pair[1]:
				s.lost++
			}
		}
	}

	if err := pool.QueryRow(ctx, `
		SELECT coalesce(sum(ledger_sum), 0)::bigint, coalesce(sum(unbalanced_entries), 0)::bigint
		FROM ledger_check`).Scan(&s.ledgerSum, &s.unbalanced); err != nil {
		t.Fatal(err)
	}
}

func report(t *testing.T, s stats) {
	t.Helper()
	var b strings.Builder
	line := func(name string, value any) { fmt.Fprintf(&b, "%-22s %v\n", name, value) }
	line("total_sent", s.totalSent)
	line("unique_events", s.uniqueEvents)
	line("duplicates_ignored", s.duplicatesIgnored)
	line("crashes_recovered", s.crashes)
	line("out_of_order_handled", s.outOfOrder)
	line("double_counted", s.doubleCounted)
	line("lost", s.lost)
	line("ledger_sum", s.ledgerSum)
	line("unbalanced_entries", s.unbalanced)
	line("elapsed", s.elapsed.Round(time.Millisecond))
	line("deliveries_per_second", int(float64(s.totalSent)/s.elapsed.Seconds()))
	t.Logf("fault injection (seed %d, %d workers)\n%s", *seed, *workers, b.String())
}
