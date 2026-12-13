package main

import (
	"os"
	"time"
)

// Config holds everything the API needs to start.
type Config struct {
	// HTTPAddr is the address the API listens on, for example ":8080".
	HTTPAddr string
	// DatabaseURL is the PostgreSQL connection string.
	DatabaseURL string
	// IdentityURL is the base URL of the identity service.
	IdentityURL string
	// IdentityTimeout bounds every call to the identity service.
	IdentityTimeout time.Duration
}

// Load reads the configuration from the environment.
func Load() Config {
	timeout, _ := time.ParseDuration(os.Getenv("IDENTITY_TIMEOUT"))
	return Config{
		HTTPAddr:        text("HTTP_ADDR", ":8080"),
		DatabaseURL:     text("DATABASE_URL", "postgres://ads:ads@localhost:5432/ads?sslmode=disable"),
		IdentityURL:     text("IDENTITY_URL", "http://localhost:8081"),
		IdentityTimeout: identityTimeout(timeout),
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
