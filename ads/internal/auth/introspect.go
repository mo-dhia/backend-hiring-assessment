// Package auth verifies ads access tokens with a trusted OAuth issuer.
package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/model"
)

// Config identifies one trusted issuer and its confidential introspection client.
type Config struct {
	Endpoint string // Fixed HTTPS introspection URL.
	Issuer   string // Required exact value of the iss claim.
	// Credentials for this service's introspection requests.
	ClientID, ClientSecret string
}

const (
	maxHeaders          = 16 << 10
	maxBody             = 16 << 10
	maxInFlight         = 16
	verificationTimeout = time.Second
)

// Report only fixed categories. Transport errors can include credentials,
// endpoint addresses or excerpts from the issuer's response.
var (
	ErrCapacity        = errors.New("token verification at capacity")
	ErrUnavailable     = errors.New("token verification unavailable")
	ErrInvalidResponse = errors.New("invalid introspection response")
)

// Client shares one admission limit across the service's write routes.
type Client struct {
	cfg   Config
	http  *http.Client
	slots chan struct{}
}

var hostLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func trustedURL(raw string) bool {
	if !strings.HasPrefix(raw, "https://") || strings.ContainsAny(raw, "?#\\") ||
		strings.IndexFunc(raw, unicode.IsSpace) >= 0 || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	// Allow ordinary DNS names and address literals. URL parsing alone
	// also accepts ambiguous unbracketed IPv6 and non-IP bracketed hosts.
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func validCredential(s string) bool {
	return strings.TrimSpace(s) != "" && strings.IndexFunc(s, unicode.IsControl) < 0
}

// NewClient uses system trust roots when roots is nil. An entirely empty
// configuration selects read-only operation and returns a nil client.
func NewClient(cfg Config, roots *x509.CertPool) (*Client, error) {
	if cfg == (Config{}) {
		return nil, nil
	}
	if !trustedURL(cfg.Endpoint) || !trustedURL(cfg.Issuer) ||
		!validCredential(cfg.ClientID) || !validCredential(cfg.ClientSecret) {
		return nil, errors.New("configure the ads HTTPS issuer, introspection URL and client credentials together")
	}
	// A fresh HTTP/1.1 connection avoids sharing credentials across streams
	// and prevents the idle transport from logging trailing response bytes.
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	// Dialing and TLS setup can outlive the caller. Bound both phases.
	transport := &http.Transport{
		DialContext:            (&net.Dialer{Timeout: verificationTimeout}).DialContext,
		TLSHandshakeTimeout:    verificationTimeout,
		TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		Protocols:              &protocols,
		MaxResponseHeaderBytes: maxHeaders,
		MaxConnsPerHost:        maxInFlight,
		DisableCompression:     true,
		DisableKeepAlives:      true,
	}
	return &Client{
		cfg:   cfg,
		slots: make(chan struct{}, maxInFlight),
		http: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// An expired verification budget is an availability failure. Preserve
// explicit cancellation so the caller can suppress provider alarms.
func verificationError(ctx context.Context) error {
	switch ctx.Err() {
	case nil:
		return nil
	case context.Canceled:
		return context.Canceled
	default:
		return ErrUnavailable
	}
}

// Introspect returns an empty identity without an error for a denied token.
// Each call obtains a fresh answer, even when the same token was just accepted.
func (c *Client) Introspect(ctx context.Context, token string) (model.UserID, string, error) {
	if err := verificationError(ctx); err != nil {
		return "", "", err
	}
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	default:
		return "", "", ErrCapacity
	}
	ctx, cancel := context.WithTimeout(ctx, verificationTimeout)
	defer cancel()
	body, err := c.request(ctx, token)
	var id model.UserID
	var scope string
	if err == nil {
		id, scope, err = identity(body, c.cfg.Issuer, time.Now().Unix())
	}
	if stopped := verificationError(ctx); stopped != nil {
		return "", "", stopped
	}
	return id, scope, err
}

func (c *Client) request(ctx context.Context, token string) ([]byte, error) {
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, ErrUnavailable
	}
	req.GetBody = nil
	req.SetBasicAuth(url.QueryEscape(c.cfg.ClientID), url.QueryEscape(c.cfg.ClientSecret))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, ErrUnavailable
	}
	// Go removes Content-Length on chunked replies. Only a fixed-length
	// response satisfies this issuer profile, even for a small JSON object.
	if res.ProtoMajor != 1 || res.ProtoMinor != 1 || len(res.TransferEncoding) != 0 ||
		res.ContentLength <= 0 || res.ContentLength > maxBody || !jsonResponse(res.Header) {
		return nil, ErrInvalidResponse
	}
	body := make([]byte, res.ContentLength)
	if _, err := io.ReadFull(res.Body, body); err != nil {
		return nil, ErrUnavailable
	}
	return body, nil
}

// HTTP parameters differ from MIME in whitespace and quoted-pair handling.
// Match one complete parameter at a time (RFC 9110 sections 5.6.4 and 5.6.6).
// net/http rejects invalid field bytes before returning the response.
const httpToken = "[!#$%&'*+.^_`|~0-9A-Za-z-]+"
const quotedValue = `"(?:[^"\\]|\\.)*"`

var (
	mediaParameter = regexp.MustCompile("^(" + httpToken + ")=(" + httpToken + "|" + quotedValue + `)[ \t]*(?:;|$)`)
	quotedPair     = regexp.MustCompile(`\\(.)`)
)

func jsonResponse(header http.Header) bool {
	if len(header.Values("Content-Type")) != 1 || len(header.Values("Content-Encoding")) != 0 {
		return false
	}
	media, rest, _ := strings.Cut(header.Get("Content-Type"), ";")
	media = strings.Trim(media, " \t")
	// EqualFold alone would also accept non-ASCII equivalents.
	if len(media) != len("application/json") || !strings.EqualFold(media, "application/json") {
		return false
	}

	params := make(map[string]string)
	for {
		// Empty parameter slots are legal. A nonempty one must end at
		// a semicolon or the end of the field, even after a quoted value.
		rest = strings.TrimLeft(rest, " \t;")
		if rest == "" {
			return true
		}
		match := mediaParameter.FindStringSubmatch(rest)
		if match == nil || strings.Contains(match[1], "*") {
			return false // No extended names or continuations in this profile.
		}
		rest = rest[len(match[0]):]
		name, value := strings.ToLower(match[1]), match[2]
		if value[0] == '"' {
			value = quotedPair.ReplaceAllString(value[1:len(value)-1], "$1")
		}
		if name == "charset" {
			if !strings.EqualFold(value, "utf-8") {
				return false
			}
			value = "utf-8"
		}
		// Repeated names must agree after decoding.
		if previous, ok := params[name]; ok && previous != value {
			return false
		}
		params[name] = value
	}
}
