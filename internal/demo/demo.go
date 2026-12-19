// Package demo is a public, interactive showcase. It runs the real payments API,
// webhook handler, ledger and reconciliation on PostgreSQL. Only Stripe is
// replaced, by an in-memory fake, so it needs no keys and moves no money.
//
// All data is throwaway: it is erased at every start, and again after maxActions.
package demo

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/blackstone070/payments-ledger/internal/api"
	"github.com/blackstone070/payments-ledger/internal/payments"
	"github.com/blackstone070/payments-ledger/internal/reconcile"
	"github.com/blackstone070/payments-ledger/internal/store"
	"github.com/blackstone070/payments-ledger/internal/stripefake"
	"github.com/blackstone070/payments-ledger/internal/stripegw"
	"github.com/blackstone070/payments-ledger/internal/webhook"
	"github.com/blackstone070/payments-ledger/migrations"
)

//go:embed web
var webFiles embed.FS

const maxActions = 2000

type Demo struct {
	pool     *pgxpool.Pool
	schema   string
	log      *slog.Logger
	internal *http.Server // plays Stripe: serves its API and receives our webhooks
	baseURL  string
	limit    *limiter

	mu      sync.RWMutex // held for reading by requests, for writing by reset
	env     atomic.Pointer[environment]
	actions atomic.Int64
}

// environment is everything that a reset replaces.
type environment struct {
	started time.Time
	stripe  *stripefake.Server
	gateway *stripegw.Gateway
	store   *store.Store
	api     http.Handler
	webhook http.Handler
	sim     *simulator
}

// New starts the demo in the given database schema, erasing that schema first.
func New(ctx context.Context, databaseURL, schema string, log *slog.Logger) (*Demo, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0") // not reachable from outside
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("listen: %w", err)
	}
	d := &Demo{
		pool: pool, schema: schema, log: log,
		baseURL: "http://" + listener.Addr().String(),
		limit:   newLimiter(10, 40),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) { d.env.Load().stripe.ServeHTTP(w, r) })
	mux.HandleFunc("POST /webhooks/stripe", func(w http.ResponseWriter, r *http.Request) { d.env.Load().webhook.ServeHTTP(w, r) })
	d.internal = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	if err := d.reset(ctx); err != nil {
		listener.Close()
		pool.Close()
		return nil, err
	}
	go func() {
		if err := d.internal.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			log.Error("internal server stopped", "error", err)
		}
	}()
	return d, nil
}

func (d *Demo) Close() {
	d.internal.Close()
	d.pool.Close()
}

// reset erases all data. The ledger cannot be emptied, because it is
// append-only, so the whole schema is replaced.
func (d *Demo) reset(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	name := pgx.Identifier{d.schema}.Sanitize()
	if _, err := d.pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+name+" CASCADE; CREATE SCHEMA "+name); err != nil {
		return fmt.Errorf("recreate schema: %w", err)
	}
	d.pool.Reset() // open connections remember statements for the old tables
	if err := store.Migrate(ctx, d.pool, migrations.FS); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	secret := "whsec_" + rand.Text()
	fake := stripefake.New()
	gateway := stripegw.New("sk_test_demo", d.baseURL)
	db := store.New(d.pool)
	hook := webhook.NewHandler(secret, webhook.NewProcessor(db, gateway, d.log), d.log)
	d.env.Store(&environment{
		started: time.Now(),
		stripe:  fake,
		gateway: gateway,
		store:   db,
		api:     api.NewHandler(payments.NewService(db, gateway, d.log), http.NotFoundHandler(), db.Ping, d.log),
		webhook: hook,
		sim:     newSimulator(d.pool, fake, d.baseURL+"/webhooks/stripe", secret),
	})
	d.actions.Store(0)
	return nil
}

