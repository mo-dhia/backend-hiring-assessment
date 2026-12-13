package main

import (
	"net/http"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

// The supplied user client uses the process default transport. Install the
// limits once, before serving requests, and only in the ads executable.
func init() {
	http.DefaultTransport = identityTransport(http.DefaultTransport)
}

func identityTransport(base http.RoundTripper) http.RoundTripper {
	transport, ok := base.(*http.Transport)
	if !ok {
		return base
	}

	t := transport.Clone()
	if t.MaxIdleConnsPerHost == 0 {
		t.MaxIdleConnsPerHost = usecase.MaxIdentityLookups
	}
	// A dial can outlive the request that started it.
	if t.MaxConnsPerHost == 0 {
		t.MaxConnsPerHost = usecase.MaxIdentityLookups
	}
	return t
}
