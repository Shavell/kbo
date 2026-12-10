package gateway

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Shavell/kbo/internal/store"
)

// theBodySHA256 is the hex-encoded SHA-256 of "the body".
const theBodySHA256 = "fa8242e99f48966ca514092b4233b446851f42b57ad5031bf133e1dd76787f3e"

func TestEndpointOf(t *testing.T) {
	// routed is what endpointOf returns, compared whole.
	type routed struct {
		Endpoint endpoint
		Rest     string
	}
	for _, tc := range []struct {
		name string
		path string
		want routed
	}{
		{"the liveness endpoint", "/healthz", routed{endpointHealthz, ""}},
		{"the readiness endpoint", "/readyz", routed{endpointReadyz, ""}},
		{"the status endpoint", "/v1/status", routed{endpointStatus, ""}},
		{"an object", "/v1/objects/backups/b1/kbo-backup.json", routed{endpointObject, "backups/b1/kbo-backup.json"}},
		{"an object with dot segments, as sent", "/v1/objects/a/../../etc/passwd", routed{endpointObject, "a/../../etc/passwd"}},
		{"objects without a key", "/v1/objects/", routed{endpointObject, ""}},
		{"a tree", "/v1/tree/backups/b1", routed{endpointTree, "backups/b1"}},
		{"a tree without a prefix", "/v1/tree/", routed{endpointTree, ""}},
		{"a listing of a prefix", "/v1/list/backups/b1", routed{endpointList, "backups/b1"}},
		{"a listing of the root with a slash", "/v1/list/", routed{endpointList, ""}},
		{"a listing of the root without a slash", "/v1/list", routed{endpointList, ""}},
		{"a listing of a prefix with two slashes", "/v1/list//backups", routed{endpointList, "/backups"}},
		{"a path that only starts like the listing", "/v1/listing", routed{endpointUnknown, ""}},
		{"objects without their slash", "/v1/objects", routed{endpointUnknown, ""}},
		{"the status endpoint with a slash", "/v1/status/", routed{endpointUnknown, ""}},
		{"the liveness endpoint with a slash", "/healthz/", routed{endpointUnknown, ""}},
		{"the root", "/", routed{endpointUnknown, ""}},
		{"an empty path", "", routed{endpointUnknown, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ep, rest := endpointOf(tc.path)
			wantEqual(t, "endpointOf", routed{ep, rest}, tc.want)
		})
	}
}

// tokenOf is what bearerToken returns, compared whole.
type tokenOf struct {
	Token string
	Err   string
}

func TestBearerToken(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
		want   tokenOf
	}{
		{"a bearer token", "Bearer abc.def", tokenOf{Token: "abc.def"}},
		{"two spaces before the token", "Bearer  abc.def", tokenOf{Token: " abc.def"}},
		{"no header", "", tokenOf{Err: "a bearer token is required"}},
		{"the scheme without a token", "Bearer ", tokenOf{Err: "a bearer token is required"}},
		{"the scheme without a space", "Bearer", tokenOf{Err: "a bearer token is required"}},
		{"another scheme", "Basic YWRtaW46YWRtaW4=", tokenOf{Err: "a bearer token is required"}},
		{"a token without a scheme", "abc.def", tokenOf{Err: "a bearer token is required"}},
		{"the scheme in lower case (today: refused)", "bearer abc.def", tokenOf{Err: "a bearer token is required"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token, err := bearerToken(tc.header)
			wantEqual(t, "bearerToken", tokenOf{Token: token, Err: errorText(err)}, tc.want)
		})
	}
}

func TestBearerTokenSchemeIsCaseInsensitive(t *testing.T) {
	t.Skip("bug: RFC 7235 makes the authentication scheme case-insensitive, the gateway refuses \"bearer\"")
	token, err := bearerToken("bearer abc.def")
	wantEqual(t, "bearerToken", tokenOf{Token: token, Err: errorText(err)}, tokenOf{Token: "abc.def"})
}

func TestCheckChecksum(t *testing.T) {
	sum, err := hex.DecodeString(theBodySHA256)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		trailer string
		want    error
	}{
		{"the body's checksum", theBodySHA256, nil},
		{"the body's checksum in upper case", strings.ToUpper(theBodySHA256), nil},
		{"no trailer", "", errNoChecksum},
		{"another checksum", strings.Repeat("0", 64), errChecksum},
		{"the body's checksum without its last digit", theBodySHA256[:63], errChecksum},
		{"the body's checksum and one more digit", theBodySHA256 + "0", errChecksum},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantEqual(t, "checkChecksum", checkChecksum(tc.trailer, sum), tc.want)
		})
	}
}