func (d *Demo) Handler() http.Handler {
	static, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err) // the directory is embedded, so this cannot happen
	}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { d.env.Load().api.ServeHTTP(w, r) })
	mux.HandleFunc("GET /demo/state", d.state)

	// The real API, unchanged.
	mux.HandleFunc("POST /v1/payments", d.action(func(env *environment, w http.ResponseWriter, r *http.Request) {
		env.api.ServeHTTP(w, r)
	}))
	mux.HandleFunc("POST /demo/pay", d.action(func(env *environment, w http.ResponseWriter, r *http.Request) {
		var in struct {
			PaymentID string       `json:"payment_id"`
			Delivery  deliveryMode `json:"delivery"`
		}
		if decode(w, r, &in) {
			deliveries, err := env.sim.pay(r.Context(), in.PaymentID, in.Delivery)
			d.reply(w, deliveries, err)
		}
	}))
	mux.HandleFunc("POST /demo/refund", d.action(func(env *environment, w http.ResponseWriter, r *http.Request) {
		var in struct {
			PaymentID string       `json:"payment_id"`
			Amount    int64        `json:"amount"`
			Delivery  deliveryMode `json:"delivery"`
		}
		if decode(w, r, &in) {
			deliveries, err := env.sim.refund(r.Context(), in.PaymentID, in.Amount, in.Delivery)
			d.reply(w, deliveries, err)
		}
	}))
	mux.HandleFunc("POST /demo/redeliver", d.action(func(env *environment, w http.ResponseWriter, r *http.Request) {
		deliveries, err := env.sim.redeliver(r.Context())
		d.reply(w, deliveries, err)
	}))
	mux.HandleFunc("POST /demo/forge", d.action(func(env *environment, w http.ResponseWriter, r *http.Request) {
		deliveries, err := env.sim.forge(r.Context())
		d.reply(w, deliveries, err)
	}))
	mux.HandleFunc("POST /demo/reconcile", d.action(func(env *environment, w http.ResponseWriter, r *http.Request) {
		// No lag: the demo has no webhooks on the way, only lost ones.
		report, err := reconcile.Run(r.Context(), env.gateway, env.store, env.started.Add(-time.Minute), time.Now().Add(time.Minute))
		d.reply(w, report, err)
	}))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}

// action wraps everything that writes: it limits the rate, starts over when the
// demo has grown too large, and keeps a reset from happening midway.
func (d *Demo) action(next func(*environment, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !d.limit.allow(time.Now()) {
			w.Header().Set("Retry-After", "2")
			writeError(w, http.StatusTooManyRequests, "The demo is busy. Try again in a few seconds.")
			return
		}
		if d.actions.Add(1) == maxActions {
			if err := d.reset(context.WithoutCancel(r.Context())); err != nil {
				d.log.Error("reset failed", "error", err)
				d.actions.Store(maxActions - 1) // let the next request try again
				writeError(w, http.StatusInternalServerError, "The demo could not be reset. Try again.")
				return
			}
			d.log.Info("demo data reset")
		}
		d.mu.RLock()
		defer d.mu.RUnlock()
		// Finish even if the visitor leaves, or a payment would stay half delivered.
		next(d.env.Load(), w, r.WithContext(context.WithoutCancel(r.Context())))
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "The request is not valid JSON.")
		return false
	}
	return true
}

func (d *Demo) reply(w http.ResponseWriter, v any, err error) {
	var userErr *userError
	switch {
	case errors.As(err, &userErr):
		writeError(w, userErr.status, userErr.message)
	case err != nil:
		d.log.Error("demo action failed", "error", err)
		writeError(w, http.StatusInternalServerError, "Something went wrong. Try again.")
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"message": message}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // an error means the client has gone away
}

// limiter is a token bucket shared by all visitors.
type limiter struct {
	mu        sync.Mutex
	perSecond float64
	burst     float64
	tokens    float64
	last      time.Time
}

func newLimiter(perSecond, burst float64) *limiter {
	return &limiter{perSecond: perSecond, burst: burst, tokens: burst, last: time.Now()}
}

func (l *limiter) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Concurrent requests can arrive here slightly out of order.
	if elapsed := now.Sub(l.last); elapsed > 0 {
		l.tokens = min(l.burst, l.tokens+elapsed.Seconds()*l.perSecond)
		l.last = now
	}
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}
