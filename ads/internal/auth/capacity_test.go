package auth

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntrospectCapacity(t *testing.T) {
	t.Run("dial", testDial)
	t.Run("handshake", testHandshake)
	t.Run("admission", testAdmission)
	t.Run("timeout", testTimeout)
	t.Run("earlier_deadline", testEarlierDeadline)
	t.Run("expiry_during_body", testExpiryDuringBody)
}

func testDial(t *testing.T) {
	c, err := NewClient(testConfig(issuer+"/verify"), nil)
	require.NoError(t, err)
	dial := c.http.Transport.(*http.Transport).DialContext
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	// The transport can dial without the request's deadline. Advance the
	// virtual clock after the dialer starts its own timer, before connect.
	for _, delay := range []time.Duration{500 * time.Millisecond, time.Second} {
		synctest.Test(t, func(t *testing.T) {
			started := false
			trace := &httptrace.ClientTrace{ConnectStart: func(_, _ string) {
				started = true
				time.Sleep(delay)
				synctest.Wait()
			}}
			ctx := httptrace.WithClientTrace(context.Background(), trace)
			conn, err := dial(ctx, "tcp4", listener.Addr().String())
			if conn != nil {
				conn.Close()
			}
			require.True(t, started)
			if delay < time.Second {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
		})
	}
}

func testExpiryDuringBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := NewClient(testConfig(issuer+"/verify"), nil)
		require.NoError(t, err)
		// The virtual clock starts at a whole second. Deliver the body
		// exactly at expiry, well inside the one-second verification budget.
		time.Sleep(750 * time.Millisecond)
		c.http.Transport = inspectRequest(func(*http.Request) (*http.Response, error) {
			body := grantUntil(time.Now().Unix() + 1)
			reader, writer := io.Pipe()
			go func() {
				defer writer.Close()
				time.Sleep(250 * time.Millisecond)
				io.WriteString(writer, body)
			}()
			return &http.Response{
				StatusCode: http.StatusOK, ProtoMajor: 1, ProtoMinor: 1,
				Header:        http.Header{"Content-Type": {"application/json"}},
				ContentLength: int64(len(body)), Body: reader,
			}, nil
		})
		deny(t, c, "expires", nil)
	})
}

func testHandshake(t *testing.T) {
	// Keep the first handshake stuck until the next request has succeeded.
	release := make(chan struct{})
	var handshakes atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, grant())
	}))
	srv.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		if handshakes.Add(1) == 1 {
			<-release
		}
		return nil, nil
	}}
	srv.StartTLS()
	defer srv.Close()
	defer close(release)
	c := testClient(t, srv)
	c.http.Transport.(*http.Transport).MaxConnsPerHost = 1
	deny(t, c, "first", ErrUnavailable)
	require.EqualValues(t, 1, handshakes.Load())
	allow(t, c, "retry")
	require.EqualValues(t, 2, handshakes.Load())
}

func testAdmission(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	closed := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.PostFormValue("token") == "blocked" {
			close(entered)
			select {
			case <-r.Context().Done():
				close(closed)
			case <-time.After(4 * time.Second):
				t.Error("client left request open")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, grant())
	}))
	defer srv.Close()
	c := testClient(t, srv)
	require.Equal(t, 16, cap(c.slots))
	// Reserve all but one slot so the test needs only one stalled TLS call.
	for range 15 {
		c.slots <- struct{}{}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type outcome struct {
		id, scope string
		err       error
	}
	result := make(chan outcome, 1)
	go func() {
		id, scope, err := c.Introspect(ctx, "blocked")
		result <- outcome{id.String(), scope, err}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not reach issuer")
	}
	deny(t, c, "busy", ErrCapacity)
	canceled, stop := context.WithCancel(t.Context())
	stop()
	expired, finish := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer finish()
	checkStopped := func(ctx context.Context, want error) {
		t.Helper()
		id, scope, err := c.Introspect(ctx, "stopped")
		require.Empty(t, id)
		require.Empty(t, scope)
		require.Equal(t, want, err)
		require.EqualValues(t, 1, calls.Load(), "stopped callers must not reach the issuer")
	}
	// Both outcomes take precedence over capacity.
	checkStopped(canceled, context.Canceled)
	checkStopped(expired, ErrUnavailable)
	cancel()
	select {
	case got := <-result:
		require.Equal(t, outcome{err: context.Canceled}, got)
	case <-time.After(2 * time.Second):
		t.Fatal("caller cancellation did not end verification")
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("issuer still waiting after cancellation")
	}
	checkStopped(canceled, context.Canceled)
	checkStopped(expired, ErrUnavailable)
	allow(t, c, "recovered")
	require.EqualValues(t, 2, calls.Load())
}

func testEarlierDeadline(t *testing.T) {
	c, err := NewClient(testConfig(issuer+"/verify"), nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	want, _ := ctx.Deadline()
	var dispatched bool
	c.http.Transport = inspectRequest(func(req *http.Request) (*http.Response, error) {
		dispatched = true
		got, ok := req.Context().Deadline()
		require.True(t, ok)
		require.Equal(t, want, got)
		return nil, context.DeadlineExceeded
	})
	id, scope, err := c.Introspect(ctx, "deadline")
	require.Empty(t, id)
	require.Empty(t, scope)
	require.Equal(t, ErrUnavailable, err)
	require.True(t, dispatched)
}

func testTimeout(t *testing.T) {
	var stalled atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("token") == "stall" {
			stalled.Store(r.RemoteAddr)
			select {
			case <-r.Context().Done():
			case <-time.After(4 * time.Second):
				t.Error("timeout left a live request")
			}
			return
		}
		assert.NotEqual(t, stalled.Load(), r.RemoteAddr)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, grant())
	}))
	defer srv.Close()
	c := testClient(t, srv)
	start := time.Now()
	deny(t, c, "stall", ErrUnavailable)
	elapsed := time.Since(start)
	require.NotNil(t, stalled.Load())
	require.GreaterOrEqual(t, elapsed, time.Second)
	require.Less(t, elapsed, 3*time.Second)
	allow(t, c, "recovered")
}
