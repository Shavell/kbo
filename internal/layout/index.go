package layout

import (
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
	var index Index
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidIndex, err)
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
