// Command server runs the payments API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/blackstone070/payments-ledger/internal/api"
	"github.com/blackstone070/payments-ledger/internal/config"
	"github.com/blackstone070/payments-ledger/internal/payments"
	"github.com/blackstone070/payments-ledger/internal/store"
	"github.com/blackstone070/payments-ledger/internal/stripegw"
	"github.com/blackstone070/payments-ledger/internal/webhook"
	"github.com/blackstone070/payments-ledger/migrations"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// os.Exit skips deferred calls, so the real work lives in run.
	if err := run(log); err != nil {
		log.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load(".env")
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.RequireWebhookSecret(); err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("create database pool: %w", err)
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool, migrations.FS); err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}

	db := store.New(pool)
	gateway := stripegw.New(cfg.StripeSecretKey, cfg.StripeAPIBase)
	service := payments.NewService(db, gateway, log)
	processor := webhook.NewProcessor(db, gateway, log)
	stripeWebhook := webhook.NewHandler(cfg.WebhookSecret, processor, log)

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           api.NewHandler(service, stripeWebhook, db.Ping, log),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      45 * time.Second, // longer than the Stripe call plus the final write
		IdleTimeout:       60 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.HTTPAddr)
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	// Let running requests finish, so a deploy does not interrupt payments.
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}
