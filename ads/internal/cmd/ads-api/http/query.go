package http

import (
	"net/http"
	"net/url"
	"path"
	"strings"
)

// withoutQueryToken returns nil for a prohibited credential on a write.
// On reads, blank the whole field, preserving the parameter count and order.
func withoutQueryToken(r *http.Request) *http.Request {
	query := r.URL.RawQuery
	var clean strings.Builder
	start, offset := 0, 0
	for field := range strings.SplitSeq(query, "&") {
		if hasQueryToken(field) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				return nil
			}
			clean.WriteString(query[start:offset])
			start = offset + len(field)
		}
		offset += len(field) + 1
	}
	if start == 0 {
		return r
	}
	clean.WriteString(query[start:])
	u := *r.URL
	u.RawQuery = clean.String()
	if u.RawQuery == "" {
		u.ForceQuery = false
	}
	out := r.WithContext(r.Context())
	out.URL = &u
	if path, _, ok := strings.Cut(r.RequestURI, "?"); ok {
		out.RequestURI = path
		if u.RawQuery != "" {
			out.RequestURI += "?" + u.RawQuery
		}
	}
	return out
}

func hasQueryToken(field string) bool {
	for part := range strings.SplitSeq(field, ";") {
		name, _, _ := strings.Cut(part, "=")
		if strings.Contains(name, "%") {
			name, _ = url.QueryUnescape(name)
		}
		if len(name) == len("access_token") && strings.EqualFold(name, "access_token") {
			return true
		}
	}
	return false
}

// goesToList includes mux redirects to the list. ServeMux cleans the escaped
// path, preserves trailing slashes and escapes the redirect target again.
func goesToList(u *url.URL) bool {
	if u.Path == listPath {
		return true
	}
	p := u.EscapedPath()
	return !strings.HasSuffix(p, "/") && path.Clean(p) == listPath
}
