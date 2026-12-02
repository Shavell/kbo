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

import "time"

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
