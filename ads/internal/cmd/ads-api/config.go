package main

import (
	"os"
	"time"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/auth"
)

// Config holds everything the API needs to start.
type Config struct {
	// HTTPAddr is the address the API listens on, for example ":8080".
	HTTPAddr string
	// DatabaseURL is the PostgreSQL connection string.
	DatabaseURL string
	// IdentityURL is the base URL of the identity service.
	IdentityURL string
	// IdentityTimeout is the requested lookup timeout. The router applies the limits.
	IdentityTimeout time.Duration
	// Auth configures verification for writes. Empty settings leave only reads enabled.
	Auth auth.Config
}

// Load reads the configuration from the environment.
func Load() Config {
	timeout, _ := time.ParseDuration(os.Getenv("IDENTITY_TIMEOUT"))
	return Config{
		Auth: auth.Config{
			Endpoint:     os.Getenv("ADS_AUTH_INTROSPECTION_URL"),
			Issuer:       os.Getenv("ADS_AUTH_ISSUER"),
			ClientID:     os.Getenv("ADS_AUTH_CLIENT_ID"),
			ClientSecret: os.Getenv("ADS_AUTH_CLIENT_SECRET"),
		},
		HTTPAddr:        text("HTTP_ADDR", ":8080"),
		DatabaseURL:     text("DATABASE_URL", "postgres://ads:ads@localhost:5432/ads?sslmode=disable"),
		IdentityURL:     text("IDENTITY_URL", "http://localhost:8081"),
		IdentityTimeout: timeout,
	}
}

func text(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}

	return fallback
}

// Keep the optional lookup within the server's five-second shutdown window.
func identityTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 250 * time.Millisecond
	}
	return min(timeout, 2*time.Second)
}
