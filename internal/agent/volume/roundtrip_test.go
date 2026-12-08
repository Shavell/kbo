package volume

import (
	"bytes"
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// buildTree fills root with one of everything the archive format holds and
// gives every entry, the root included, a modification time of its own with
// nanoseconds.
func buildTree(t *testing.T, root string) {
	t.Helper()
	writeFile(t, filepath.Join(root, "file.txt"), []byte("hello volume\n"), 0o640)
	writeFile(t, filepath.Join(root, "empty"), nil, 0o600)
	// Larger than the copy buffer, and not a multiple of it.
	writeFile(t, filepath.Join(root, "big.bin"), random(3*copyBufferSize+4321, 1), 0o644)
	writeFile(t, filepath.Join(root, "dir", "nested", "deep.txt"), []byte("deep"), 0o444)
	writeFile(t, filepath.Join(root, "setuid"), []byte("#!/bin/true\n"), 0o755)
	writeFile(t, filepath.Join(root, "name with spaces, ünïcödé and a\nnewline"), []byte("odd"), 0o644)
	writeFile(t, filepath.Join(root, strings.Repeat("long-name-", 20)), []byte("long"), 0o644)
	deep := filepath.Join(root, strings.Repeat("deep-directory/", 30))
	writeFile(t, filepath.Join(deep, "bottom"), []byte("bottom"), 0o644)
	// A file with a hole in the middle and one at the end.
	sparse := append(append([]byte("head"), make([]byte, 2*copyBufferSize)...), "tail"...)
	writeFile(t, filepath.Join(root, "sparse"), append(sparse, make([]byte, copyBufferSize)...), 0o644)

	for path, mode := range map[string]fs.FileMode{
		"setuid":     0o755 | fs.ModeSetuid,
		"dir":        0o750 | fs.ModeSetgid,
		"dir/nested": 0o700,
	} {
		if err := os.Chmod(filepath.Join(root, path), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "sticky"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "sticky"), 0o777|fs.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "empty-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"link":            "file.txt",
		"dir/up":          "../file.txt",
		"dangling":        "/nonexistent/absolute/target",
		"link-to-dir":     "dir",
		"link-out-of-dir": "../../..",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(root, "file.txt"), filepath.Join(root, "dir", "hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "file.txt"), filepath.Join(root, "zz-hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "fifo"), 0o620); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "fifo"), 0o620); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o750); err != nil {
		t.Fatal(err)
	}

	if setXattr(t, filepath.Join(root, "file.txt"), "user.kbo.text", "a value") {
		setXattr(t, filepath.Join(root, "file.txt"), "user.kbo.binary", "\x00\x01\xff=\n")
		setXattr(t, filepath.Join(root, "file.txt"), "user.kbo.empty", "")
		setXattr(t, filepath.Join(root, "dir"), "user.kbo.dir", "on a directory")
		setXattr(t, root, "user.kbo.root", "on the root")
	}

	// Times last, deepest first: creating an entry changes the time of its
	// directory.
	var paths []string
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		paths = append(paths, path)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range slices.Backward(paths) {
		setMtimeOf(t, path, time.Unix(1_600_000_000+int64(i)*3600, 123_456_789+int64(i)))
	}
}

