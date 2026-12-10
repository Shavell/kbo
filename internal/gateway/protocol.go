// Package gateway implements the storage gateway: the HTTP service that
// stands between everything that reads or writes backups and the storage
// itself. One gateway pod runs per BackupStorage. It is the only pod that
// holds the storage's credentials or mounts it; agents and the operator
// reach it with tokens that are limited to a key prefix, an access level
// and a lifetime (see Claims).
//
// The protocol, over TLS:
//
//	PUT    /v1/objects/<key>   store the request body; the trailer
//	                           X-Kbo-Sha256 carries the body's SHA-256 and
//	                           the object is committed only when it matches
//	GET    /v1/objects/<key>   the object
//	HEAD   /v1/objects/<key>   its size and modification time
//	DELETE /v1/objects/<key>   delete it
//	DELETE /v1/tree/<prefix>   delete everything below the prefix
//	GET    /v1/list/<prefix>   one level below the prefix, as JSON
//	GET    /v1/status          the result of the last storage probe, with its error
//	GET    /healthz            the process is alive (no token)
//	GET    /readyz             200 when the last storage probe succeeded (no token)
//
// Every /v1 request carries "Authorization: Bearer <token>". Errors are
// JSON documents {"error": "...", "code": "..."} with the codes below.
package gateway

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Shavell/kbo/internal/store"
)

// Paths of the protocol.
const (
	PathObjects = "/v1/objects/"
	PathTree    = "/v1/tree/"
	PathList    = "/v1/list/"
	PathStatus  = "/v1/status"
	PathHealthz = "/healthz"
	PathReadyz  = "/readyz"
)

// Headers of the protocol.
const (
	// TrailerSHA256 is the request trailer of a PUT with the hex-encoded
	// SHA-256 of the body.
	TrailerSHA256 = "X-Kbo-Sha256"
	// HeaderModified carries an object's modification time (RFC 3339).
	HeaderModified = "X-Kbo-Modified"
)

// Error codes of the protocol.
const (
	CodeInvalidKey   = "invalid_key"
	CodeUnauthorized = "unauthorized"
	CodeForbidden    = "forbidden"
	CodeNotFound     = "not_found"
	CodeReadOnly     = "read_only"
	CodeChecksum     = "checksum_mismatch"
	CodeBusy         = "busy"
	CodeDenied       = "storage_denied"
	CodeUnavailable  = "storage_unavailable"
	CodeInternal     = "internal"
	CodeBadRequest   = "bad_request"
)

// DefaultPort is the port a gateway listens on.
const DefaultPort = 8443

