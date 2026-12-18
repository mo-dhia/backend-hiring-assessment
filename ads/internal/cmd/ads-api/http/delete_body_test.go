package http

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

type deleteRecorder struct {
	*httptest.ResponseRecorder
	deadlines    []time.Time
	setup, clear error
}

func (w *deleteRecorder) SetReadDeadline(d time.Time) error {
	w.deadlines = append(w.deadlines, d)
	if d.IsZero() {
		return w.clear
	}
	return w.setup
}

type cancelAtEOF struct{ context.CancelFunc }

func (b cancelAtEOF) Read([]byte) (int, error) { b.CancelFunc(); return 0, io.EOF }
func (b cancelAtEOF) Close() error             { return nil }

func TestDeleteRequestBody(t *testing.T) {
	t.Run("canceled_at_eof", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := httptest.NewRequestWithContext(ctx, "DELETE", "/ads/1", nil)
		r.Header.Set("Authorization", fixtureBearer)
		r.ProtoMajor = 2
		r.Body = cancelAtEOF{cancel}
		w := &deleteRecorder{ResponseRecorder: httptest.NewRecorder()}
		calls := 0
		NewRouter(verifyFixture, Usecases{DeleteAd: func(context.Context, domain.AdID, domain.UserID) error { calls++; return nil }}).ServeHTTP(w, r)
		require.Equal(t, http.StatusInternalServerError, w.Code)
		require.Empty(t, w.Header().Values("Retry-After"))
		require.Empty(t, w.Header().Values("WWW-Authenticate"))
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Len(t, w.deadlines, 2)
		require.True(t, w.deadlines[1].IsZero())
		require.Empty(t, w.Body.Bytes())
		require.Zero(t, calls)
	})
	t.Run("shared_budget", testDeleteBudget)
	t.Run("streams", testDeleteStreams)
	fail := errors.New("deadline failed")
	for _, tc := range []struct {
		name         string
		lengths      []string
		encoding     string
		setup, clear error
		status       int
	}{
		{"single_zero", []string{"0"}, "", nil, nil, 204},
		{"duplicate_zero", []string{"0", "0"}, "", nil, nil, 400},
		{"malformed", []string{"wrong"}, "", nil, nil, 400},
		{"combined", []string{"0, 0"}, "", nil, nil, 400},
		{"empty", []string{""}, "", nil, nil, 400},
		{"padded", []string{" 0 "}, "", nil, nil, 400},
		{"noncanonical", []string{"00"}, "", nil, nil, 400},
		{"signed", []string{"+0"}, "", nil, nil, 400},
		{"negative", []string{"-0"}, "", nil, nil, 400},
		{"positive", []string{"1"}, "", nil, nil, 400},
		{"coding", nil, "chunked", nil, nil, 400},
		{"unsupported", nil, "", http.ErrNotSupported, nil, 500},
		{"setup", nil, "", fail, nil, 500},
		{"clear", nil, "", nil, fail, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			router := NewRouter(verifyFixture, Usecases{DeleteAd: func(context.Context, domain.AdID, domain.UserID) error {
				calls++
				return nil
			}})
			r := httptest.NewRequest("DELETE", "/ads/1", nil)
			r.ProtoMajor = 2
			r.Body = io.NopCloser(strings.NewReader(""))
			r.Header.Set("Authorization", fixtureBearer)
			if tc.lengths != nil {
				r.Header["Content-Length"] = tc.lengths
			}
			if tc.encoding != "" {
				r.Header.Set("Transfer-Encoding", tc.encoding)
			}
			w := &deleteRecorder{ResponseRecorder: httptest.NewRecorder(), setup: tc.setup, clear: tc.clear}
			start := time.Now()
			router.ServeHTTP(w, r)
			require.Equal(t, tc.status, w.Code)
			require.Empty(t, w.Body.Bytes())
			for _, h := range []string{"Connection", "Retry-After", "WWW-Authenticate"} {
				require.Empty(t, w.Header().Values(h))
			}
			if tc.status == 204 {
				require.Equal(t, 1, calls)
				require.Len(t, w.deadlines, 2)
				require.False(t, w.deadlines[0].Before(start.Add(2*time.Second)))
				require.False(t, w.deadlines[0].After(time.Now().Add(2*time.Second)))
				require.True(t, w.deadlines[1].IsZero())
			} else {
				require.Zero(t, calls)
			}
		})
	}
}

