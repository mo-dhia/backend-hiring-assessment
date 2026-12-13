package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

func TestIdentityConfig(t *testing.T) {
	t.Setenv("IDENTITY_URL", "")
	assert.Equal(t, "http://localhost:8081", Load().IdentityURL)
	t.Setenv("IDENTITY_URL", "http://users-api:8081")
	assert.Equal(t, "http://users-api:8081", Load().IdentityURL)

	for input, want := range map[string]time.Duration{
		"": 250 * time.Millisecond, "bad": 250 * time.Millisecond,
		"0": 250 * time.Millisecond, "-1s": 250 * time.Millisecond,
		"75ms": 75 * time.Millisecond, "1s": time.Second,
		"2s": 2 * time.Second, "30s": 2 * time.Second,
	} {
		t.Setenv("IDENTITY_TIMEOUT", input)
		assert.Equal(t, want, Load().IdentityTimeout, "IDENTITY_TIMEOUT=%q", input)
	}
}

func TestIdentityTransport(t *testing.T) {
	const limit = usecase.MaxIdentityLookups
	require.Equal(t, 64, limit)
	installed := http.DefaultTransport.(*http.Transport)
	assert.Equal(t, limit, installed.MaxIdleConnsPerHost)
	assert.Equal(t, limit, installed.MaxConnsPerHost)
	assert.GreaterOrEqual(t, installed.MaxIdleConns, limit)

	base := &http.Transport{MaxIdleConnsPerHost: 7, MaxConnsPerHost: 9, IdleConnTimeout: time.Minute}
	clone := identityTransport(base).(*http.Transport)
	require.NotSame(t, base, clone)
	assert.Equal(t, 7, clone.MaxIdleConnsPerHost)
	assert.Equal(t, 9, clone.MaxConnsPerHost)
	assert.Equal(t, time.Minute, clone.IdleConnTimeout)

	custom := &struct{ http.RoundTripper }{}
	assert.Same(t, custom, identityTransport(custom))
}
