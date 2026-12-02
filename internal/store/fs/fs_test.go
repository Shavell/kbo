package fs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/storetest"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store { return open(t) }, storetest.Options{})
}

func TestNewRefusesAMissingDirectory(t *testing.T) {
	if _, err := New(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("New of a missing directory = %v, want ErrNotFound", err)
	}
}

func TestPutCreatesFilesTheOwnerAndGroupCanRead(t *testing.T) {
	s := open(t)
	if _, err := s.Put(context.Background(), "backups/b1/kbo-backup.json", bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(s.dir, "backups/b1/kbo-backup.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o007 != 0 {
		t.Fatalf("object file mode is %o, want no access for others", perm)
	}
	dir, err := os.Stat(filepath.Join(s.dir, "backups/b1"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := dir.Mode().Perm(); perm&0o007 != 0 {
		t.Fatalf("directory mode is %o, want no access for others", perm)
	}
}

func TestDeleteRemovesDirectoriesItLeavesEmpty(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if _, err := s.Put(ctx, "backups/b1/etcd/artifact.json", bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, "backups/b2/kbo-backup.json", bytes.NewReader([]byte("y"))); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "backups/b1/etcd/artifact.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "backups/b1")); !os.IsNotExist(err) {
		t.Fatalf("the emptied directory backups/b1 still exists (%v)", err)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "backups/b2/kbo-backup.json")); err != nil {
		t.Fatalf("Delete removed a sibling: %v", err)
	}
}

func TestListLeavesOutFilesThatAreStillWritten(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if _, err := s.Put(ctx, "backups/b1/done", bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	// What a Put that is in flight, or died, leaves in the directory.
	if err := os.WriteFile(filepath.Join(s.dir, "backups/b1/data.tar.zst.00000~0123456789abcdef.tmp"), []byte("partial"), 0o640); err != nil {
		t.Fatal(err)
	}
	listing, err := s.List(ctx, "backups/b1")
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Objects) != 1 || listing.Objects[0].Key != "backups/b1/done" {
		t.Fatalf("List = %+v, want only backups/b1/done", listing.Objects)
	}
	n, err := s.DeletePrefix(ctx, "backups/b1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("DeletePrefix counted %d objects, want 1 (the temporary file is not an object)", n)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "backups/b1")); !os.IsNotExist(err) {
		t.Fatal("DeletePrefix left the temporary file behind")
	}
}

func TestSweepTemporaryRemovesOnlyOldLeftovers(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if _, err := s.Put(ctx, "backups/b1/done", bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(s.dir, "backups/b1/a~0000000000000001.tmp")
	fresh := filepath.Join(s.dir, "backups/b1/b~0000000000000002.tmp")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("partial"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	n, err := s.SweepTemporary(ctx, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("SweepTemporary removed %d files, want 1", n)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("the stale temporary file still exists")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("the fresh temporary file was removed: a Put may still be writing it")
	}
	if _, err := os.Stat(filepath.Join(s.dir, "backups/b1/done")); err != nil {
		t.Fatal("SweepTemporary removed an object")
	}
}

func TestOperationsDoNotFollowSymlinksOutOfTheRoot(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := open(t)
	ctx := context.Background()
	if err := os.Symlink(outside, filepath.Join(s.dir, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Get(ctx, "escape/secret"); err == nil {
		t.Fatal("Get followed a symbolic link out of the root")
	}
	if _, err := s.Put(ctx, "escape/planted", bytes.NewReader([]byte("x"))); err == nil {
		t.Fatal("Put followed a symbolic link out of the root")
	}
	if _, err := os.Stat(filepath.Join(outside, "planted")); !os.IsNotExist(err) {
		t.Fatal("Put wrote outside the root")
	}
	if _, err := s.DeletePrefix(ctx, "escape"); err == nil {
		// Removing the link itself is fine; what lies behind it must stay.
		t.Log("DeletePrefix removed the link")
	}
	if _, err := os.Stat(filepath.Join(outside, "secret")); err != nil {
		t.Fatalf("a file outside the root was removed: %v", err)
	}
}
