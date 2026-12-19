package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAcceptsOnlyTestModeKeys(t *testing.T) {
	tests := map[string]bool{
		"sk_test_abc": true,
		"rk_test_abc": true,
		"sk_live_abc": false,
		"":            false,
	}
	for key, wantOK := range tests {
		t.Run(key, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "postgres://x")
			t.Setenv("STRIPE_SECRET_KEY", key)
			_, err := Load("does-not-exist")
			if (err == nil) != wantOK {
				t.Fatalf("Load() error = %v, want ok = %v", err, wantOK)
			}
		})
	}
}

func TestDotenvDoesNotOverrideEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	content := "# comment\n\nDATABASE_URL=postgres://file?a=b\nSTRIPE_SECRET_KEY=sk_test_file\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// t.Setenv restores the original value afterwards, so use it to register
	// DATABASE_URL for cleanup before unsetting it.
	t.Setenv("DATABASE_URL", "")
	os.Unsetenv("DATABASE_URL")
	t.Setenv("STRIPE_SECRET_KEY", "sk_test_env")

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseURL != "postgres://file?a=b" {
		t.Errorf("DatabaseURL = %q", cfg.DatabaseURL)
	}
	if cfg.StripeSecretKey != "sk_test_env" {
		t.Errorf("StripeSecretKey = %q, want the environment to win", cfg.StripeSecretKey)
	}
}

func TestRequireWebhookSecret(t *testing.T) {
	if (Config{WebhookSecret: "whsec_x"}).RequireWebhookSecret() != nil {
		t.Error("valid secret rejected")
	}
	if (Config{}).RequireWebhookSecret() == nil {
		t.Error("missing secret accepted")
	}
}
