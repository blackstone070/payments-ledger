// Package config loads settings from the environment.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

type Config struct {
	HTTPAddr        string
	DatabaseURL     string
	StripeSecretKey string
	WebhookSecret   string
	StripeAPIBase   string // empty means api.stripe.com
}

// Load reads dotenvPath if it exists, then validates the environment.
func Load(dotenvPath string) (Config, error) {
	if err := loadDotenv(dotenvPath); err != nil {
		return Config{}, err
	}
	cfg := Config{
		HTTPAddr:        os.Getenv("HTTP_ADDR"),
		DatabaseURL:     os.Getenv("DATABASE_URL"),
		StripeSecretKey: os.Getenv("STRIPE_SECRET_KEY"),
		WebhookSecret:   os.Getenv("STRIPE_WEBHOOK_SECRET"),
		StripeAPIBase:   os.Getenv("STRIPE_API_BASE"),
	}
	if cfg.HTTPAddr == "" {
		cfg.HTTPAddr = "localhost:8080"
	}
	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("DATABASE_URL is required")
	}
	// This project must never move real money, so only test keys are accepted.
	if !strings.HasPrefix(cfg.StripeSecretKey, "sk_test_") &&
		!strings.HasPrefix(cfg.StripeSecretKey, "rk_test_") {
		return Config{}, errors.New("STRIPE_SECRET_KEY must be a test-mode key (sk_test_... or rk_test_...)")
	}
	return cfg, nil
}

// RequireWebhookSecret is checked by the server only. Without a secret, anyone
// could post fake payment events.
func (c Config) RequireWebhookSecret() error {
	if !strings.HasPrefix(c.WebhookSecret, "whsec_") {
		return errors.New("STRIPE_WEBHOOK_SECRET is required (whsec_..., printed by `stripe listen`)")
	}
	return nil
}

// loadDotenv supports plain KEY=VALUE lines and # comment lines. Variables
// that are already set are left alone.
func loadDotenv(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open dotenv: %w", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			// The line itself may hold a secret, so it is not printed.
			return fmt.Errorf("%s: found a line that is not KEY=VALUE", path)
		}
		key = strings.TrimSpace(key)
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		if err := os.Setenv(key, strings.TrimSpace(value)); err != nil {
			return fmt.Errorf("set %s: %w", key, err)
		}
	}
	return scanner.Err()
}
