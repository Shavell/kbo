// Package fs implements store.Store on a directory: an NFS export or any
// other file system mounted into the storage gateway. Objects are plain
// files; a key is the file's path below the root.
package fs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Shavell/kbo/internal/store"
)

const (
	dirMode  = 0o750
	fileMode = 0o640

	// tempMarker is part of the name of a file that is still being written.
	// "~" is not allowed in keys, so a temporary file can never collide
	// with an object and is never listed.
	tempMarker = "~"
	tempSuffix = ".tmp"

	copyBufferSize = 1 << 20
)

// Store stores objects as files below a root directory. Every file
// operation is confined to the root: a symbolic link inside it that points
// outside is refused, not followed.
type Store struct {
	root *os.Root
	dir  string
}

var _ store.Store = (*Store)(nil)

// New opens the directory dir as a store. The directory must exist.
func New(dir string) (*Store, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, wrap(err)
	}
	return &Store{root: root, dir: dir}, nil
}

// Close releases the root directory.
func (s *Store) Close() error { return s.root.Close() }

// Put writes the stream to a temporary file next to its destination, syncs
// it and renames it into place, so that readers never see a partial object.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	dir := path.Dir(key)
	if dir != "." {
		if err := s.root.MkdirAll(dir, dirMode); err != nil {
			return store.Object{}, wrap(err)
		}
	}
	suffix, err := randomSuffix()
	if err != nil {
		return store.Object{}, err
	}
	temp := key + tempMarker + suffix + tempSuffix
	f, err := s.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return store.Object{}, wrap(err)
	}
	committed := false
	defer func() {
		if !committed {
			f.Close()
			_ = s.root.Remove(temp) // best effort: nothing to keep
		}
	}()

	size, err := copyWithContext(ctx, f, r)
	if err != nil {
		return store.Object{}, wrap(err)
	}
	if err := f.Sync(); err != nil {
		return store.Object{}, wrap(err)
	}
	if err := f.Close(); err != nil {
		return store.Object{}, wrap(err)
	}
	if err := ctx.Err(); err != nil {
		return store.Object{}, err
	}
	if err := s.root.Rename(temp, key); err != nil {
		return store.Object{}, wrap(err)
	}
	committed = true
	s.syncDir(dir)

	info, err := s.root.Stat(key)
	if err != nil {
		return store.Object{}, wrap(err)
	}
	if info.Size() != size {
		return store.Object{}, fmt.Errorf("stored %d bytes of %q, wrote %d", info.Size(), key, size)
	}
	return store.Object{Key: key, Size: size, Modified: info.ModTime().UTC()}, nil
}

// Get opens the object's file.
func (s *Store) Get(_ context.Context, key string) (io.ReadCloser, store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, store.Object{}, err
	}
	f, err := s.root.Open(key)
	if err != nil {
		return nil, store.Object{}, wrap(err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, store.Object{}, wrap(err)
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, store.Object{}, fmt.Errorf("%w: %q", store.ErrNotFound, key)
	}
	return f, store.Object{Key: key, Size: info.Size(), Modified: info.ModTime().UTC()}, nil
}

// Stat describes the object's file.
func (s *Store) Stat(_ context.Context, key string) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	info, err := s.root.Stat(key)
	if err != nil {
		return store.Object{}, wrap(err)
	}
	if !info.Mode().IsRegular() {
		return store.Object{}, fmt.Errorf("%w: %q", store.ErrNotFound, key)
	}
	return store.Object{Key: key, Size: info.Size(), Modified: info.ModTime().UTC()}, nil
}

// Delete removes the object's file and the directories it leaves empty.
func (s *Store) Delete(_ context.Context, key string) error {
	if err := store.ValidateKey(key); err != nil {
		return err
	}
	if err := s.root.Remove(key); err != nil && !errors.Is(err, iofs.ErrNotExist) {
		return wrap(err)
	}
	s.removeEmptyParents(path.Dir(key))
	return nil
}

// DeletePrefix removes the directory prefix with everything in it.
func (s *Store) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	if prefix == "" {
		return 0, fmt.Errorf("%w: refusing to delete the whole storage", store.ErrInvalidKey)
	}
	if err := store.ValidateKey(prefix); err != nil {
		return 0, err
	}
	count := 0
	err := iofs.WalkDir(s.root.FS(), prefix, func(_ string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !d.IsDir() && isObjectName(d.Name()) {
			count++
		}
		return nil
	})
	if errors.Is(err, iofs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, wrap(err)
	}
	if err := s.root.RemoveAll(prefix); err != nil {
		return 0, wrap(err)
	}
	s.removeEmptyParents(path.Dir(prefix))
	return count, nil
}

