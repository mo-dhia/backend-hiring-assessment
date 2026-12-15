package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPriceFiltersPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, db := newDeleteTestStore(t, ctx, deleteTestConfig(t))
	router := Config{}.router(store)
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
