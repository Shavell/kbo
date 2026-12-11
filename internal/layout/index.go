package layout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/Shavell/kbo/internal/store"
)

// maxIndexSize bounds an index read from a storage.
const maxIndexSize = 32 << 20

// ErrInvalidIndex reports an index that cannot be used: it is not JSON,
// has no format version or describes another backup than its directory.
var ErrInvalidIndex = errors.New("invalid backup index")

// ErrEncrypted reports an index that is an encrypted object (an age
// file): the backup is encrypted, and the storage was read without the
// key. Callers add how to give it the key.
var ErrEncrypted = errors.New("the backup is encrypted, and it was read without the key that encrypted it")

// ageHeader starts every object of an encrypted storage: it is the first
// line of an age file (internal/store/crypt).
const ageHeader = "age-encryption.org/v1\n"

// ReadIndex reads and checks the index of a backup. A backup without an
// index (a run in progress, or one that never finished) yields
// store.ErrNotFound; an index of a newer storage format is refused.
func ReadIndex(ctx context.Context, s store.Store, backup string) (*Index, error) {
	rc, _, err := s.Get(ctx, IndexKey(backup))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxIndexSize+1))
	if err != nil {
		return nil, err
	}
	return ParseIndex(data, backup)
}

// ParseIndex checks the bytes of an index of the backup called name.
func ParseIndex(data []byte, name string) (*Index, error) {
	if len(data) > maxIndexSize {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrInvalidIndex, maxIndexSize)
	}
	if bytes.HasPrefix(data, []byte(ageHeader)) {
		return nil, ErrEncrypted
	}
	var index Index
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidIndex, err)
	}
	switch {
	case index.FormatVersion < 1:
		return nil, fmt.Errorf("%w: no format version", ErrInvalidIndex)
	case index.FormatVersion > FormatVersion:
		return nil, fmt.Errorf("the backup uses storage format %d; this version of kbo reads up to format %d", index.FormatVersion, FormatVersion)
	case index.Backup.Name != name:
		return nil, fmt.Errorf("%w: it describes the backup %q", ErrInvalidIndex, index.Backup.Name)
	}
	return &index, nil
}
