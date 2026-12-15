package http

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
)

func importRequest(body string) *http.Request {
	r := httptest.NewRequest("POST", "/ads/import", strings.NewReader(body))
	r.Header.Set("Authorization", testOwner)
	return r
}

func TestHandlerImportAds(t *testing.T) {
	const batch = `{"ads":[{"title":"bike"},{"title":"scooter"},{"title":"car"}]}`
	for _, tc := range []struct {
		name, owner, body string
		err               error
		status            int
		reply             string
	}{
		{"returns 201 with all generated IDs on success", testOwner, batch, nil, 201, `{"ids":[10,11,12]}`},
		{"passes authenticated user ID as owner for every ad", " " + testOwner + " ", batch, nil, 201, `{"ids":[10,11,12]}`},
		{"returns 201 with empty IDs when body has no ads", testOwner, `{"ads":[]}`, nil, 201, `{"ids":[]}`},
		{"returns 401 when Authorization header is missing", "", "", nil, 401, ""},
		{"returns 400 on invalid body", testOwner, "", nil, 400, ""},
		{"returns 500 and stops on first usecase error", testOwner, batch, errors.New("failed"), 500, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			router := NewRouter(Usecases{ImportAds: func(_ context.Context, r usecase.ImportAdsRequest) ([]domain.AdID, error) {
				calls++
				require.Equal(t, domain.UserID(testOwner), r.OwnerID)
				require.Equal(t, []usecase.ImportItem{{Title: "bike"}, {Title: "scooter"}, {Title: "car"}}, r.Ads)
				return []domain.AdID{10, 11, 12}, tc.err
			}})
			w := httptest.NewRecorder()
			r := importRequest(tc.body)
			r.Header.Set("Authorization", tc.owner)
			router.ServeHTTP(w, r)
			require.Equal(t, tc.status, w.Code)
			if tc.body == batch {
				require.Equal(t, 1, calls)
			} else {
				require.Zero(t, calls)
			}
			if tc.reply == "" {
				require.Empty(t, w.Body.Bytes())
			} else {
				require.JSONEq(t, tc.reply, w.Body.String())
			}
		})
	}
}

