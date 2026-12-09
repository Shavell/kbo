package volume

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/layout"
)

// A file that changed so shortly before it was read that a further change
// could carry the same change time (file systems keep coarse times) cannot
// vouch for its contents by its metadata: its entry has no inode number,
// and the next copy reads it and compares its checksum.
func TestRecentlyChangedFilesAreComparedByContentNextTime(t *testing.T) {
	s, _ := newStore(t)
	src := t.TempDir()
	mustDo(t, os.WriteFile(filepath.Join(src, "fresh"), []byte("one"), 0o644))

	opts := func(now time.Time) BackupOptions {
		return BackupOptions{Source: src, Details: layout.VolumeDetails{Namespace: "shop", Claim: "data"}, now: func() time.Time { return now }}
	}
	if _, err := Backup(context.Background(), s, copyPrefix("b1"), opts(time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(context.Background(), s, copyPrefix("b2"), opts(time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	inode := func(backup string) uint64 {
		for _, e := range indexOf(t, s, backup) {
			if e.Path == "fresh" {
				return e.Inode
			}
		}
		t.Fatalf("%s has no entry for fresh", backup)
		return 0
	}
	if got := inode("b1"); got != 0 {
		t.Errorf("a file changed just before it was read has the inode %d in the index, want none", got)
	}
	if got := inode("b2"); got == 0 {
		t.Error("a file changed long before it was read has no inode in the index")
	}

	// A snapshot holds the files as they were when it was taken, which can
	// be long before they are read: the time of the snapshot counts. The
	// live file may have changed again right after it, keeping its change
	// time.
	snap := opts(time.Now().Add(time.Hour))
	snap.ContentsAt = time.Now()
	if _, err := Backup(context.Background(), s, copyPrefix("b3"), snap); err != nil {
		t.Fatal(err)
	}
	if got := inode("b3"); got != 0 {
		t.Errorf("a file changed just before its snapshot was taken has the inode %d in the index, want none", got)
	}

	// A parent entry without an inode is compared by content even though
	// the metadata of the file matches it in every other respect.
	a := &archiver{ctx: context.Background(), buf: make([]byte, 64), warn: &warnings{}}
	f, err := os.Open(filepath.Join(src, "fresh"))
	mustDo(t, err)
	defer f.Close()
	e := layout.FileEntry{Path: "fresh", Type: layout.FileTypeFile, Size: 3, MTime: 1, CTime: 2}
	prev := e
	prev.SHA256 = strings.Repeat("0", 64)
	if a.unchangedFile(f, &e, &prev) {
		t.Error("an entry without an inode is taken as unchanged by its metadata")
	}
}
