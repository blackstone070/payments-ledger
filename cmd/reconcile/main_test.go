package main

import (
	"testing"
	"time"
)

func TestParseWindow(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	tests := []struct{ name, from, to, wantFrom, wantTo string }{
		{"defaults", "", "", "2026-01-09T11:55:00Z", "2026-01-10T11:55:00Z"},
		{"explicit", "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z", "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"},
		{"only to", "", "2026-01-02T00:00:00Z", "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"},
	}
	for _, tt := range tests {
		from, to, err := parseWindow(tt.from, tt.to, day, 5*time.Minute, now)
		if err != nil || from.Format(time.RFC3339) != tt.wantFrom || to.Format(time.RFC3339) != tt.wantTo {
			t.Errorf("%s: got %v to %v, error %v", tt.name, from, to, err)
		}
	}
	for _, bad := range [][2]string{{"yesterday", ""}, {"", "x"}, {"2026-01-02T00:00:00Z", "2026-01-01T00:00:00Z"}} {
		if _, _, err := parseWindow(bad[0], bad[1], day, 0, now); err == nil {
			t.Errorf("parseWindow(%q, %q) succeeded", bad[0], bad[1])
		}
	}
}