func TestErrorStatus(t *testing.T) {
	// answered is what errorStatus returns, compared whole.
	type answered struct {
		Status int
		Code   string
	}
	for _, tc := range []struct {
		name string
		err  error
		want answered
	}{
		{"an invalid key", fmt.Errorf("%w: empty", store.ErrInvalidKey), answered{http.StatusBadRequest, CodeInvalidKey}},
		{"a missing object", fmt.Errorf("a/b: %w", store.ErrNotFound), answered{http.StatusNotFound, CodeNotFound}},
		{"a read-only storage", store.ErrReadOnly, answered{http.StatusForbidden, CodeReadOnly}},
		{"credentials the storage refuses", fmt.Errorf("%w: 403 AccessDenied", store.ErrUnauthorized), answered{http.StatusBadGateway, CodeDenied}},
		{"a storage that is down", fmt.Errorf("%w: connection refused", store.ErrUnavailable), answered{http.StatusServiceUnavailable, CodeUnavailable}},
		{"a client that went away", fmt.Errorf("read body: %w", context.Canceled), answered{http.StatusRequestTimeout, CodeBadRequest}},
		{"a client that stalled", fmt.Errorf("read body: %w", context.DeadlineExceeded), answered{http.StatusRequestTimeout, CodeBadRequest}},
		{"a read past the connection's deadline (today: an internal error)", stalledRead, answered{http.StatusInternalServerError, CodeInternal}},
		{"any other error", errors.New("disk full"), answered{http.StatusInternalServerError, CodeInternal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, code := errorStatus(tc.err)
			wantEqual(t, "errorStatus", answered{status, code}, tc.want)
		})
	}
}

// stalledRead is the error of reading an upload whose client stalled
// longer than IdleTimeout.
var stalledRead = &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}

func TestErrorStatusOfAStalledClient(t *testing.T) {
	t.Skip("bug: a client that stalls longer than IdleTimeout is answered as an internal error (500), not as a stalled client (408)")
	status, code := errorStatus(stalledRead)
	wantEqual(t, "errorStatus", []any{status, code}, []any{http.StatusRequestTimeout, CodeBadRequest})
}

// failure is an error, compared whole: its message and the errors of the
// store or of this package it is.
type failure struct {
	Message string
	Is      []string
}

func failureOf(err error) failure {
	f := failure{Message: errorText(err)}
	for _, kind := range []struct {
		name string
		err  error
	}{
		{"ErrNotFound", store.ErrNotFound},
		{"ErrInvalidKey", store.ErrInvalidKey},
		{"ErrReadOnly", store.ErrReadOnly},
		{"ErrUnauthorized", store.ErrUnauthorized},
		{"ErrUnavailable", store.ErrUnavailable},
		{"ErrToken", ErrToken},
		{"context.Canceled", context.Canceled},
		{"context.DeadlineExceeded", context.DeadlineExceeded},
	} {
		if errors.Is(err, kind.err) {
			f.Is = append(f.Is, kind.name)
		}
	}
	return f
}

func is(kinds ...string) []string { return kinds }