func TestImportAdsBody(t *testing.T) {
	send := func(input, owner, media string) (*httptest.ResponseRecorder, []usecase.ImportItem) {
		var writes []usecase.ImportItem
		router := NewRouter(Usecases{ImportAds: func(ctx context.Context, req usecase.ImportAdsRequest) ([]domain.AdID, error) {
			require.Equal(t, domain.UserID(testOwner), req.OwnerID)
			writes = req.Ads
			ids := make([]domain.AdID, len(writes))
			for i := range ids {
				ids[i] = domain.AdID(9 - i)
			}
			return ids, nil
		}})
		req := httptest.NewRequest(http.MethodPost, "/ads/import", strings.NewReader(input))
		// Call the router directly so the HTTP transport cannot trim the header first.
		if owner != "" {
			req.Header.Set("Authorization", owner)
		}
		if media != "" {
			req.Header.Set("Content-Type", media)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec, writes
	}

	for _, tc := range []struct {
		name   string
		owner  string
		input  string
		status int
	}{
		{"missing caller before decode", "", "{", 401},
		{"blank caller before decode", " \t ", "{", 401},
		{"top array", testOwner, "[]", 400},
		{"scalar", testOwner, "1", 400}, {"ads object", testOwner, `{"ads":{}}`, 400},
		{"price decimal", testOwner, `{"ads":[{"price_cents":1.0}]}`, 400},
		{"price exponent", testOwner, `{"ads":[{"price_cents":1e2}]}`, 400},
		{"bad owner", "broken", `{"ads":[{}]}`, 400},
		{"title NUL", testOwner, `{"ads":[{},{"title":"\u0000"}]}`, 400},
		{"photo NUL", testOwner, `{"ads":[{"photo_url":"\u0000"}]}`, 400},
		{"folded duplicate", testOwner, `{"ads":[],"adſ":null}`, 400},
		{"malformed", testOwner, "{", 400},
		{"unknown field", testOwner, `{"extra":true}`, 400},
		{"owner override", testOwner, `{"ads":[{},{"user_id":"other"}]}`, 400},
		{"wrong type", testOwner, `{"ads":[{},{"price_cents":"1"}]}`, 400},
		{"overflow", testOwner, `{"ads":[{},{"price_cents":9223372036854775808}]}`, 400},
		{"underflow", testOwner, `{"ads":[{},{"price_cents":-9223372036854775809}]}`, 400},
		{"null body", testOwner, "null", 201},
		{"missing array", testOwner, "{}", 201},
		{"null array", testOwner, `{"ads":null}`, 201},
		{"empty batch accepts nonblank owner", "invalid", `{"ads":[]}`, 201},
		{"rejects trailing value", testOwner, `{} {"ads":[{}]}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, writes := send(tc.input, tc.owner, "application/json")
			require.Empty(t, writes)
			require.Equal(t, tc.status, rec.Code)
			if tc.status == http.StatusCreated {
				require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				require.JSONEq(t, `{"ids":[]}`, rec.Body.String())
			} else {
				require.Empty(t, rec.Body.Bytes())
			}
		})
	}

	const batch = `{"ads":[null, {}, {"title":null,"price_cents":null,"photo_url":null},
		{"Title":"low","price_cents":-9223372036854775808},{"title":"high","price_cents":9223372036854775807}]}`
	for _, media := range []string{"", "text/plain"} {
		rec, writes := send(batch, "  "+testOwner+"\t", media)
		require.Equal(t, http.StatusCreated, rec.Code)
		require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		require.JSONEq(t, `{"ids":[9,8,7,6,5]}`, rec.Body.String())
		require.Equal(t, []usecase.ImportItem{
			{}, {}, {},
			{Title: "low", PriceCents: math.MinInt64},
			{Title: "high", PriceCents: math.MaxInt64},
		}, writes)
	}

	t.Run("repeated_item_fields", func(t *testing.T) {
		w, items := send(`{"adſ":[{"title":"bike","Title":null,"price_cents":3,"Price_Cents":null,"photo_url":"p","Photo_url":null},{"title":"a","Title":"b"}]}`, testOwner, "")
		require.Equal(t, 201, w.Code)
		require.Equal(t, []usecase.ImportItem{{Title: "bike", PriceCents: 3, PhotoURL: "p"}, {Title: "b"}}, items)
	})
	t.Run("cross_item_defaults", func(t *testing.T) {
		w, items := send(`{"ads":[{"title":"a","price_cents":5,"photo_url":"p"},{},null,{"title":null},{"price_cents":3},{"title":"b","price_cents":1,"photo_url":"q"}]}`, testOwner, "")
		require.Equal(t, 201, w.Code)
		require.Equal(t, []usecase.ImportItem{{Title: "a", PriceCents: 5, PhotoURL: "p"}, {}, {}, {}, {PriceCents: 3}, {Title: "b", PriceCents: 1, PhotoURL: "q"}}, items)
	})
}

func TestImportLimits(t *testing.T) {
	const one = `{"ads":[{}]}`
	var calls int
	var received string
	var fail error
	h := newImportHandler(func(ctx context.Context, r usecase.ImportAdsRequest) ([]domain.AdID, error) {
		calls++
		received = r.Key
		if fail != nil {
			return nil, fail
		}
		return make([]domain.AdID, len(r.Ads)), nil
	})
	send := func(body string, want int, keys ...string) {
		t.Helper()
		r := importRequest(body)
		for _, key := range keys {
			r.Header.Add("Idempotency-Key", key)
		}
		r.ContentLength = -1
		r.TransferEncoding = []string{"chunked"}
		w := httptest.NewRecorder()
		before := calls
		middleware.RequireAuth(http.HandlerFunc(h.serve)).ServeHTTP(w, r)
		require.Equal(t, want, w.Code)
		if want >= 400 {
			require.Empty(t, w.Body.Bytes())
		}
		if want == 503 {
			require.Equal(t, "1", w.Header().Get("Retry-After"))
		} else {
			require.Empty(t, w.Header().Get("Retry-After"))
		}
		if want >= 400 && fail == nil {
			require.Equal(t, before, calls)
		}
		require.Empty(t, h.uploads)
		require.Empty(t, h.writes)
	}
	fiveHundred := `{"ads":[` + strings.Repeat("{},", 499) + "{}"
	send(fiveHundred+"]}", 201)
	send(fiveHundred+",]}", 400)
	send(fiveHundred+",{}]}", 413)
	send(fiveHundred+",1e309]}", 413)
	send(fiveHundred+" \n, \t{\"title\":", 413)
	send(fiveHundred+",\"unfinished", 413)
	send(fiveHundred+", \n]}", 400)
	send(fiveHundred+" {}]}", 400)
	send(fiveHundred+",{},oops", 413)
	send(one+strings.Repeat(" ", 1<<20-len(one)), 201)
	send(one+strings.Repeat(" ", 1<<20-len(one)+1), 413)
	send(`{"ads":[],"Ads":[{}]}`, 400)
	for _, keys := range [][]string{{""}, {"a", "a"}, {"a,b"}, {"x y"}, {"a/b"}, {"å"}, {strings.Repeat("x", 129)}} {
		send(one, 400, keys...)
	}
	for _, key := range []string{"A", "x.9_-", strings.Repeat("z", 128)} {
		send("{}", 201, key)
		require.Equal(t, key, received)
	}
	fail = dao.ErrImportConflict
	send(one, 409, "k")
	fail = dao.ErrBadReceipt
	send(one, 500, "k")
	fail = usecase.ErrImportBusy
	send(one, 503)
	fail = context.DeadlineExceeded
	send(one, 500)
	fail = errors.New("commit failed")
	send(one, 500)
	fail = nil
	normal := h.save
	h.save = func(context.Context, usecase.ImportAdsRequest) ([]domain.AdID, error) { panic("write failed") }
	require.Panics(t, func() {
		middleware.RequireAuth(http.HandlerFunc(h.serve)).ServeHTTP(httptest.NewRecorder(), importRequest(one))
	})
	require.Empty(t, h.writes)
	require.Empty(t, h.uploads)
	h.save = normal
	send(one, 201)
}

func TestImportValidationCapacity(t *testing.T) {
	const one = `{"ads":[{}]}`
	var calls atomic.Int32
	h := newImportHandler(func(ctx context.Context, r usecase.ImportAdsRequest) ([]domain.AdID, error) {
		calls.Add(1)
		return []domain.AdID{1}, nil
	})
	entered := make(chan struct{}, 8)
	ready := make(chan struct{})
	release := sync.OnceFunc(func() { close(ready) })
	h.decode = func(data []byte) ([]usecase.ImportItem, int) {
		items, status := decodeImport(data)
		select {
		case entered <- struct{}{}:
		case <-ready:
		}
		<-ready
		return items, status
	}
	results := make(chan int, 9)
	send := func() {
		w := httptest.NewRecorder()
		middleware.RequireAuth(http.HandlerFunc(h.serve)).ServeHTTP(w, importRequest(one))
		results <- w.Code
	}
	pending := 0
	start := func() {
		pending++
		go send()
	}
	// A result means ServeHTTP returned. Unblock validation and join every
	// outstanding request even if an assertion fails while both gates are full.
	defer func() {
		release()
		timeout := time.After(2 * time.Second)
		for pending > 0 {
			select {
			case <-results:
				pending--
			case <-timeout:
				t.Errorf("%d uploads still running after cleanup", pending)
				return
			}
		}
	}()
	for range 8 {
		start()
	}
	for range 8 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("eight uploads did not reach validation")
		}
	}
	require.Zero(t, calls.Load())
	start()
	select {
	case status := <-results:
		pending--
		require.Equal(t, 503, status)
	case <-time.After(time.Second):
		t.Fatal("excess upload queued")
	}
	// Simulate two other validated uploads taking both slots in the meantime.
	h.writes <- struct{}{}
	h.writes <- struct{}{}
	freeWrites := sync.OnceFunc(func() {
		<-h.writes
		<-h.writes
	})
	defer freeWrites()
	release()
	timeout := time.After(2 * time.Second)
	for pending > 0 {
		select {
		case status := <-results:
			pending--
			require.Equal(t, 503, status)
		case <-timeout:
			t.Fatalf("write admission queued %d validated uploads", pending)
		}
	}
	require.Zero(t, calls.Load())
	freeWrites()
	require.Empty(t, h.uploads)
	h.decode = decodeImport
	reserve := h.reserveWrite
	h.reserveWrite = func() bool {
		require.Len(t, h.uploads, 1, "keep upload until write admission")
		return reserve()
	}
	send()
	require.Equal(t, 201, <-results)
	h.decode = func([]byte) ([]usecase.ImportItem, int) { panic("validation failed") }
	require.Panics(t, send)
	h.decode = decodeImport
	ctx, cancel := context.WithCancel(t.Context())
	h.decode = func(data []byte) ([]usecase.ImportItem, int) { cancel(); return decodeImport(data) }
	w := httptest.NewRecorder()
	middleware.RequireAuth(http.HandlerFunc(h.serve)).ServeHTTP(w, importRequest(one).WithContext(ctx))
	require.Equal(t, 503, w.Code)
	require.Equal(t, int32(1), calls.Load())
	require.Empty(t, h.uploads)
	require.Empty(t, h.writes)
}
