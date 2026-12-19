package main

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOwnerFiltersPostgres(t *testing.T) {
	f := setupManual(t)
	id := f.publish(strings.ToUpper(f.owner))
	list := func(params string) string {
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, httptest.NewRequestWithContext(f.ctx, "GET", "/ads?"+params, nil))
		require.Equal(t, 200, w.Code)
		return w.Body.String()
	}
	for _, owner := range []string{f.owner, strings.ToUpper(f.owner), f.alias(), strings.ReplaceAll(f.owner, "-", "")} {
		items := list("user_id=" + url.QueryEscape(owner))
		require.Equal(t, 1, strings.Count(items, `"id":`))
		require.Contains(t, items, fmt.Sprintf(`"id":%d`, id))
	}
	require.JSONEq(t, `{"ads":[]}`, list("user_id=bad"))
	for _, pattern := range []string{"l_mp", "l%p"} {
		require.Contains(t, list("title="+url.QueryEscape(pattern)), `"title":"lamp"`)
	}
}
