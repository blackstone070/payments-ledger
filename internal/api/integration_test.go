package api_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/blackstone070/payments-ledger/internal/api"
	"github.com/blackstone070/payments-ledger/internal/payments"
	"github.com/blackstone070/payments-ledger/internal/store"
	"github.com/blackstone070/payments-ledger/internal/stripefake"
	"github.com/blackstone070/payments-ledger/internal/stripegw"
	"github.com/blackstone070/payments-ledger/internal/testdb"
)

// env is the whole service: real HTTP, real PostgreSQL and the real Stripe SDK,
// with only Stripe's server replaced.
type env struct {
	url    string
	pool   *pgxpool.Pool
	stripe *stripefake.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := testdb.New(t)
	fake := stripefake.New()
	stripeServer := httptest.NewServer(fake)
	t.Cleanup(stripeServer.Close)

	log := slog.New(slog.DiscardHandler)
	db := store.New(pool)
	service := payments.NewService(db, stripegw.New("sk_test_fake", stripeServer.URL), log)
	server := httptest.NewServer(api.NewHandler(service, http.NotFoundHandler(), db.Ping, log))
	t.Cleanup(server.Close)
	return &env{url: server.URL, pool: pool, stripe: fake}
}

type result struct {
	status   int
	body     string
	replayed bool
}

// post is safe to call from any goroutine, so it uses Error, not Fatal.
func (e *env) post(t *testing.T, key, body string) result {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.url+"/v1/payments", strings.NewReader(body))
	if err != nil {
		t.Error(err)
		return result{}
	}
	req.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return result{}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Error(err)
	}
	return result{resp.StatusCode, string(b), resp.Header.Get("Idempotent-Replayed") == "true"}
}

func (e *env) assertCounts(t *testing.T, stripeIntents, localPayments int) {
	t.Helper()
	if got := e.stripe.Created(); got != stripeIntents {
		t.Errorf("PaymentIntents at Stripe = %d, want %d", got, stripeIntents)
	}
	var got int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM payments`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != localPayments {
		t.Errorf("rows in payments = %d, want %d", got, localPayments)
	}
}

func (e *env) keyStatus(t *testing.T, key string) string {
	t.Helper()
	var status string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT status FROM idempotency_keys WHERE key = $1`, key).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

const validBody = `{"amount":1999,"currency":"usd","description":"Book"}`

func TestCreatePayment(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	got := e.post(t, "k1", validBody)
	want := `{"id":"pi_fake_1","amount":1999,"currency":"usd","status":"requires_payment_method","client_secret":"pi_fake_1_secret_fake"}`
	if got.status != http.StatusCreated || got.body != want || got.replayed {
		t.Errorf("got %+v", got)
	}
	if status := e.keyStatus(t, "k1"); status != "completed" {
		t.Errorf("key status = %q", status)
	}
	e.assertCounts(t, 1, 1)
}

func TestDuplicateRetryReplaysResponse(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.post(t, "k1", validBody)
	// The same request with different formatting is still the same request.
	second := e.post(t, "k1", `{ "currency": "USD", "description": "Book", "amount": 1999 }`)
	if second.status != first.status || second.body != first.body || !second.replayed {
		t.Errorf("first %+v, second %+v", first, second)
	}
	if n := len(e.stripe.Requests()); n != 1 {
		t.Errorf("Stripe received %d requests, want 1", n)
	}
	e.assertCounts(t, 1, 1)
}

func TestMismatchedPayloadConflicts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.post(t, "k1", validBody)
	got := e.post(t, "k1", `{"amount":5000,"currency":"usd","description":"Book"}`)
	if got.status != http.StatusConflict || !strings.Contains(got.body, "idempotency_key_reused") {
		t.Errorf("got %+v", got)
	}
	e.assertCounts(t, 1, 1)
}

func TestConcurrentDuplicatesCreateOnePayment(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	const n = 25
	results := make([]result, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { results[i] = e.post(t, "k1", validBody) })
	}
	wg.Wait()

	fresh := 0
	for _, r := range results {
		switch {
		case r.status == http.StatusCreated && !r.replayed:
			fresh++
		case r.status == http.StatusCreated:
		case r.status == http.StatusConflict && strings.Contains(r.body, "idempotency_key_in_progress"):
		default:
			t.Errorf("unexpected result %+v", r)
		}
	}
	if fresh != 1 {
		t.Errorf("%d requests did the work, want 1", fresh)
	}
	if n := len(e.stripe.Requests()); n != 1 {
		t.Errorf("Stripe received %d requests, want 1", n)
	}
	e.assertCounts(t, 1, 1)
}

func TestRejectionIsStoredAndReplayed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.stripe.FailNext(stripefake.Failure{
		StatusCode: 400, Type: "invalid_request_error", Code: "amount_too_small", Message: "Amount too small.",
	})
	first := e.post(t, "k1", validBody)
	second := e.post(t, "k1", validBody)
	if first.status != http.StatusBadRequest || !strings.Contains(first.body, "amount_too_small") {
		t.Errorf("first = %+v", first)
	}
	if second.status != first.status || second.body != first.body || !second.replayed {
		t.Errorf("second = %+v, want a replay of %+v", second, first)
	}
	if status := e.keyStatus(t, "k1"); status != "failed" {
		t.Errorf("key status = %q", status)
	}
	e.assertCounts(t, 0, 0)
}

// Stripe creates the PaymentIntent, but we never see the success response.
func TestRetryAfterUnknownOutcomeDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.stripe.FailNext(stripefake.Failure{StatusCode: 503, Type: "api_error", AfterCreate: true})

	first := e.post(t, "k1", validBody)
	if first.status != http.StatusServiceUnavailable {
		t.Errorf("first = %+v, want 503", first)
	}
	e.assertCounts(t, 1, 0)

	second := e.post(t, "k1", validBody)
	if second.status != http.StatusCreated || !strings.Contains(second.body, `"pi_fake_1"`) {
		t.Errorf("second = %+v, want the original PaymentIntent", second)
	}
	e.assertCounts(t, 1, 1)
}

// The process dies after Stripe answers but before the result is stored. An
// aborted commit leaves the database in the same state: the key is claimed, no
// result is stored, and nobody releases the lease.
func TestRetryAfterCrashDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `
		CREATE FUNCTION crash() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'simulated crash'; END $$;
		CREATE TRIGGER crash BEFORE INSERT ON payments FOR EACH ROW EXECUTE FUNCTION crash()`); err != nil {
		t.Fatal(err)
	}
	if got := e.post(t, "k1", validBody); got.status != http.StatusServiceUnavailable {
		t.Errorf("crashed request = %+v, want 503", got)
	}
	e.assertCounts(t, 1, 0)

	// "Restart" the service. Until the lease expires, retries are told to wait.
	if _, err := e.pool.Exec(ctx, `DROP TRIGGER crash ON payments`); err != nil {
		t.Fatal(err)
	}
	if got := e.post(t, "k1", validBody); !strings.Contains(got.body, "idempotency_key_in_progress") {
		t.Errorf("retry during lease = %+v, want in progress", got)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE idempotency_keys SET locked_until = now()`); err != nil {
		t.Fatal(err)
	}
	if got := e.post(t, "k1", validBody); got.status != http.StatusCreated || !strings.Contains(got.body, `"pi_fake_1"`) {
		t.Errorf("retry after lease = %+v, want the original PaymentIntent", got)
	}
	e.assertCounts(t, 1, 1)
}

func TestHealth(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	resp, err := http.Get(e.url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d", resp.StatusCode)
	}
}
