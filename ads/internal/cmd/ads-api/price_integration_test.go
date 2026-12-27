package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPriceFiltersPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, db := newDeleteTestStore(t, ctx, deleteTestConfig(t))
	router := Config{}.router(fixtureIdentity, store)
	const owner = "aaaaaaaa-0000-0000-0000-000000000001"
	const large = 1<<53 + 1
	prices := []int64{math.MinInt64, math.MinInt32 - 1, math.MinInt32, -1, 0, 1, math.MaxInt32, math.MaxInt32 + 1, large, math.MaxInt64}
	_, err := db.Exec(ctx, "DELETE FROM ads")
	require.NoError(t, err)
	type item struct {
		ID    int64 `json:"id"`
		Price int64 `json:"price_cents"`
	}
	var all []item
	for i, price := range prices {
		id := int64(i + 1)
		_, err = db.Exec(ctx, `INSERT INTO ads(id,title,price_cents,photo_url,user_id) VALUES($1,'chair',$2,'',$3)`, id, price, owner)
		require.NoError(t, err)
		all = append(all, item{id, price})
	}
	check := func(query string, want []item) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/ads?"+query, nil))
		if want == nil {
			require.Equal(t, 400, w.Code, query)
			require.Empty(t, w.Body.Bytes())
			return
		}
		require.Equal(t, 200, w.Code, query)
		var got struct {
			Ads []item `json:"ads"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.NotNil(t, got.Ads)
		require.ElementsMatch(t, want, got.Ads, query)
	}
	check("", all)
	check("min_price_cents=&max_price_cents=", all)
	check("min_price_cents=0&max_price_cents=0", all)
	check("min_price_cents=1&max_price_cents=-1", []item{})
	check("max_price_cents=%ZZ", nil)
	check("min_price_cents=1;max_price_cents=1", nil)
	check("min_price_cents=1&max_price_cents=%ZZ", nil)
	for i, bound := range prices {
		if bound == 0 {
			continue
		}
		minQuery := fmt.Sprintf("min_price_cents=%d", bound)
		maxQuery := fmt.Sprintf("max_price_cents=%d", bound)
		check(minQuery, all[i:])
		check(maxQuery, all[:i+1])
		check(minQuery+"&"+maxQuery, all[i:i+1])
	}
	for _, bad := range []string{"1.2", "x", "-9223372036854775809", "9223372036854775808"} {
		check("min_price_cents="+bad, nil)
		check("max_price_cents="+bad, nil)
	}
	_, err = db.Exec(ctx, `INSERT INTO ads(id,title,price_cents,photo_url,user_id) VALUES
 (11,'desk',$1,'',$2),(12,'chair',$1,'','bbbbbbbb-0000-0000-0000-000000000002')`, int64(large), owner)
	require.NoError(t, err)
	check("title=HAIR&user_id="+owner+"&min_price_cents=9007199254740993", all[8:])
}

// TestPriceContractPostgres follows the same prices from both writers to
// storage and back onto the wire. A float64 can change either amount by a cent.
func TestPriceContractPostgres(t *testing.T) {
	f := setupManual(t)
	manual := func(body string, status int) []byte {
		t.Helper()
		req := httptest.NewRequestWithContext(f.ctx, "POST", "/ads", strings.NewReader(body))
		req.Header.Set("Authorization", fixtureHeader(f.owner))
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, body)
		return w.Body.Bytes()
	}

	before := f.snapshot()
	for _, fields := range []string{
		`"price":123.45`,
		`"price_cents":12345,"price":123.45`,
		`"price_cents":123.45`,
		`"price":"123.45"`,
		`"price_cents":"12345"`,
		`"price_cents":1e2`,
	} {
		body := `{"title":"desk","photo_url":"",` + fields + `}`
		require.Empty(t, manual(body, 400))
		f.submit("prices", `{"ads":[`+body+`]}`, 400)
		require.Equal(t, before, f.snapshot(), fields)
	}

	const desk = 9007199254740995
	const lamp = 9007199254740993
	var created struct{ ID int64 }
	raw := manual(`{"title":"contract desk","price_cents":9007199254740995,"photo_url":""}`, 201)
	require.NoError(t, json.Unmarshal(raw, &created))
	require.Positive(t, created.ID)
	const batch = `{"ads":[{"title":"contract lamp","price_cents":9007199254740993,"photo_url":""}]}`
	ids := f.submit("prices", batch, 201)
	require.Len(t, ids, 1)
	require.NotEqual(t, created.ID, ids[0])
	require.Equal(t, []persistedAd{
		{created.ID, "contract desk", desk, "", f.owner},
		{ids[0], "contract lamp", lamp, "", f.owner},
	}, f.rows())
	f.checkReceipt("prices", ids)
	f.replay("prices", batch, ids)

	get := func(path string, dest any) {
		t.Helper()
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, httptest.NewRequestWithContext(f.ctx, "GET", path, nil))
		require.Equal(t, 200, w.Code, path)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), dest))
	}
	// Keep raw tokens to distinguish integers, quoted strings and decimals.
	type ad map[string]json.RawMessage
	check := func(row ad, id, cents int64) {
		t.Helper()
		require.Equal(t, strconv.FormatInt(id, 10), string(row["id"]))
		require.Equal(t, strconv.FormatInt(cents, 10), string(row["price_cents"]))
		require.NotContains(t, row, "price")
	}
	for id, cents := range map[int64]int64{created.ID: desk, ids[0]: lamp} {
		var detail ad
		get(fmt.Sprintf("/ads/%d", id), &detail)
		check(detail, id, cents)
		var list struct{ Ads []ad }
		get(fmt.Sprintf("/ads?min_price_cents=%d&max_price_cents=%d", cents, cents), &list)
		require.Len(t, list.Ads, 1)
		check(list.Ads[0], id, cents)
	}

	// Unknown euro filters currently do nothing. A new client must never
	// send them to this route expecting the server to narrow the results.
	for _, unknown := range []string{"min_price=90071992547409.96", "max_price=2.00"} {
		var unfiltered struct{ Ads []struct{ ID int64 } }
		get("/ads?title=contract&"+unknown, &unfiltered)
		var got []int64
		for _, item := range unfiltered.Ads {
			got = append(got, item.ID)
		}
		require.ElementsMatch(t, []int64{created.ID, ids[0]}, got, unknown)
	}
}
