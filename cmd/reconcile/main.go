// Command reconcile compares the ledger with Stripe for a time window.
//
// Exit status: 0 if they agree, 1 if there are discrepancies, 2 if the
// comparison could not be completed.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/blackstone070/payments-ledger/internal/config"
	"github.com/blackstone070/payments-ledger/internal/reconcile"
	"github.com/blackstone070/payments-ledger/internal/store"
	"github.com/blackstone070/payments-ledger/internal/stripegw"
	"github.com/blackstone070/payments-ledger/migrations"
)

func main() {
	ok, err := run()
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "reconcile:", err)
		os.Exit(2)
	case !ok:
		os.Exit(1)
	}
}

func run() (bool, error) {
	fromFlag := flag.String("from", "", "start of the window, RFC 3339 (default: -window before -to)")
	toFlag := flag.String("to", "", "end of the window, RFC 3339, exclusive (default: -lag ago)")
	window := flag.Duration("window", 24*time.Hour, "length of the window if -from is not set")
	lag := flag.Duration("lag", 5*time.Minute, "skip this much recent time, whose webhooks may still be on the way")
	asJSON := flag.Bool("json", false, "print the report as JSON")
	flag.Parse()

	from, to, err := parseWindow(*fromFlag, *toFlag, *window, *lag, time.Now())
	if err != nil {
		return false, err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	cfg, err := config.Load(".env")
	if err != nil {
		return false, fmt.Errorf("load config: %w", err)
	}
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return false, fmt.Errorf("create database pool: %w", err)
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool, migrations.FS); err != nil {
		return false, fmt.Errorf("migrate database: %w", err)
	}

	report, err := reconcile.Run(ctx, stripegw.New(cfg.StripeSecretKey, cfg.StripeAPIBase), store.New(pool), from, to)
	if err != nil {
		return false, err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(report)
	} else {
		err = report.WriteText(os.Stdout)
	}
	return report.OK, err
}

func parseWindow(fromText, toText string, window, lag time.Duration, now time.Time) (from, to time.Time, err error) {
	to = now.Add(-lag)
	if toText != "" {
		if to, err = time.Parse(time.RFC3339, toText); err != nil {
			return from, to, fmt.Errorf("invalid -to: %w", err)
		}
	}
	from = to.Add(-window)
	if fromText != "" {
		if from, err = time.Parse(time.RFC3339, fromText); err != nil {
			return from, to, fmt.Errorf("invalid -from: %w", err)
		}
	}
	// Stripe's timestamps have a resolution of one second.
	from, to = from.UTC().Truncate(time.Second), to.UTC().Truncate(time.Second)
	if !from.Before(to) {
		return from, to, errors.New("the window is empty: -from must be before -to")
	}
	return from, to, nil
}