func TestRestoreOfABackupReproducesEveryEntryAndAttribute(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	buildTree(t, src)
	s, _ := newStore(t)

	backedUp, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src})
	if err != nil {
		t.Fatal(err)
	}
	if !backedUp.OK || backedUp.Warnings != 0 {
		t.Fatalf("Backup = %+v, want OK without warnings", backedUp)
	}
	restored, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: dst})
	if err != nil {
		t.Fatal(err)
	}
	if !restored.OK || restored.Skipped || restored.Warnings != 0 {
		t.Fatalf("Restore = %+v, want OK without warnings", restored)
	}

	want, got := snapshot(t, src), snapshot(t, dst)
	if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))) {
		t.Fatalf("restored paths:\n%q\nwant:\n%q", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
	if restored.Files != int64(len(want)) || backedUp.Files != int64(len(want)) {
		t.Errorf("Backup counted %d entries and Restore %d, the tree has %d", backedUp.Files, restored.Files, len(want))
	}
	var contents int64
	for path, w := range want {
		g := got[path]
		// Every name of a file with several names has its size; the
		// archive holds the contents once.
		if w.kind.IsRegular() && (w.nlink == 1 || path == "dir/hardlink") {
			contents += w.size
		}
		if g.kind != w.kind {
			t.Errorf("%q is restored as %v, want %v", path, g.kind, w.kind)
			continue
		}
		if g.kind&fs.ModeSymlink == 0 && g.mode != w.mode {
			t.Errorf("%q has the mode %04o, want %04o", path, g.mode, w.mode)
		}
		if g.size != w.size || g.sha256 != w.sha256 {
			t.Errorf("%q has %d bytes with the checksum %s, want %d and %s", path, g.size, g.sha256, w.size, w.sha256)
		}
		if g.target != w.target {
			t.Errorf("%q points to %q, want %q", path, g.target, w.target)
		}
		if !g.mtime.Equal(w.mtime) {
			t.Errorf("%q has the modification time %v, want %v", path, g.mtime.UTC(), w.mtime.UTC())
		}
		if g.uid != w.uid || g.gid != w.gid {
			t.Errorf("%q belongs to %d:%d, want %d:%d", path, g.uid, g.gid, w.uid, w.gid)
		}
		if g.nlink != w.nlink && g.kind&fs.ModeDir == 0 {
			t.Errorf("%q has %d names, want %d", path, g.nlink, w.nlink)
		}
		switch {
		case w.noXattr || g.noXattr:
			t.Logf("%q: no extended attributes on this file system; not compared", path)
		case !maps.Equal(g.xattrs, w.xattrs):
			t.Errorf("%q has the extended attributes %q, want %q", path, g.xattrs, w.xattrs)
		}
	}
	if backedUp.Bytes != contents || restored.Bytes != contents {
		t.Errorf("Backup counted %d content bytes and Restore %d, want %d", backedUp.Bytes, restored.Bytes, contents)
	}
	if got["file.txt"].inode != got["dir/hardlink"].inode || got["file.txt"].inode != got["zz-hardlink"].inode {
		t.Errorf("file.txt, dir/hardlink and zz-hardlink are the inodes %d, %d and %d, want one file with three names",
			got["file.txt"].inode, got["dir/hardlink"].inode, got["zz-hardlink"].inode)
	}
}

func TestRestoreBringsBackOwners(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files to other users needs root")
	}
	src, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(src, "dir", "file"), []byte("data"), 0o640)
	writeFile(t, filepath.Join(src, "setuid"), []byte("data"), 0o755)
	if err := os.Symlink("dir/file", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	owners := map[string][2]int{
		".":        {7, 8},
		"dir":      {5, 6},
		"dir/file": {1000, 2000},
		"setuid":   {1000, 1000},
		"link":     {3, 4},
	}
	for path, owner := range owners {
		if err := os.Lchown(filepath.Join(src, path), owner[0], owner[1]); err != nil {
			t.Fatal(err)
		}
	}
	// After the owner: giving a file away clears these bits.
	if err := os.Chmod(filepath.Join(src, "setuid"), 0o755|fs.ModeSetuid|fs.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	s, _ := newStore(t)

	if _, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src}); err != nil {
		t.Fatal(err)
	}
	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: dst})
	if err != nil {
		t.Fatal(err)
	}
	if res.Warnings != 0 {
		t.Errorf("Restore as root reported %d warnings, want none", res.Warnings)
	}

	got := snapshot(t, dst)
	for path, owner := range owners {
		if g := got[path]; int(g.uid) != owner[0] || int(g.gid) != owner[1] {
			t.Errorf("%q belongs to %d:%d, want %d:%d", path, g.uid, g.gid, owner[0], owner[1])
		}
	}
	if mode := got["setuid"].mode; mode != 0o6755 {
		t.Errorf("setuid has the mode %04o after its owner was set, want 6755", mode)
	}
}

func TestRestoreFillsDirectoriesTheArchiveMarksReadOnly(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(src, "sealed", "inner", "file"), []byte("data"), 0o444)
	sealed := []string{filepath.Join(src, "sealed", "inner"), filepath.Join(src, "sealed")}
	for _, dir := range sealed {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	// The cleanup of the temporary directories needs to write to them.
	t.Cleanup(func() {
		for _, root := range []string{src, dst} {
			os.Chmod(filepath.Join(root, "sealed"), 0o755)
			os.Chmod(filepath.Join(root, "sealed", "inner"), 0o755)
		}
	})
	s, _ := newStore(t)

	if _, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src}); err != nil {
		t.Fatal(err)
	}
	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: dst})
	if err != nil {
		t.Fatal(err)
	}
	if res.Warnings != 0 {
		t.Errorf("Restore reported %d warnings, want none", res.Warnings)
	}

	got := snapshot(t, dst)
	if got["sealed/inner/file"].size != 4 {
		t.Errorf("the file below the read-only directories was not restored: %+v", got["sealed/inner/file"])
	}
	for _, path := range []string{"sealed", "sealed/inner"} {
		if got[path].mode != 0o555 {
			t.Errorf("%q has the mode %04o when the restore is over, want 0555", path, got[path].mode)
		}
	}
}

func TestRestoreLeavesHolesWhereTheArchiveHoldsZeros(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	const size = 64 * copyBufferSize
	content := make([]byte, size)
	copy(content[size/2:], "data in the middle")
	writeFile(t, filepath.Join(src, "sparse"), content, 0o644)
	s, _ := newStore(t)

	if _, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src}); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: dst}); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(dst, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("the restored file has %d bytes that differ from the %d archived", len(got), len(content))
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(dst, "sparse"), &st); err != nil {
		t.Fatal(err)
	}
	if allocated := st.Blocks * 512; allocated > size/2 {
		t.Errorf("the restored file of %d bytes, nearly all zeros, takes %d bytes on the disk", size, allocated)
	}
}
