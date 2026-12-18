package auth

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const owner = "aaaaaaaa-0000-0000-0000-000000000001"

func TestIntrospect(t *testing.T) {
	const issuer = "https://issuer.example"
	const now = 1700000000
	for _, tc := range []struct {
		name, key string
		value     any
		valid     bool
	}{
		{"standard token", "aud", "ads-api", true},
		{"other service", "aud", "other", false},
		{"scalar audience case", "aud", "ADS-API", false},
		{"list audience", "aud", []string{"other", "ads-api"}, true},
		{"other audience", "aud", []string{"other"}, false},
		{"list audience case", "aud", []string{"ADS-API"}, false},
		{"empty audience list", "aud", []string{}, false},
		{"missing audience", "aud", nil, false},
		{"wrong issuer", "iss", issuer + "/different", false},
		{"missing issuer", "iss", nil, false},
		{"missing subject", "sub", nil, false},
		{"public name", "sub", "alice", false},
		{"zero UUID", "sub", "00000000-0000-0000-0000-000000000000", false},
		{"noncanonical subject", "sub", strings.ToUpper(owner), false},
		{"active access", "token_use", "access", true},
		{"active access token", "token_use", "access_token", true},
		{"refresh credential", "token_use", "refresh_token", false},
		{"ID credential", "token_use", "id", false},
		{"service credential", "grant_type", "client_credentials", false},
		{"mixed case service credential", "grant_type", "Client_Credentials", false},
		{"missing scope preserves identity", "scope", nil, true},
		{"missing type", "token_type", nil, false},
		{"other token type", "token_type", "MAC", false},
		{"case insensitive bearer", "token_type", "bEaReR", true},
		{"expired at boundary", "exp", now, false},
		{"last valid second", "exp", now + 1, true},
		{"missing expiry", "exp", nil, false},
		{"valid at boundary", "nbf", now, true},
		{"not active yet", "nbf", now + 1, false},
		{"inactive", "active", false, false},
		{"maximum future start", "nbf", int64(math.MaxInt64), false},
		{"oldest expiration", "exp", int64(math.MinInt64), false},
		{"empty scope", "scope", "", true},
		{"scope boundaries", "scope", "!#[]~ ads:import ADS:WRITE", true},
		{"empty proof binding", "cnf", map[string]any{}, false},
		{"bound grant", "cnf", map[string]any{"jkt": "sample"}, false},
		{"unsupported access spelling", "token_use", "ACCESS", false},
		{"unrelated extension", "note", "ok", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := map[string]any{"active": true, "aud": "ads-api", "iss": issuer, "token_type": "Bearer", "sub": owner, "exp": now + 60, "scope": "read ads:write"}
			if tc.value == nil {
				delete(claims, tc.key)
			} else {
				claims[tc.key] = tc.value
			}
			b, err := json.Marshal(claims)
			require.NoError(t, err)
			id, scope, err := identity(b, issuer, now)
			require.NoError(t, err)
			if tc.valid {
				assert.Equal(t, owner, id.String())
				wantScope, _ := claims["scope"].(string)
				assert.Equal(t, wantScope, scope)
			} else {
				assert.Empty(t, id)
				assert.Empty(t, scope)
			}
		})
	}
	for _, payload := range []string{
		"{\"active\":false,\"note\":\"\xff\"}", `{"active":`, `{"active":false,1:2}`,
		`{"active":true,"nbf":1.5}`, `{"active":true,"exp":1e10}`,
		`{"active":true,"exp":9223372036854775808}`, `{"active":true,"aud":null}`,
		`{}`, `[]`, `{"active":true`, `{"active":1}`, `{"active":true,"exp":"42"}`,
		`{"active":true,"sub":3}`, `{"active":true,"aud":["ads-api",2]}`,
		`{"active":true,"exp":1,"aud":123}`, `{"active":true,"exp":1,"nbf":"later"}`,
		`{"active":true,"scope":"ads:write","\u017fcope":"ads:read"}`,
		`{"active":true,"scope":["ads:write"]}`, `{"active":true,"scope":null}`,
		`{"active":true,"iss":42}`, `{"active":true,"token_type":false}`,
		`{"active":true,"grant_type":null}`, `{"active":true,"token_use":1}`,
		`{"active":true,"cnf":null}`, `{"active":true,"cnf":[]}`, `{"active":true,"CNF":{}}`,
		`{"active":true,"cnf":1}`, `{"active":true,"cnf":"proof"}`,
		`{"active":true,"scope":"ads:write  ads:import"}`, `{"active":true,"scope":" ads:import"}`,
		`{"active":true,"scope":"ads:import "}`, `{"active":true,"scope":"ads:write\tads:import"}`,
		`{"active":true,"scope":"a\\b"}`, `{"active":true,"scope":"a\"b"}`,
		`{"active":true,"scope":"a\u007f"}`, `{"active":true,"scope":"\u00e9"}`,
		`{"active":true,"exp":0,"scope":" "}`, `{"active":true,"exp":null}`,
		`{"active":true,"aud":"ads-api","a\u0075d":"ads-api"}`,
		`{"active":false,"active":true}`, `{"active":true,"sub":"x","SUB":"y"}`, `{"active":false}{}`,
	} {
		id, scope, err := identity([]byte(payload), issuer, now)
		assert.Empty(t, id)
		assert.Empty(t, scope)
		assert.ErrorIs(t, err, ErrInvalidResponse, "payload %q", payload)
	}
}