type streamResponse struct {
	http.ResponseWriter
	status int
}

func (w *streamResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *streamResponse) WriteHeader(code int)        { w.status = code; w.ResponseWriter.WriteHeader(code) }

type observedStream struct {
	io.ReadCloser
	started chan<- int
}

func (b observedStream) Read(p []byte) (int, error) {
	b.started <- len(p)
	return b.ReadCloser.Read(p)
}

// The client omits Content-Length on an open pipe. Reproduce the parsed
// zero declaration and the positive header on END_STREAM at the handler
// boundary. The stream, reset and read deadline still use real HTTP/2.
func testDeleteStreams(t *testing.T) {
	var calls atomic.Int32
	router := NewRouter(verifyFixture, Usecases{DeleteAd: func(context.Context, domain.AdID, domain.UserID) error {
		calls.Add(1)
		return nil
	}})
	started := make(chan int, 1)
	done := make(chan string, 1)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("case")
		if r.ProtoMajor != 2 {
			t.Error("expected HTTP/2")
		}
		switch name {
		case "positive":
			if r.ContentLength != 0 {
				t.Error("expected END_STREAM")
			}
			r.Header.Set("Content-Length", "1")
		case "unknown":
			if r.ContentLength != -1 {
				t.Error("expected an open stream of unknown length")
			}
		case "reset", "timeout", "data", "empty":
			ctx, cancel := context.WithTimeout(r.Context(), 250*time.Millisecond)
			defer cancel()
			r = r.WithContext(ctx)
			r.ContentLength = 0
			r.Header.Set("Content-Length", "0")
			r.Body = observedStream{r.Body, started}
		}
		result := &streamResponse{ResponseWriter: w}
		router.ServeHTTP(result, r)
		if name != "empty" && name != "completed" && result.status != 400 {
			t.Errorf("%s returned %d, want 400", name, result.status)
		}
		done <- r.RemoteAddr
	}))
	s.EnableHTTP2 = true
	s.StartTLS()
	defer s.Close()
	client := s.Client()
	var peer string
	exercise := func(name string) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		var body io.Reader
		var writer *io.PipeWriter
		if name != "completed" && name != "positive" {
			body, writer = io.Pipe()
		}
		req, err := http.NewRequestWithContext(ctx, "DELETE", s.URL+"/ads/1?case="+name, body)
		require.NoError(t, err)
		req.Header.Set("Authorization", fixtureBearer)
		before := calls.Load()
		type result struct {
			resp *http.Response
			err  error
		}
		reply := make(chan result, 1)
		go func() {
			resp, err := client.Do(req)
			reply <- result{resp, err}
		}()
		if writer != nil {
			defer writer.Close()
			if name != "unknown" {
				select {
				case size := <-started:
					require.Equal(t, 1, size)
				case <-done:
					t.Fatalf("%s finished before checking EOF", name)
				case <-ctx.Done():
					t.Fatalf("%s did not start reading", name)
				}
			}
			switch name {
			case "reset":
				cancel()
			case "data":
				_, err = writer.Write([]byte("x"))
				require.NoError(t, err)
			case "empty", "unknown":
				require.NoError(t, writer.Close())
			}
		}
		select {
		case remote := <-done:
			if peer == "" {
				peer = remote
			}
			require.Equal(t, peer, remote, name)
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not finish", name)
		}
		if writer != nil {
			_ = writer.Close()
		}
		got := <-reply
		if name == "completed" || name == "empty" {
			require.Equal(t, before+1, calls.Load(), name)
		} else {
			require.Equal(t, before, calls.Load(), name)
		}
		if name == "reset" {
			require.ErrorIs(t, got.err, context.Canceled)
		} else if name != "timeout" || got.err == nil {
			require.NoError(t, got.err, name)
			status := 400
			if name == "completed" || name == "empty" {
				status = 204
			}
			require.Equal(t, status, got.resp.StatusCode, name)
			require.Empty(t, got.resp.Header.Values("Retry-After"))
			require.Empty(t, got.resp.Header.Values("WWW-Authenticate"))
			b, err := io.ReadAll(got.resp.Body)
			require.NoError(t, got.resp.Body.Close())
			require.NoError(t, err)
			require.Empty(t, b)
		}
	}
	for _, name := range []string{"completed", "unknown", "positive", "data", "timeout", "reset", "empty", "completed"} {
		exercise(name)
	}
}

