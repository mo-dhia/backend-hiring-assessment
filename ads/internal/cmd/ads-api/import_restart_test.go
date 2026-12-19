package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestImportRollbackPostgres(t *testing.T) {
	f := setupImport(t)
	// Frozen v1 vector. Keep the receipt bytes independent of the current
	// request encoder and SQL checksum function.
	f.exec(`INSERT INTO ads (id,title,price_cents,photo_url,user_id) VALUES
 (9007199254740993,'bike',9007199254740993,'photo',$1),
 (9007199254740994,'desk',-1,'',$1),(4,'boundary',2147483648,'',$1)`, batchOwner)
	f.exec(`INSERT INTO import_receipts(owner_id,key_hash,request_hash,item_count,ad_ids,completed_at,result_hash)
 VALUES($1,decode('3bfc269594ef649228e9a74bab00f042efc91d5acc6fbee31a382e80d42388fe','hex'),
 decode('0fe92f76b289bdd31b5e71f1f0fb9d38a09a4f2f5bb954d86d4fc052bf69108f','hex'),
 2,'[9007199254740993,9007199254740994]','2000-01-01 00:00:00+00',
 decode('8d573cadde9cb4f7c36bad597c3793986e9f9c628fff10d001d4f708f6095207','hex'))`, batchOwner)
	f.exec("ALTER SEQUENCE ads_id_seq RESTART WITH 9007199254740995")
	first := f.pool(f.db.Config().Copy())
	s := httptest.NewServer(Config{}.router(fixtureIdentity, first))
	defer s.Close()
	client := s.Client()
	client.Timeout = 2 * time.Second
	send := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(f.ctx, "POST", s.URL+"/ads/import", strings.NewReader(batchJSON))
		require.NoError(t, err)
		req.Header.Set("Authorization", fixtureHeader(batchOwner))
		req.Header.Set("Idempotency-Key", "restart")
		return client.Do(req)
	}
	resp, err := send()
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close()) // Caller never read the returned IDs.
	f.countReceipts(2)
	rows := f.rows()
	require.Len(t, rows, 4)
	before := f.snapshot()
	s.Close()
	require.NoError(t, first.Close())
	offline, err := send()
	if offline != nil {
		offline.Body.Close()
	}
	require.Error(t, err)
	require.Equal(t, before, f.snapshot())
	f.router = Config{}.router(fixtureIdentity, f.pool(f.db.Config().Copy()))
	f.replay("restart", batchJSON, []int64{rows[2].ID, rows[3].ID})
	f.replay("v1", batchJSON, []int64{firstGenerated, firstGenerated + 1})
	f.submit("restart", "{}", 409)
	for query, want := range map[string][]int64{
		"min_price_cents=2147483648":                            {4, rows[0].ID, rows[2].ID},
		"max_price_cents=2147483648":                            {1, 2, 4, 4294967297, rows[1].ID, rows[3].ID},
		"min_price_cents=2147483648&max_price_cents=2147483648": {4},
	} {
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, httptest.NewRequestWithContext(f.ctx, "GET", "/ads?"+query, nil))
		require.Equal(t, 200, w.Code)
		var result struct{ Ads []struct{ ID int64 } }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		var ids []int64
		for _, ad := range result.Ads {
			ids = append(ids, ad.ID)
		}
		require.ElementsMatch(t, want, ids)
	}
	require.Equal(t, before, f.snapshot())
}
