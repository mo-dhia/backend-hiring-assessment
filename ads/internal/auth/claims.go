package auth

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/model"
)

var (
	subject = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// RFC 6749 scope tokens use visible ASCII except for quote and backslash.
	scopeList = regexp.MustCompile(`^[\x21\x23-\x5b\x5d-\x7e]+( [\x21\x23-\x5b\x5d-\x7e]+)*$`)
)

// Read exact claim names. Struct decoding would accept duplicate and
// case-insensitive keys, which can give two consumers different identities.
func claims(body []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if start, err := d.Token(); err != nil || start != json.Delim('{') || !utf8.Valid(body) {
		return nil, ErrInvalidResponse
	}
	fields := make(map[string]any)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if !ok || err != nil {
			return nil, ErrInvalidResponse
		}
		for _, claim := range []string{"active", "iss", "sub", "aud", "exp", "nbf", "scope", "token_type", "token_use", "grant_type", "cnf"} {
			if name != claim && strings.EqualFold(name, claim) {
				return nil, ErrInvalidResponse
			}
		}
		if _, exists := fields[name]; exists {
			return nil, ErrInvalidResponse
		}
		var v any
		if d.Decode(&v) != nil {
			return nil, ErrInvalidResponse
		}
		fields[name] = v
	}
	if _, err := d.Token(); err != nil || d.Decode(new(any)) != io.EOF {
		return nil, ErrInvalidResponse
	}
	return fields, nil
}

func identity(body []byte, issuer string, now int64) (model.UserID, string, error) {
	f, err := claims(body)
	active, ok := f["active"].(bool)
	if err != nil || !ok {
		return "", "", ErrInvalidResponse
	}
	if !active {
		return "", "", nil
	}
	for _, key := range []string{"iss", "token_type", "token_use", "grant_type", "sub", "scope"} {
		if _, exists := f[key]; exists {
			if _, ok := f[key].(string); !ok {
				return "", "", ErrInvalidResponse
			}
		}
	}
	// Check types before deciding whether a well-formed grant is usable.
	scope, _ := f["scope"].(string)
	if scope != "" && !scopeList.MatchString(scope) {
		return "", "", ErrInvalidResponse
	}
	_, bound := f["cnf"]
	if bound {
		if _, ok := f["cnf"].(map[string]any); !ok {
			return "", "", ErrInvalidResponse
		}
	}
	// Compare integer seconds directly. Some valid int64 values cannot
	// be represented as a time.Time without wrapping.
	outsideWindow := false
	for _, key := range []string{"exp", "nbf"} {
		if value, exists := f[key]; exists {
			stamp, ok := value.(json.Number)
			n, err := stamp.Int64()
			if !ok || err != nil {
				return "", "", ErrInvalidResponse
			}
			if (key == "exp" && now >= n) || (key == "nbf" && now < n) {
				outsideWindow = true
			}
		}
	}
	aud := false
	switch v := f["aud"].(type) {
	case string:
		aud = v == "ads-api"
	case []any:
		for _, value := range v {
			a, ok := value.(string)
			if !ok {
				return "", "", ErrInvalidResponse
			}
			aud = aud || a == "ads-api"
		}
	case nil:
		if _, exists := f["aud"]; exists {
			return "", "", ErrInvalidResponse
		}
	default:
		return "", "", ErrInvalidResponse
	}
	user, _ := f["sub"].(string)
	kind, _ := f["token_type"].(string)
	grant, _ := f["grant_type"].(string)
	use := f["token_use"]
	if bound || outsideWindow || f["iss"] != issuer || !aud || f["exp"] == nil || !strings.EqualFold(kind, "Bearer") ||
		!subject.MatchString(user) || user == "00000000-0000-0000-0000-000000000000" ||
		(use != nil && use != "access" && use != "access_token") || strings.EqualFold(grant, "client_credentials") {
		return "", "", nil
	}
	return model.UserID(user), scope, nil
}
