package ledger

import (
	"errors"
	"testing"
	"time"
)

var now = time.Now()

func TestBuildersProduceBalancedEntries(t *testing.T) {
	entries := map[string]Entry{
		"payment":                 Payment(now, "pi_1", "usd", 1999),
		"settlement":              Settlement(now, "pi_1", "ch_1", "txn_1", "usd", 1999, 88, 1911),
		"settlement without fee":  Settlement(now, "pi_1", "ch_1", "txn_1", "usd", 1999, 0, 1999),
		"settlement all fee":      Settlement(now, "pi_1", "ch_1", "txn_1", "usd", 50, 50, 0),
		"fee larger than payment": Settlement(now, "pi_1", "ch_1", "txn_1", "usd", 20, 30, -10),
		"refund":                  Refund(now, "pi_1", "ch_1", "usd", 500, 800),
	}
	for name, entry := range entries {
		if err := entry.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValidateRejectsBadEntries(t *testing.T) {
	// Net disagrees with gross minus fee.
	err := Settlement(now, "pi_1", "ch_1", "txn_1", "usd", 1999, 88, 1999).Validate()
	if !errors.Is(err, ErrUnbalanced) {
		t.Errorf("err = %v, want ErrUnbalanced", err)
	}
	if Payment(now, "pi_1", "usd", 0).Validate() == nil {
		t.Error("zero payment accepted")
	}
	if Payment(now, "", "usd", 5).Validate() == nil {
		t.Error("entry without a payment accepted")
	}
	oneLine := Payment(now, "pi_1", "usd", 5)
	oneLine.Lines = oneLine.Lines[:1]
	if oneLine.Validate() == nil {
		t.Error("single-line entry accepted")
	}
}
