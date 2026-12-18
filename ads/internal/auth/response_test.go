package auth

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Write literal replies over TLS so the server cannot choose the framing or
// add headers. Wait for the client's close before inspecting transport logs.
func withReply(t *testing.T, response string, check func(*Client)) error {
	t.Helper()
	closed := make(chan error, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			closed <- err
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			closed <- err
			return
		}
		defer conn.Close()
		if err = conn.SetDeadline(time.Now().Add(3 * time.Second)); err == nil {
			_, err = rw.WriteString(response)
		}
		if err == nil {
			err = rw.Flush()
		}
		if err == nil {
			_, err = rw.ReadByte()
		}
		closed <- err
	}))
	defer srv.Close()
	check(testClient(t, srv))
	select {
	case err := <-closed:
		return err
	case <-time.After(4 * time.Second):
		t.Fatal("no connection close after fixture reply")
		return nil
	}
}

func reply(t *testing.T, response string, want error) {
	t.Helper()
	err := withReply(t, response, func(c *Client) {
		if want == nil {
			allow(t, c, "valid")
		} else {
			deny(t, c, "refused", want)
		}
	})
	// A refusal can close the connection while the fixture is still
	// writing the unneeded body. A timeout is never proof of closure.
	if want != nil && (errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)) {
		return
	}
	require.ErrorIs(t, err, io.EOF)
}

const okJSON = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"

func lengthField(body string) string {
	return fmt.Sprintf("Content-Length: %d\r\n", len(body))
}

func testResponseFraming(t *testing.T) {
	body := grant()
	length := lengthField(body)
	chunked := "Transfer-Encoding: chunked\r\n\r\n" + fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(body), body)
	t.Run("fixed", func(t *testing.T) { reply(t, okJSON+length+"\r\n"+body, nil) })
	// net/http normalizes matching lengths and removes the length when
	// decoding chunked messages. Enforce the contract on its parsed result.
	t.Run("equal_lengths", func(t *testing.T) { reply(t, okJSON+length+length+"\r\n"+body, nil) })
	t.Run("chunked", func(t *testing.T) { reply(t, okJSON+chunked, ErrInvalidResponse) })
	t.Run("mixed", func(t *testing.T) { reply(t, okJSON+length+chunked, ErrInvalidResponse) })
	t.Run("unbounded", func(t *testing.T) { reply(t, okJSON+"Connection: close\r\n\r\n"+body, ErrInvalidResponse) })
	t.Run("old_protocol", func(t *testing.T) {
		reply(t, strings.Replace(okJSON, "1.1", "1.0", 1)+length+"\r\n"+body, ErrInvalidResponse)
	})
}

func testHeaderLimit(t *testing.T) {
	body := grant()
	head := okJSON + lengthField(body) + "X-Padding: "
	const end = "\r\n\r\n"
	for _, size := range []int{16384, 16385} {
		wire := head + strings.Repeat("x", size-len(head)-len(end)) + end
		require.Len(t, wire, size)
		var want error
		if size > 16384 {
			want = ErrUnavailable
		}
		reply(t, wire+body, want)
	}
}

func testBodyLimit(t *testing.T) {
	body := grant()
	for _, size := range []int{16384, 16385} {
		data := body + strings.Repeat(" ", size-len(body))
		var want error
		if size > 16384 {
			want = ErrInvalidResponse
		}
		reply(t, okJSON+lengthField(data)+"\r\n"+data, want)
	}
}

func testParameters(t *testing.T) {
	body := grant()
	for _, tc := range []struct {
		name, media string
		want        error
	}{
		{"quoted_star", `application/json; charset=utf-8; profile="urn:example:*"`, nil},
		{"unquoted_star", `application/json; profile=*`, nil},
		{"escaped_quote", `application/json; profile="quoted\"; charset*=value"`, nil},
		{"escaped_backslash", `application/json; profile="a\\"; charset*=broken`, ErrInvalidResponse},
		{"continuation", `application/json; profile="quoted;*"; charset*0=utf-; charset*1=8`, ErrInvalidResponse},
		{"wrong_charset", `application/json; profile=*; charset=utf-16`, ErrInvalidResponse},
		{"ascii_case", `AppLication/Json; Charset="UtF-8"; profile="a;b*"`, nil},
		{"quoted_text", `application/json; profile="{é;*}"`, nil},
		{"unquoted_braces", `application/json; profile={name}`, ErrInvalidResponse},
		{"space_before_equals", "application/json; charset =utf-8", ErrInvalidResponse},
		{"space_after_equals", "application/json; charset= utf-8", ErrInvalidResponse},
		{"tab_before_equals", "application/json; charset\t=utf-8", ErrInvalidResponse},
		{"tab_after_equals", "application/json; charset=\t\"utf-8\"", ErrInvalidResponse},
		{"optional_space", "application/json \t;\t charset=utf-8 ; profile=\"a = b\"", nil},
		{"empty_parameters", `application/json; ; charset="utf-8";;`, nil},
		{"empty_quoted_value", `application/json; profile=""`, nil},
		{"missing_value", `application/json; profile=`, ErrInvalidResponse},
		{"quoted_pair", `application/json; charset="utf\-8"`, nil},
		{"escaped_letters", `application/json; CHARSET="\U\T\F\-\8"`, nil},
		{"literal_backslash", `application/json; charset="utf\\-8"`, ErrInvalidResponse},
		{"unterminated", `application/json; profile="abc\"`, ErrInvalidResponse},
		{"missing_separator", `application/json; profile="ok" charset=utf-8`, ErrInvalidResponse},
		{"equal_parameters", `application/json; profile=a; PROFILE="a"`, nil},
		{"equal_charsets", `application/json; charset=utf-8; profile="a; charset=utf-16\";b"; CHARSET="UTF\-8"`, nil},
		{"conflicting_parameters", `application/json; profile=a; PROFILE=b`, ErrInvalidResponse},
		{"long_s", "application/j\u017fon", ErrInvalidResponse},
		{"non_ascii_type", "appl\u0130cation/json", ErrInvalidResponse},
		{"non_ascii_name", "application/json; char\u017fet=utf-16", ErrInvalidResponse},
		{"non_ascii_value", "application/json; profile=\u0130", ErrInvalidResponse},
		{"non_ascii_space", "application/json\u00a0; charset=utf-8", ErrInvalidResponse},
		{"non_ascii_separator", "application/json;\u00a0charset=utf-8", ErrInvalidResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := strings.Replace(okJSON, "application/json", tc.media, 1)
			reply(t, head+lengthField(body)+"\r\n"+body, tc.want)
		})
	}
}

func testResponsePrivacy(t *testing.T) {
	// No parallel tests in this package while capturing the standard log.
	const marker = "private-trailing-fixture"
	var capture bytes.Buffer
	original := log.Writer()
	log.SetOutput(&capture)
	defer log.SetOutput(original)
	const body = `{"active":false}`
	err := withReply(t, okJSON+lengthField(body)+"\r\n"+body+marker, func(c *Client) {
		deny(t, c, "inactive", nil)
	})
	log.SetOutput(original)
	require.ErrorIs(t, err, io.EOF)
	require.NotContains(t, capture.String(), marker)
}