func TestErrorOf(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   failure
	}{
		{
			name:   "a missing object",
			status: http.StatusNotFound,
			body:   `{"error":"object not found","code":"not_found"}`,
			want:   failure{"object not found: object not found", is("ErrNotFound")},
		},
		{
			name:   "an invalid key",
			status: http.StatusBadRequest,
			body:   `{"error":"invalid object key: empty","code":"invalid_key"}`,
			want:   failure{"invalid object key: invalid object key: empty", is("ErrInvalidKey")},
		},
		{
			name:   "a read-only gateway",
			status: http.StatusForbidden,
			body:   `{"error":"storage is read-only","code":"read_only"}`,
			want:   failure{"storage is read-only: storage is read-only", is("ErrReadOnly")},
		},
		{
			name:   "credentials the storage refuses",
			status: http.StatusBadGateway,
			body:   `{"error":"storage access denied","code":"storage_denied"}`,
			want:   failure{"storage access denied: storage access denied", is("ErrUnauthorized")},
		},
		{
			name:   "a storage that is down",
			status: http.StatusServiceUnavailable,
			body:   `{"error":"storage unavailable","code":"storage_unavailable"}`,
			want:   failure{"storage unavailable: storage unavailable", is("ErrUnavailable")},
		},
		{
			name:   "a busy gateway",
			status: http.StatusServiceUnavailable,
			body:   `{"error":"too many uploads are in progress","code":"busy"}`,
			want:   failure{"storage unavailable: too many uploads are in progress", is("ErrUnavailable")},
		},
		{
			name:   "a request without a valid token",
			status: http.StatusUnauthorized,
			body:   `{"error":"invalid token: expired","code":"unauthorized"}`,
			want:   failure{"invalid token: invalid token: expired", is("ErrToken")},
		},
		{
			name:   "a request the token does not allow",
			status: http.StatusForbidden,
			body:   `{"error":"the token does not allow this request","code":"forbidden"}`,
			want:   failure{"invalid token: the token does not allow this request", is("ErrToken")},
		},
		{
			name:   "a checksum mismatch",
			status: http.StatusUnprocessableEntity,
			body:   `{"error":"the body does not match the X-Kbo-Sha256 trailer","code":"checksum_mismatch"}`,
			want:   failure{"gateway: the body does not match the X-Kbo-Sha256 trailer (HTTP 422)", nil},
		},
		{
			name:   "an internal error",
			status: http.StatusInternalServerError,
			body:   `{"error":"disk full","code":"internal"}`,
			want:   failure{"gateway: disk full (HTTP 500)", nil},
		},
		{
			name:   "an unknown code on a not-found status",
			status: http.StatusNotFound,
			body:   `{"error":"no teapot here","code":"teapot"}`,
			want:   failure{"gateway: no teapot here (HTTP 404)", nil},
		},
		{
			name:   "a code without a message",
			status: http.StatusNotFound,
			body:   `{"code":"not_found"}`,
			want:   failure{`object not found: {"code":"not_found"}`, is("ErrNotFound")},
		},
		{
			name:   "a text answer of a proxy",
			status: http.StatusServiceUnavailable,
			body:   "upstream connect error\n",
			want:   failure{"storage unavailable: upstream connect error", is("ErrUnavailable")},
		},
		{
			name:   "a text answer of a proxy on an unknown status",
			status: http.StatusTooManyRequests,
			body:   "slow down\n",
			want:   failure{"gateway: slow down (HTTP 429)", nil},
		},
		{name: "no body, 404", status: http.StatusNotFound, want: failure{"object not found: 404 Not Found", is("ErrNotFound")}},
		{name: "no body, 401", status: http.StatusUnauthorized, want: failure{"invalid token: 401 Unauthorized", is("ErrToken")}},
		{name: "no body, 403", status: http.StatusForbidden, want: failure{"invalid token: 403 Forbidden", is("ErrToken")}},
		{name: "no body, 502", status: http.StatusBadGateway, want: failure{"storage access denied: 502 Bad Gateway", is("ErrUnauthorized")}},
		{name: "no body, 503", status: http.StatusServiceUnavailable, want: failure{"storage unavailable: 503 Service Unavailable", is("ErrUnavailable")}},
		{name: "no body, 504", status: http.StatusGatewayTimeout, want: failure{"storage unavailable: 504 Gateway Timeout", is("ErrUnavailable")}},
		{name: "no body, 400", status: http.StatusBadRequest, want: failure{"gateway: 400 Bad Request (HTTP 400)", nil}},
		{name: "no body, 500", status: http.StatusInternalServerError, want: failure{"gateway: 500 Internal Server Error (HTTP 500)", nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := fmt.Sprintf("%d %s", tc.status, http.StatusText(tc.status))
			wantEqual(t, "errorOf", failureOf(errorOf(tc.status, status, []byte(tc.body))), tc.want)
		})
	}
}

// TestStoreErrorsCrossTheProtocol sends each error of the store through
// both halves of the protocol: the server's answer and the client's
// reading of it, with a body and without one (a HEAD answer).
func TestStoreErrorsCrossTheProtocol(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		head bool
		want []string
	}{
		{"a missing object", store.ErrNotFound, false, is("ErrNotFound")},
		{"a missing object, HEAD", store.ErrNotFound, true, is("ErrNotFound")},
		{"an invalid key", store.ErrInvalidKey, false, is("ErrInvalidKey")},
		{"a read-only storage", store.ErrReadOnly, false, is("ErrReadOnly")},
		{"credentials the storage refuses", store.ErrUnauthorized, false, is("ErrUnauthorized")},
		{"credentials the storage refuses, HEAD", store.ErrUnauthorized, true, is("ErrUnauthorized")},
		{"a storage that is down", store.ErrUnavailable, false, is("ErrUnavailable")},
		{"a storage that is down, HEAD", store.ErrUnavailable, true, is("ErrUnavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, code := errorStatus(fmt.Errorf("the storage says: %w", tc.err))
			var body []byte
			if !tc.head {
				body = fmt.Appendf(nil, `{"error":"the storage says","code":%q}`, code)
			}
			got := errorOf(status, fmt.Sprintf("%d %s", status, http.StatusText(status)), body)
			wantEqual(t, "the client's error is", failureOf(got).Is, tc.want)
		})
	}
}
