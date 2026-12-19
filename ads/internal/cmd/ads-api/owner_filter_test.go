package main

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOwnerFiltersPostgres(t *testing.T) {
	f := setupManual(t)
	f.exec("DELETE FROM ads")
	lamp := f.publish(strings.ToUpper(f.owner))
	bike := f.publish(manualOwner())
	f.exec("UPDATE ads SET title = 'vélo' WHERE id = $1", bike)

	check := func(params string, want ...int64) {
		t.Helper()
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, httptest.NewRequestWithContext(f.ctx, "GET", "/ads?"+params, nil))
		require.Equal(t, 200, w.Code, params)
		var result struct{ Ads []struct{ ID int64 } }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.NotNil(t, result.Ads)
		var ids []int64
		for _, ad := range result.Ads {
			ids = append(ids, ad.ID)
		}
		require.ElementsMatch(t, want, ids, params)
	}
	check("", lamp, bike)
	check("user_id=", lamp, bike)
	check("user_id=bad")
	for _, owner := range []string{f.owner, strings.ToUpper(f.owner), f.alias(), strings.ReplaceAll(f.owner, "-", "")} {
		check("user_id="+url.QueryEscape(owner), lamp)
	}
	check("title=l_mp", lamp)
	check("title=l%25p", lamp)
	check("title=v%C3%A9lo", bike)
	for _, query := range []string{"title=v%E9lo", "title=x%00"} {
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, httptest.NewRequestWithContext(f.ctx, "GET", "/ads?"+query, nil))
		require.Equal(t, 400, w.Code, query)
		require.Empty(t, w.Body.Bytes())
	}
}
