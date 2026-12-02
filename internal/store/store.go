// Package store defines the object storage abstraction every backup
// destination implements: a flat map from slash-separated keys to byte
// streams. Implementations live in the sub-packages s3 and fs; the gateway
// client (package gateway) implements the same interface over HTTP, so that
// agents, the operator and the command line tool share one code path.
package store

import (
	"context"
	"errors"
	"io"
	"time"
)

// Errors every implementation maps its own failures to, so callers can
// branch with errors.Is.
var (
	// ErrNotFound: the object does not exist.
	ErrNotFound = errors.New("object not found")
	// ErrReadOnly: the store refuses writes and deletes.
	ErrReadOnly = errors.New("storage is read-only")
	// ErrInvalidKey: the key or prefix is not acceptable (see ValidateKey).
	ErrInvalidKey = errors.New("invalid object key")
	// ErrUnauthorized: the storage refused the credentials or the token.
	ErrUnauthorized = errors.New("storage access denied")
	// ErrUnavailable: the storage cannot be reached or does not exist
	// (connection refused, DNS failure, missing bucket, stale mount).
	ErrUnavailable = errors.New("storage unavailable")
)

// Object describes a stored object.
type Object struct {
	// Key of the object, relative to the store's root.
	Key string `json:"key"`
	// Size in bytes.
	Size int64 `json:"size"`
	// Modified is when the object was last written.
	Modified time.Time `json:"modified"`
}

// Listing is one level of a store: the objects directly below a prefix and
// the names of the "directories" below it.
type Listing struct {
	// Objects directly below the prefix, sorted by key.
	Objects []Object `json:"objects"`
	// Prefixes are the keys of the next level, without a trailing slash,
	// sorted. For the prefix "backups" they look like "backups/nightly-1".
	Prefixes []string `json:"prefixes"`
}

// Store is a flat object storage. Keys are validated with ValidateKey by
// every implementation; an invalid key yields ErrInvalidKey.
//
// Implementations are safe for concurrent use.
type Store interface {
	// Put stores the stream under key and replaces an existing object. The
	// object becomes visible only when the whole stream was stored: a Put
	// that fails or whose context is cancelled leaves no object, and no
	// partial object, behind. The returned Object carries the stored size.
	Put(ctx context.Context, key string, r io.Reader) (Object, error)

	// Get opens the object for reading. The caller closes the reader.
	// A missing object yields ErrNotFound.
	Get(ctx context.Context, key string) (io.ReadCloser, Object, error)

	// Stat describes the object. A missing object yields ErrNotFound.
	Stat(ctx context.Context, key string) (Object, error)

	// Delete removes the object. Deleting a missing object is not an error.
	Delete(ctx context.Context, key string) error

	// DeletePrefix removes every object below prefix (the keys that start
	// with prefix + "/") and returns how many were removed. An empty prefix
	// is refused with ErrInvalidKey: a store is never emptied in one call.
	DeletePrefix(ctx context.Context, prefix string) (int, error)

	// List returns one level below prefix; an empty prefix lists the root.
	// A prefix without objects yields an empty Listing, not an error.
	List(ctx context.Context, prefix string) (Listing, error)
}

// readOnly wraps a Store and refuses every change.
type readOnly struct{ Store }

// ReadOnly returns a view of s whose Put, Delete and DeletePrefix fail with
// ErrReadOnly.
func ReadOnly(s Store) Store { return readOnly{s} }

func (readOnly) Put(context.Context, string, io.Reader) (Object, error) {
	return Object{}, ErrReadOnly
}
func (readOnly) Delete(context.Context, string) error { return ErrReadOnly }
func (readOnly) DeletePrefix(context.Context, string) (int, error) {
	return 0, ErrReadOnly
}