// Both HTTP/2 requests have declared zero bytes but have not ended the stream.
func testDeleteBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadlines := make(chan time.Time, 3)
		router := NewRouter(verifyFixture, Usecases{DeleteAd: func(ctx context.Context, _ domain.AdID, _ domain.UserID) error {
			end, _ := ctx.Deadline()
			deadlines <- end
			return nil
		}})
		serve := func(ctx context.Context, body io.ReadCloser) *deleteRecorder {
			r := httptest.NewRequestWithContext(ctx, "DELETE", "/ads/1", nil)
			r.Header.Set("Authorization", fixtureBearer)
			r.ProtoMajor = 2
			r.Body = body
			w := &deleteRecorder{ResponseRecorder: httptest.NewRecorder()}
			router.ServeHTTP(w, r)
			return w
		}
		start := time.Now()
		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var pipes []*io.PipeWriter
		done := make(chan *deleteRecorder, 2)
		for _, ctx := range []context.Context{short, t.Context()} {
			reader, writer := io.Pipe()
			pipes = append(pipes, writer)
			defer writer.Close()
			go func() { done <- serve(ctx, reader) }()
		}
		synctest.Wait()
		attempt, stop := context.WithCancel(t.Context())
		defer stop()
		busy := serve(attempt, cancelAtEOF{stop})
		require.NoError(t, attempt.Err(), "an excess request must not read the stream")
		require.Equal(t, 503, busy.Code)
		require.Equal(t, "1", busy.Header().Get("Retry-After"))
		require.Empty(t, busy.deadlines)
		require.Empty(t, busy.Header().Values("Cache-Control"))
		require.Empty(t, busy.Header().Values("WWW-Authenticate"))
		malformed := httptest.NewRequest("DELETE", "/ads/1", strings.NewReader("x"))
		malformed.Header.Set("Authorization", fixtureBearer)
		rejected := httptest.NewRecorder()
		router.ServeHTTP(rejected, malformed)
		require.Equal(t, 400, rejected.Code)
		require.Equal(t, "close", rejected.Header().Get("Connection"))
		require.Empty(t, deadlines)

		time.Sleep(250 * time.Millisecond)
		for i, writer := range pipes {
			require.NoError(t, writer.Close())
			w := <-done
			require.Equal(t, 204, w.Code)
			end := start.Add(time.Duration(i+1) * time.Second)
			require.Equal(t, []time.Time{end, {}}, w.deadlines)
			require.Equal(t, end, <-deadlines)
			if i == 0 {
				// With one stream still open, cancellation must release the other slot.
				ctx, cancel := context.WithCancel(t.Context())
				require.Equal(t, 500, serve(ctx, cancelAtEOF{cancel}).Code)
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.Empty(t, deadlines)
				require.Equal(t, 204, serve(t.Context(), http.NoBody).Code)
				<-deadlines
			}
		}
	})
}
