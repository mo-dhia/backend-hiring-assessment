//go:build unix

package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	mockdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/mock"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/httpserver"
)

type shutdownLog struct {
	entries chan string
	release chan struct{}
}

func (l shutdownLog) Write(p []byte) (int, error) {
	line := string(p)
	l.entries <- line
	if strings.Contains(line, "seller username unavailable") {
		<-l.release // Hold the standard logger lock for the duration of shutdown.
	}
	return len(p), nil
}

func TestShutdownDuringUsernameWarning(t *testing.T) {
	// Only the child should receive SIGTERM or redirect the process logger.
	const parent = "ADS_SHUTDOWN_TEST_PARENT"
	if os.Getenv(parent) != fmt.Sprint(os.Getppid()) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestShutdownDuringUsernameWarning$")
		cmd.Env = append(os.Environ(), parent+"="+fmt.Sprint(os.Getpid()))
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		require.Contains(t, string(output), "shutdown completed with blocked warning")
		return
	}

	sink := shutdownLog{entries: make(chan string, 3), release: make(chan struct{})}
	defer close(sink.release)
	log.SetOutput(sink)
	store := mockdao.New(t)
	ad := domain.Ad{ID: 1, UserID: "seller"}
	store.On("GetAdByID", mock.Anything, ad.ID).Return(ad, nil).Once()
	// An invalid URL makes the supplied client fail without a network call.
	router := (Config{IdentityURL: "://invalid"}).router(nil, store)
	done := make(chan error, 1)
	go func() { done <- httpserver.Run(t.Context(), "127.0.0.1:0", router) }()

	// The startup log confirms signal registration. Serve the request directly
	// because the listener may still be binding its ephemeral port.
	require.Contains(t, receive(t, sink.entries), "listening")
	assertUsername(t, detailRequest(t.Context(), router, 1), "null")
	require.Contains(t, receive(t, sink.entries), "seller username unavailable")
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
	select {
	case err := <-done:
		require.NoError(t, err)
		fmt.Println("shutdown completed with blocked warning")
	case <-time.After(6 * time.Second):
		t.Fatal("shutdown blocked behind the seller warning")
	}
}
