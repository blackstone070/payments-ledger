package demo

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/blackstone070/payments-ledger/internal/reconcile"
)

type client struct {
	t    *testing.T
	demo *Demo
	url  string
}

func newClient(t *testing.T) *client {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL must be set in CI")
		}
		t.Skip("set TEST_DATABASE_URL to run integration tests")
	}
	ctx := context.Background()
	schema := "test_" + strings.ToLower(rand.Text())
	d, err := New(ctx, url, schema, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := d.pool.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
			t.Error(err)
		}
		d.Close()
	})
	d.limit = newLimiter(1e6, 1e6)
	server := httptest.NewServer(d.Handler())
	t.Cleanup(server.Close)
	return &client{t, d, server.URL}
}

// call sends a request and decodes the answer into out, unless out is nil.
func (c *client) call(method, path, body string, wantStatus int, out any) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.url+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Idempotency-Key", rand.Text())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		c.t.Fatalf("%s %s = %d %s, want %d", method, path, resp.StatusCode, data, wantStatus)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			c.t.Fatalf("%s: %v", data, err)
		}
	}
}

func (c *client) createPayment() string {
	c.t.Helper()
	var p struct{ ID string }
	c.call("POST", "/v1/payments", `{"amount":2000,"currency":"usd"}`, 201, &p)
	return p.ID
}

func (c *client) deliver(path, body string) map[string]int {
	c.t.Helper()
	var deliveries []delivery
	c.call("POST", path, body, 200, &deliveries)
	counts := map[string]int{}
	for _, d := range deliveries {
		counts[d.Result]++
	}
	return counts
}

func (c *client) balances() map[string]int64 {
	c.t.Helper()
	var s stateResponse
	c.call("GET", "/demo/state", "", 200, &s)
	if s.Totals.LedgerSum != 0 || s.Totals.UnbalancedEntries != 0 {
		c.t.Errorf("ledger is not balanced: %+v", s.Totals)
	}
	result := map[string]int64{}
	for _, a := range s.Accounts {
		result[a.Account] = a.Balance
	}
	return result
}

func (c *client) reconcileOK() bool {
	c.t.Helper()
	var report reconcile.Report
	c.call("POST", "/demo/reconcile", "{}", 200, &report)
	return report.OK
}

func TestEveryDeliveryModeEndsCorrect(t *testing.T) {
	want := map[string]map[string]int{
		"normal":     {"posted": 2, "no_entry": 1},
		"duplicates": {"posted": 2, "no_entry": 1, "duplicate": 6},
		"reversed":   {"posted": 2, "no_entry": 1},
		"lost":       {"posted": 1, "no_entry": 1, "lost": 1},
	}
	for mode, wantCounts := range want {
		t.Run(mode, func(t *testing.T) {
			c := newClient(t)
			id := c.createPayment()
			got := c.deliver("/demo/pay", `{"payment_id":"`+id+`","delivery":"`+mode+`"}`)
			for result, n := range wantCounts {
				if got[result] != n {
					t.Errorf("deliveries = %v, want %v", got, wantCounts)
					break
				}
			}
			if ok := c.reconcileOK(); ok != (mode != "lost") {
				t.Errorf("reconciliation OK = %v", ok)
			}
			if mode == "lost" {
				c.deliver("/demo/redeliver", "{}")
			}
			c.deliver("/demo/refund", `{"payment_id":"`+id+`","amount":500,"delivery":"`+mode+`"}`)
			if mode == "lost" {
				c.deliver("/demo/redeliver", "{}")
			}

			balances := c.balances()
			for account, amount := range map[string]int64{
				"platform_cash": 1412, "stripe_fees": 88, "refunds_expense": 500, "revenue": -2000, "customer_clearing": 0,
			} {
				if balances[account] != amount {
					t.Errorf("%s = %d, want %d", account, balances[account], amount)
				}
			}
			if !c.reconcileOK() {
				t.Error("reconciliation found discrepancies at the end")
			}
		})
	}
}

func TestForgedWebhookIsRejected(t *testing.T) {
	c := newClient(t)
	if got := c.deliver("/demo/forge", "{}"); got["rejected"] != 1 {
		t.Errorf("deliveries = %v", got)
	}
	if got := c.balances(); len(got) != 0 {
		t.Errorf("balances = %v, want none", got)
	}
}

func TestInvalidActions(t *testing.T) {
	c := newClient(t)
	id := c.createPayment()
	body := `{"payment_id":"` + id + `","amount":2001}`
	c.call("POST", "/demo/refund", body, 409, nil) // not paid yet
	c.call("POST", "/demo/pay", `{"payment_id":"pi_unknown"}`, 404, nil)
	c.call("POST", "/demo/pay", body, 200, nil)
	c.call("POST", "/demo/pay", body, 409, nil)    // paid already
	c.call("POST", "/demo/refund", body, 400, nil) // more than was paid
	c.call("POST", "/demo/redeliver", `{}`, 409, nil)
	c.call("POST", "/demo/pay", `nonsense`, 400, nil)
	c.call("POST", "/webhooks/stripe", `{}`, 405, nil) // not exposed to visitors
}

func TestDemoStartsOverWhenFull(t *testing.T) {
	c := newClient(t)
	c.createPayment()
	c.demo.actions.Store(maxActions - 1)
	id := c.createPayment() // triggers the reset, then works normally
	var s stateResponse
	c.call("GET", "/demo/state", "", 200, &s)
	if s.Totals.Payments != 1 {
		t.Errorf("payments after reset = %d, want 1", s.Totals.Payments)
	}
	c.call("POST", "/demo/pay", `{"payment_id":"`+id+`"}`, 200, nil)
	if !c.reconcileOK() {
		t.Error("reconciliation failed after the reset")
	}
}

func TestPageAndLimiter(t *testing.T) {
	c := newClient(t)
	for _, path := range []string{"/", "/app.js", "/style.css", "/icon.svg", "/healthz"} {
		c.call("GET", path, "", 200, nil)
	}
	c.demo.limit = newLimiter(1, 2)
	now := c.demo.limit.last.Add(-time.Millisecond) // a request that was overtaken
	for i, want := range []bool{true, true, false} {
		if got := c.demo.limit.allow(now); got != want {
			t.Errorf("request %d allowed = %v", i+1, got)
		}
	}
	if !c.demo.limit.allow(now.Add(2 * time.Second)) {
		t.Error("the limiter did not recover")
	}
}
