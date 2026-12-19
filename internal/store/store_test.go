package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/blackstone070/payments-ledger/internal/payments"
	"github.com/blackstone070/payments-ledger/internal/store"
	"github.com/blackstone070/payments-ledger/internal/testdb"
	"github.com/blackstone070/payments-ledger/migrations"
)

var (
	hashA   = []byte("hash-a")
	hashB   = []byte("hash-b")
	okResp  = payments.Response{StatusCode: 201, Body: []byte(`{"id":"pi_1"}`)}
	payment = payments.Payment{ID: "pi_1", Amount: 1999, Currency: "usd", Status: "requires_payment_method"}
)

func mustClaim(t *testing.T, s *store.Store, key string, lease time.Duration) payments.Claim {
	t.Helper()
	claim, err := s.Claim(context.Background(), key, hashA, lease)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	return claim
}

func TestClaimLifecycle(t *testing.T) {
	t.Parallel()
	s := store.New(testdb.New(t))
	ctx := context.Background()

	claim := mustClaim(t, s, "k", time.Minute)
	if claim.Attempt != 1 || claim.Replay != nil {
		t.Fatalf("first claim = %+v", claim)
	}
	if _, err := s.Claim(ctx, "k", hashA, time.Minute); !errors.Is(err, payments.ErrKeyBusy) {
		t.Errorf("claim while in progress: err = %v, want ErrKeyBusy", err)
	}
	if err := s.Finish(ctx, "k", claim.Attempt, payments.StatusCompleted, okResp, &payment); err != nil {
		t.Fatal(err)
	}
	replay := mustClaim(t, s, "k", time.Minute).Replay
	if replay == nil || replay.StatusCode != 201 || string(replay.Body) != string(okResp.Body) {
		t.Errorf("replay = %+v, want %+v", replay, okResp)
	}
	if _, err := s.Claim(ctx, "k", hashB, time.Minute); !errors.Is(err, payments.ErrKeyReused) {
		t.Errorf("claim with another payload: err = %v, want ErrKeyReused", err)
	}
}

func TestConcurrentClaimsHaveOneWinner(t *testing.T) {
	t.Parallel()
	s := store.New(testdb.New(t))

	race := func(t *testing.T) {
		const n = 20
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				_, errs[i] = s.Claim(context.Background(), "k", hashA, time.Minute)
			})
		}
		wg.Wait()
		winners := 0
		for _, err := range errs {
			if err == nil {
				winners++
			} else if !errors.Is(err, payments.ErrKeyBusy) {
				t.Errorf("unexpected error: %v", err)
			}
		}
		if winners != 1 {
			t.Errorf("winners = %d, want 1", winners)
		}
	}

	t.Run("new key", race)
	if err := s.Release(context.Background(), "k", 1); err != nil {
		t.Fatal(err)
	}
	t.Run("takeover of a released key", race)
}

func TestStaleOwnerCannotFinish(t *testing.T) {
	t.Parallel()
	s := store.New(testdb.New(t))
	ctx := context.Background()

	stale := mustClaim(t, s, "k", 0) // the lease expires at once, as after a crash
	current := mustClaim(t, s, "k", time.Minute)
	if current.Attempt != stale.Attempt+1 {
		t.Fatalf("attempts = %d then %d", stale.Attempt, current.Attempt)
	}
	err := s.Finish(ctx, "k", stale.Attempt, payments.StatusCompleted, okResp, &payment)
	if !errors.Is(err, payments.ErrLeaseLost) {
		t.Errorf("stale Finish: err = %v, want ErrLeaseLost", err)
	}
	if err := s.Release(ctx, "k", stale.Attempt); !errors.Is(err, payments.ErrLeaseLost) {
		t.Errorf("stale Release: err = %v, want ErrLeaseLost", err)
	}
	if err := s.Finish(ctx, "k", current.Attempt, payments.StatusCompleted, okResp, &payment); err != nil {
		t.Errorf("current Finish: %v", err)
	}
}

func TestOldUnfinishedKeyIsNotRetried(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	s := store.New(pool)
	mustClaim(t, s, "k", 0)
	if _, err := pool.Exec(context.Background(),
		`UPDATE idempotency_keys SET created_at = now() - interval '24 hours'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(context.Background(), "k", hashA, time.Minute); !errors.Is(err, payments.ErrKeyExpired) {
		t.Errorf("err = %v, want ErrKeyExpired", err)
	}
}

func TestFinishIsAtomic(t *testing.T) {
	t.Parallel()
	s := store.New(testdb.New(t))
	ctx := context.Background()
	claim := mustClaim(t, s, "k", time.Minute)

	invalid := payment
	invalid.Amount = -1 // violates the CHECK constraint, after the key was updated
	if err := s.Finish(ctx, "k", claim.Attempt, payments.StatusCompleted, okResp, &invalid); err == nil {
		t.Fatal("expected the payment insert to fail")
	}
	// The key update must have been rolled back with it.
	if _, err := s.Claim(ctx, "k", hashA, time.Minute); !errors.Is(err, payments.ErrKeyBusy) {
		t.Errorf("err = %v, want the key to be in progress still", err)
	}
}

func TestMigrateTwiceIsHarmless(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t) // already migrated once
	if err := store.Migrate(context.Background(), pool, migrations.FS); err != nil {
		t.Fatal(err)
	}
}