// List reads one directory. Files that are still being written and names
// that are not valid keys are left out.
func (s *Store) List(_ context.Context, prefix string) (store.Listing, error) {
	if err := store.ValidatePrefix(prefix); err != nil {
		return store.Listing{}, err
	}
	dir := prefix
	if dir == "" {
		dir = "."
	}
	entries, err := iofs.ReadDir(s.root.FS(), dir)
	if errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return store.Listing{}, nil
	}
	if err != nil {
		return store.Listing{}, wrap(err)
	}
	var out store.Listing
	for _, e := range entries {
		name := e.Name()
		if !isObjectName(name) {
			continue
		}
		key := store.Join(prefix, name)
		if e.IsDir() {
			out.Prefixes = append(out.Prefixes, key)
			continue
		}
		info, err := e.Info()
		if errors.Is(err, iofs.ErrNotExist) {
			continue // deleted while listing
		}
		if err != nil {
			return store.Listing{}, wrap(err)
		}
		if info.Mode().IsRegular() {
			out.Objects = append(out.Objects, store.Object{Key: key, Size: info.Size(), Modified: info.ModTime().UTC()})
		}
	}
	slices.Sort(out.Prefixes)
	slices.SortFunc(out.Objects, func(a, b store.Object) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

// SweepTemporary removes files that a Put left behind when the process
// died, when they are older than olderThan, and returns how many it removed.
func (s *Store) SweepTemporary(ctx context.Context, olderThan time.Duration) (int, error) {
	cutoff := time.Now().Add(-olderThan)
	removed := 0
	err := iofs.WalkDir(s.root.FS(), ".", func(p string, d iofs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, iofs.ErrNotExist) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() || !isTemporaryName(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().After(cutoff) {
			return nil //nolint:nilerr // a file that vanished or is fresh is simply not swept
		}
		if s.root.Remove(p) == nil {
			removed++
		}
		return nil
	})
	return removed, wrap(err)
}

// removeEmptyParents removes dir and its parents while they are empty. It
// is best effort: a directory that is not empty, or in use, simply stays.
func (s *Store) removeEmptyParents(dir string) {
	for dir != "." && dir != "/" && dir != "" {
		if err := s.root.Remove(dir); err != nil {
			return
		}
		dir = path.Dir(dir)
	}
}

// syncDir flushes a directory so that a rename survives a crash. Not every
// file system supports it; the error is ignored.
func (s *Store) syncDir(dir string) {
	d, err := s.root.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	d.Close()
}

func isTemporaryName(name string) bool {
	return strings.Contains(name, tempMarker) && strings.HasSuffix(name, tempSuffix)
}

// isObjectName reports whether a directory entry can be part of a key.
func isObjectName(name string) bool { return store.ValidateKey(name) == nil }

func randomSuffix() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// copyWithContext copies r to w and stops when ctx is cancelled.
func copyWithContext(ctx context.Context, w io.Writer, r io.Reader) (int64, error) {
	buf := make([]byte, copyBufferSize)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			m, werr := w.Write(buf[:n])
			written += int64(m)
			if werr != nil {
				return written, werr
			}
		}
		if rerr == io.EOF {
			return written, nil
		}
		if rerr != nil {
			return written, rerr
		}
	}
}

// wrap maps file system errors to the store's errors.
func wrap(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, iofs.ErrNotExist):
		return fmt.Errorf("%w: %w", store.ErrNotFound, err)
	case errors.Is(err, iofs.ErrPermission), errors.Is(err, syscall.EROFS):
		return fmt.Errorf("%w: %w", store.ErrUnauthorized, err)
	case errors.Is(err, syscall.ESTALE), errors.Is(err, syscall.EIO), errors.Is(err, syscall.ENOTCONN),
		errors.Is(err, syscall.ETIMEDOUT), errors.Is(err, syscall.EHOSTDOWN), errors.Is(err, syscall.ENODEV):
		return fmt.Errorf("%w: %w", store.ErrUnavailable, err)
	}
	return err
}