// ErrorBody is the JSON document of an error response.
type ErrorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// PutResult is the JSON document of a successful PUT.
type PutResult struct {
	Key      string    `json:"key"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	SHA256   string    `json:"sha256"`
}

// DeleteResult is the JSON document of a successful DELETE of a tree.
type DeleteResult struct {
	Deleted int `json:"deleted"`
}

// Readiness is the JSON document of /v1/status.
type Readiness struct {
	// Ready says the last probe of the storage succeeded.
	Ready bool `json:"ready"`
	// Message is the probe's error when it failed.
	Message string `json:"message,omitempty"`
	// Checked is when the storage was last probed.
	Checked time.Time `json:"checked"`
	// ReadOnly says the gateway refuses writes and deletes.
	ReadOnly bool `json:"readOnly,omitempty"`
}

// endpoint is a route of the protocol.
type endpoint int

const (
	endpointUnknown endpoint = iota
	endpointHealthz
	endpointReadyz
	endpointStatus
	endpointObject
	endpointTree
	endpointList
)

// endpointOf returns the endpoint a request path names, and the key or
// prefix that follows the endpoint's own path, exactly as it was sent.
func endpointOf(path string) (endpoint, string) {
	switch {
	case path == PathHealthz:
		return endpointHealthz, ""
	case path == PathReadyz:
		return endpointReadyz, ""
	case path == PathStatus:
		return endpointStatus, ""
	case strings.HasPrefix(path, PathObjects):
		return endpointObject, strings.TrimPrefix(path, PathObjects)
	case strings.HasPrefix(path, PathTree):
		return endpointTree, strings.TrimPrefix(path, PathTree)
	case strings.HasPrefix(path, PathList) || path == strings.TrimSuffix(PathList, "/"):
		return endpointList, strings.TrimPrefix(strings.TrimPrefix(path, strings.TrimSuffix(PathList, "/")), "/")
	}
	return endpointUnknown, ""
}

// bearerToken returns the token of an Authorization header. The scheme is
// case-insensitive, as RFC 7235 makes every authentication scheme.
func bearerToken(header string) (string, error) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", errors.New("a bearer token is required")
	}
	return token, nil
}

var (
	errNoChecksum = errors.New("the request carries no " + TrailerSHA256 + " trailer")
	errChecksum   = errors.New("the body does not match the " + TrailerSHA256 + " trailer")
)

// checkChecksum compares the trailer of a PUT, the hex-encoded SHA-256 the
// client announced, with the SHA-256 of the body that arrived.
func checkChecksum(trailer string, sum []byte) error {
	switch {
	case trailer == "":
		return errNoChecksum
	case !strings.EqualFold(trailer, hex.EncodeToString(sum)):
		return errChecksum
	}
	return nil
}

// errorStatus returns the status and the code of the answer to an error of
// the store.
func errorStatus(err error) (int, string) {
	switch {
	case errors.Is(err, store.ErrInvalidKey):
		return http.StatusBadRequest, CodeInvalidKey
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, CodeNotFound
	case errors.Is(err, store.ErrReadOnly):
		return http.StatusForbidden, CodeReadOnly
	case errors.Is(err, store.ErrUnauthorized):
		return http.StatusBadGateway, CodeDenied
	case errors.Is(err, store.ErrUnavailable):
		return http.StatusServiceUnavailable, CodeUnavailable
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, os.ErrDeadlineExceeded):
		// The client went away, or stalled past the request's or the
		// connection's deadline (IdleTimeout); nobody reads this answer.
		return http.StatusRequestTimeout, CodeBadRequest
	}
	return http.StatusInternalServerError, CodeInternal
}

// errorOf maps an error answer of the gateway, its status code, status
// line and body, to the store's errors. A HEAD answer has no body, so the
// status code alone decides there.
func errorOf(statusCode int, status string, data []byte) error {
	var body ErrorBody
	_ = json.Unmarshal(data, &body)
	message := body.Error
	if message == "" {
		message = strings.TrimSpace(string(data))
	}
	if message == "" {
		message = status
	}
	code := body.Code
	if code == "" {
		switch statusCode {
		case http.StatusNotFound:
			code = CodeNotFound
		case http.StatusUnauthorized:
			code = CodeUnauthorized
		case http.StatusForbidden:
			code = CodeForbidden
		case http.StatusBadGateway:
			code = CodeDenied
		case http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			code = CodeUnavailable
		case http.StatusBadRequest:
			code = CodeBadRequest
		}
	}
	switch code {
	case CodeNotFound:
		return fmt.Errorf("%w: %s", store.ErrNotFound, message)
	case CodeInvalidKey:
		return fmt.Errorf("%w: %s", store.ErrInvalidKey, message)
	case CodeReadOnly:
		return fmt.Errorf("%w: %s", store.ErrReadOnly, message)
	case CodeDenied:
		return fmt.Errorf("%w: %s", store.ErrUnauthorized, message)
	case CodeUnavailable, CodeBusy:
		return fmt.Errorf("%w: %s", store.ErrUnavailable, message)
	case CodeUnauthorized, CodeForbidden:
		return fmt.Errorf("%w: %s", ErrToken, message)
	}
	return fmt.Errorf("gateway: %s (HTTP %d)", message, statusCode)
}
