package webhook

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	stripewebhook "github.com/stripe/stripe-go/v87/webhook"
)

const testSecret = "whsec_test"

type stubStore struct {
	saved    []Event
	applied  []Effects
	applyErr error
	failure  error
}

func (s *stubStore) SaveEvent(_ context.Context, e Event) (bool, error) {
	s.saved = append(s.saved, e)
	return false, nil
}

func (s *stubStore) ApplyEvent(_ context.Context, _ string, e Effects) error {
	s.applied = append(s.applied, e)
	return s.applyErr
}

func (s *stubStore) RecordFailure(_ context.Context, _ string, cause error) error {
	s.failure = cause
	return nil
}

func serve(store Store, body, signature string) int {
	log := slog.New(slog.DiscardHandler)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", strings.NewReader(body))
	if signature != "" {
		req.Header.Set("Stripe-Signature", signature)
	}
	rec := httptest.NewRecorder()
	NewHandler(testSecret, NewProcessor(store, nil, log), log).ServeHTTP(rec, req)
	return rec.Code
}

func sign(body, secret string, at time.Time) string {
	return stripewebhook.GenerateTestSignedPayload(&stripewebhook.UnsignedPayload{
		Payload: []byte(body), Secret: secret, Timestamp: at,
	}).Header
}

const unknownEvent = `{"id":"evt_1","object":"event","type":"customer.created","created":1766000000,"data":{"object":{}}}`

func TestSignatureVerification(t *testing.T) {
	now := time.Now()
	valid := sign(unknownEvent, testSecret, now)
	tests := []struct {
		name, body, signature string
		want                  int
	}{
		{"valid", unknownEvent, valid, 200},
		{"missing signature", unknownEvent, "", 400},
		{"malformed signature", unknownEvent, "nonsense", 400},
		{"wrong secret", unknownEvent, sign(unknownEvent, "whsec_other", now), 400},
		{"expired", unknownEvent, sign(unknownEvent, testSecret, now.Add(-6*time.Minute)), 400},
		{"tampered body", strings.Replace(unknownEvent, "evt_1", "evt_2", 1), valid, 400},
		{"signed but not JSON", "hello", sign("hello", testSecret, now), 400},
		{"signed but not an event", "{}", sign("{}", testSecret, now), 400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &stubStore{}
			if got := serve(store, tt.body, tt.signature); got != tt.want {
				t.Errorf("status = %d, want %d", got, tt.want)
			}
			if stored := len(store.saved) > 0; stored != (tt.want == 200) {
				t.Errorf("event stored = %v", stored)
			}
		})
	}
}

func TestUnknownEventIsStoredAndIgnored(t *testing.T) {
	store := &stubStore{}
	serve(store, unknownEvent, sign(unknownEvent, testSecret, time.Now()))
	if len(store.applied) != 1 || !store.applied[0].Ignored {
		t.Errorf("applied = %+v", store.applied)
	}
	if string(store.saved[0].Payload) != unknownEvent {
		t.Error("the raw payload was changed")
	}
}

func TestProcessingFailureAsksStripeToRetry(t *testing.T) {
	store := &stubStore{applyErr: errors.New("database down")}
	if got := serve(store, unknownEvent, sign(unknownEvent, testSecret, time.Now())); got != 500 {
		t.Errorf("status = %d, want 500", got)
	}
	if store.failure == nil {
		t.Error("failure was not recorded")
	}
}
