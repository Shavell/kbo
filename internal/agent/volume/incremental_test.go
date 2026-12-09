package volume

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/incremental"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// copyPrefix returns the directory of the copy of shop/data in a backup.
func copyPrefix(backup string) string { return layout.VolumePrefix(backup, "shop", "data") }

// backupCopy copies src as the copy of shop/data in backup, incremental on
// parent unless parent is "".
func backupCopy(t *testing.T, s store.Store, src, backup, parent string, detection string) agent.Result {
	t.Helper()
	opts := BackupOptions{Source: src, Details: layout.VolumeDetails{Namespace: "shop", Claim: "data"}, ChangeDetection: detection}
	if parent != "" {
		opts.Parent = &Parent{Backup: parent, Store: s, Prefix: copyPrefix(parent)}
	}
	res, err := Backup(context.Background(), s, copyPrefix(backup), opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// restoreCopy restores the chain of backups (the full copy first) into dst.
func restoreCopy(s store.Store, dst string, chain ...string) (agent.Result, error) {
	var parents []incremental.Layer
	for _, b := range chain[:len(chain)-1] {
		parents = append(parents, incremental.Layer{Backup: b, Store: s, Prefix: copyPrefix(b)})
	}
	last := chain[len(chain)-1]
	return Restore(context.Background(), s, copyPrefix(last), RestoreOptions{Target: dst, Parents: parents, Backup: last})
}

// archiveOf returns the entries of the archive of a copy by path, as a
// file index names them.
func archiveOf(t *testing.T, s store.Store, backup string) map[string]*tar.Header {
	t.Helper()
	_, rc, err := artifact.Open(context.Background(), s, copyPrefix(backup))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	out := map[string]*tar.Header{}
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		out[entryPath(hdr.Name)] = hdr
	}
	if _, err := io.Copy(io.Discard, rc); err != nil {
		t.Fatal(err)
	}
	return out
}

// deletionsOf returns the deletion list of an incremental copy.
func deletionsOf(t *testing.T, s store.Store, backup string) []layout.Deletion {
	t.Helper()
	desc, err := artifact.ReadDescriptor(context.Background(), s, copyPrefix(backup))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := artifact.OpenStream(context.Background(), s, copyPrefix(backup), *desc.Volume.Incremental.Deletions)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	var out []layout.Deletion
	r := layout.NewDeletionReader(rc)
	for {
		d, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
}

// indexOf returns the file index of a copy.
func indexOf(t *testing.T, s store.Store, backup string) []layout.FileEntry {
	t.Helper()
	desc, err := artifact.ReadDescriptor(context.Background(), s, copyPrefix(backup))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := artifact.OpenStream(context.Background(), s, copyPrefix(backup), *desc.Volume.Files)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	var out []layout.FileEntry
	r := layout.NewFileIndexReader(rc, desc.Volume.Depth())
	for {
		e, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
}

// assertSameTree compares a restored tree with the source, entry by entry.
func assertSameTree(t *testing.T, want, got map[string]state) {
	t.Helper()
	if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))) {
		t.Fatalf("restored paths:\n%q\nwant:\n%q", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
	for path, w := range want {
		g := got[path]
		switch {
		case g.kind != w.kind:
			t.Errorf("%q is restored as %v, want %v", path, g.kind, w.kind)
		case g.kind&fs.ModeSymlink == 0 && g.mode != w.mode:
			t.Errorf("%q has the mode %04o, want %04o", path, g.mode, w.mode)
		case g.size != w.size || g.sha256 != w.sha256:
			t.Errorf("%q has %d bytes with the checksum %s, want %d and %s", path, g.size, g.sha256, w.size, w.sha256)
		case g.target != w.target:
			t.Errorf("%q points to %q, want %q", path, g.target, w.target)
		case !g.mtime.Equal(w.mtime):
			t.Errorf("%q has the modification time %v, want %v", path, g.mtime.UTC(), w.mtime.UTC())
		case g.uid != w.uid || g.gid != w.gid:
			t.Errorf("%q belongs to %d:%d, want %d:%d", path, g.uid, g.gid, w.uid, w.gid)
		case g.nlink != w.nlink && g.kind&fs.ModeDir == 0:
			t.Errorf("%q has %d names, want %d", path, g.nlink, w.nlink)
		case !w.noXattr && !g.noXattr && !maps.Equal(g.xattrs, w.xattrs):
			t.Errorf("%q has the extended attributes %q, want %q", path, g.xattrs, w.xattrs)
		}
	}
}

// keepMtime runs change on the entry at path and gives it its
// modification time back, the way a tool that preserves times would.
func keepMtime(t *testing.T, path string, change func()) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	change()
	setMtimeOf(t, path, info.ModTime())
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestIncrementalCopyHoldsWhatChanged(t *testing.T) {
	src := t.TempDir()
	at := func(p string) string { return filepath.Join(src, p) }
	for _, name := range []string{
		"unchanged", "touched", "same-size", "resized", "chmod", "xattr", "renamed", "deleted",
		"file-to-dir", "file-to-symlink", "linked", "rewritten-link",
	} {
		writeFile(t, at(name), []byte("contents of "+name), 0o644)
	}
	writeFile(t, at("dir-to-file/inner"), []byte("inner"), 0o644)
	writeFile(t, at("gone/a"), []byte("a"), 0o644)
	writeFile(t, at("gone/b/c"), []byte("c"), 0o644)
	mustDo(t, os.Symlink("unchanged", at("symlink-to-file")))
	mustDo(t, os.Symlink("unchanged", at("retargeted")))
	mustDo(t, os.Link(at("rewritten-link"), at("rewritten-link2")))
	hasXattrs := setXattr(t, at("xattr"), "user.kbo", "one")
	for i, p := range []string{"unchanged", "touched", "same-size", "resized", "chmod", "xattr"} {
		setMtimeOf(t, at(p), time.Unix(1_600_000_000+int64(i), 0))
	}
	s, _ := newStore(t)
	full := backupCopy(t, s, src, "b1", "", "")
	if full.Parent != "" || full.Depth != 0 {
		t.Fatalf("the first copy = %+v, want a full one", full)
	}

	// The changes.
	keepMtime(t, at("touched"), func() { mustDo(t, os.Chmod(at("touched"), 0o644)) })                                      // the change time only
	keepMtime(t, at("same-size"), func() { mustDo(t, os.WriteFile(at("same-size"), []byte("CONTENTS OF same-size"), 0)) }) // same size and time
	keepMtime(t, at("resized"), func() { mustDo(t, os.WriteFile(at("resized"), []byte("longer contents of resized"), 0)) })
	mustDo(t, os.Chmod(at("chmod"), 0o600))
	if hasXattrs {
		keepMtime(t, at("xattr"), func() { setXattr(t, at("xattr"), "user.kbo", "two") })
	}
	mustDo(t, os.Rename(at("renamed"), at("renamed-now")))
	mustDo(t, os.Remove(at("deleted")))
	mustDo(t, os.Remove(at("file-to-dir")))
	writeFile(t, at("file-to-dir/inside"), []byte("inside"), 0o644)
	mustDo(t, os.Remove(at("file-to-symlink")))
	mustDo(t, os.Symlink("unchanged", at("file-to-symlink")))
	mustDo(t, os.RemoveAll(at("dir-to-file")))
	writeFile(t, at("dir-to-file"), []byte("now a file"), 0o644)
	mustDo(t, os.Remove(at("symlink-to-file")))
	writeFile(t, at("symlink-to-file"), []byte("now a file"), 0o644)
	mustDo(t, os.Remove(at("retargeted")))
	mustDo(t, os.Symlink("touched", at("retargeted")))
	mustDo(t, os.RemoveAll(at("gone")))
	mustDo(t, os.Link(at("linked"), at("linked-too"))) // a new name of an unchanged file
	mustDo(t, os.WriteFile(at("rewritten-link"), []byte("rewritten through one name"), 0))
	writeFile(t, at("added"), []byte("new"), 0o644)

	inc := backupCopy(t, s, src, "b2", "b1", "")
	if inc.Parent != "b1" || inc.Depth != 1 || inc.Warnings != 0 {
		t.Fatalf("the second copy = %+v, want an incremental one on b1 without warnings", inc)
	}
	archived := archiveOf(t, s, "b2")
	for _, p := range []string{
		"same-size", "resized", "chmod", "renamed-now", "file-to-dir", "file-to-dir/inside", "file-to-symlink",
		"dir-to-file", "symlink-to-file", "retargeted", "linked-too", "rewritten-link", "rewritten-link2", "added", ".",
	} {
		if archived[p] == nil {
			t.Errorf("%q changed and is not in the incremental archive", p)
		}
	}
	if hasXattrs && archived["xattr"] == nil {
		t.Errorf("xattr changed its extended attributes and is not in the incremental archive")
	}
	for _, p := range []string{"unchanged", "touched", "linked", "symlink-to-file-gone"} {
		if archived[p] != nil {
			t.Errorf("%q did not change and is in the incremental archive", p)
		}
	}
	if h := archived["linked-too"]; h != nil && (h.Typeflag != tar.TypeLink || h.Linkname != "linked") {
		t.Errorf("linked-too is archived as %q to %q, want a hard link to linked", h.Typeflag, h.Linkname)
	}
	if h := archived["rewritten-link2"]; h != nil && (h.Typeflag != tar.TypeLink || h.Linkname != "rewritten-link") {
		t.Errorf("rewritten-link2 is archived as %q to %q, want a hard link to rewritten-link", h.Typeflag, h.Linkname)
	}
	wantDeleted := []layout.Deletion{
		{Path: "deleted", Type: "file"},
		{Path: "dir-to-file", Type: "dir"}, {Path: "dir-to-file/inner", Type: "file"},
		{Path: "file-to-dir", Type: "file"}, {Path: "file-to-symlink", Type: "file"},
		{Path: "gone", Type: "dir"}, {Path: "gone/a", Type: "file"}, {Path: "gone/b", Type: "dir"}, {Path: "gone/b/c", Type: "file"},
		{Path: "renamed", Type: "file"},
		{Path: "symlink-to-file", Type: "symlink"},
	}
	if got := deletionsOf(t, s, "b2"); !slices.Equal(got, wantDeleted) {
		t.Errorf("deletions:\n%v\nwant\n%v", got, wantDeleted)
	}
	desc, err := artifact.ReadDescriptor(context.Background(), s, copyPrefix("b2"))
	mustDo(t, err)
	if desc.FormatVersion != layout.IncrementalFormatVersion || desc.Volume.Incremental.ParentSHA256 == "" {
		t.Errorf("the incremental descriptor has format %d and %+v", desc.FormatVersion, desc.Volume.Incremental)
	}
	if inc.BytesSaved == 0 || desc.Volume.Incremental.UnchangedBytes != inc.BytesSaved {
		t.Errorf("bytes saved: result %d, descriptor %d", inc.BytesSaved, desc.Volume.Incremental.UnchangedBytes)
	}

	dst := t.TempDir()
	res, err := restoreCopy(s, dst, "b1", "b2")
	mustDo(t, err)
	if !res.OK || res.Warnings != 0 {
		t.Fatalf("Restore = %+v", res)
	}
	got := snapshot(t, dst)
	assertSameTree(t, snapshot(t, src), got)
	if got["linked"].inode != got["linked-too"].inode || got["rewritten-link"].inode != got["rewritten-link2"].inode {
		t.Errorf("hard links are not restored as one file each")
	}
}

func TestIncrementalChainOfThreeRestoresTheNewestTree(t *testing.T) {
	src := t.TempDir()
	buildTree(t, src)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")

	// Add, modify, delete, chmod.
	writeFile(t, filepath.Join(src, "dir", "added"), []byte("added in b2"), 0o640)
	mustDo(t, os.WriteFile(filepath.Join(src, "big.bin"), random(2*copyBufferSize, 9), 0))
	mustDo(t, os.Remove(filepath.Join(src, "empty")))
	mustDo(t, os.Chmod(filepath.Join(src, "setuid"), 0o700))
	r2 := backupCopy(t, s, src, "b2", "b1", "")

	// A file whose contents change but keep their size and time: found
	// by its change time and checksum.
	keepMtime(t, filepath.Join(src, "file.txt"), func() {
		mustDo(t, os.WriteFile(filepath.Join(src, "file.txt"), []byte("HELLO VOLUME\n"), 0))
	})
	mustDo(t, os.RemoveAll(filepath.Join(src, "dir", "nested")))
	mustDo(t, os.Link(filepath.Join(src, "dir", "added"), filepath.Join(src, "added-link")))
	r3 := backupCopy(t, s, src, "b3", "b2", ChangeDetectionContent)
	if r2.Depth != 1 || r3.Depth != 2 || r3.Parent != "b2" {
		t.Fatalf("depths %d and %d, parent %q", r2.Depth, r3.Depth, r3.Parent)
	}
	if r3.Bytes >= r2.Bytes+int64(len(random(3*copyBufferSize+4321, 1))) {
		t.Errorf("the third copy archived %d content bytes", r3.Bytes)
	}

	entries := indexOf(t, s, "b3")
	layers := map[int]int{}
	for _, e := range entries {
		layers[e.Layer]++
	}
	if layers[0] == 0 || layers[1] == 0 || layers[2] == 0 {
		t.Errorf("the index of b3 takes entries from the layers %v, want all three", layers)
	}

	dst := t.TempDir()
	res, err := restoreCopy(s, dst, "b1", "b2", "b3")
	mustDo(t, err)
	if !res.OK || res.Warnings != 0 {
		t.Fatalf("Restore = %+v", res)
	}
	got := snapshot(t, dst)
	assertSameTree(t, snapshot(t, src), got)
	if got["file.txt"].inode != got["zz-hardlink"].inode || got["dir/added"].inode != got["added-link"].inode {
		t.Errorf("hard links are not one file each after the chain")
	}

	// The tree as one archive is the same tree.
	ch, err := incremental.ReadChain(context.Background(), []incremental.Layer{
		{Backup: "b1", Store: s, Prefix: copyPrefix("b1")}, {Backup: "b2", Store: s, Prefix: copyPrefix("b2")}, {Backup: "b3", Store: s, Prefix: copyPrefix("b3")},
	})
	mustDo(t, err)
	var buf bytes.Buffer
	mustDo(t, ch.WriteTar(context.Background(), &buf))
	other := t.TempDir()
	storeStream(t, s, buf.Bytes())
	_, err = Restore(context.Background(), s, prefix, RestoreOptions{Target: other})
	mustDo(t, err)
	assertSameTree(t, got, snapshot(t, other))
}

func TestIncrementalRestoreRefusesABrokenChain(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "a"), []byte("one"), 0o644)
	s, dir := newStore(t)
	backupCopy(t, s, src, "b1", "", "")
	writeFile(t, filepath.Join(src, "b"), []byte("two"), 0o644)
	backupCopy(t, s, src, "b2", "b1", "")

	t.Run("without the parent", func(t *testing.T) {
		_, err := restoreCopy(s, t.TempDir(), "b2")
		if !errors.Is(err, incremental.ErrBrokenChain) || !strings.Contains(err.Error(), "b1") {
			t.Errorf("got %v, want a broken chain that names b1", err)
		}
	})
	t.Run("a parent that was replaced", func(t *testing.T) {
		other := t.TempDir()
		writeFile(t, filepath.Join(other, "x"), []byte("another tree"), 0o644)
		backupCopy(t, s, other, "b0", "", "")
		_, err := Restore(context.Background(), s, copyPrefix("b2"), RestoreOptions{
			Target: t.TempDir(), Backup: "b2",
			Parents: []incremental.Layer{{Backup: "b1", Store: s, Prefix: copyPrefix("b0")}},
		})
		if !errors.Is(err, incremental.ErrBrokenChain) || !strings.Contains(err.Error(), "replaced") {
			t.Errorf("got %v, want a parent that was replaced", err)
		}
	})
	t.Run("a damaged parent", func(t *testing.T) {
		chunk := filepath.Join(dir, copyPrefix("b1"), layout.ChunkName(layout.VolumeName, 0))
		saved, err := os.ReadFile(chunk)
		mustDo(t, err)
		t.Cleanup(func() { os.WriteFile(chunk, saved, 0o640) })
		damaged := slices.Clone(saved)
		damaged[len(damaged)/2] ^= 0xff
		mustDo(t, os.WriteFile(chunk, damaged, 0o640))
		_, err = restoreCopy(s, t.TempDir(), "b1", "b2")
		if !errors.Is(err, artifact.ErrCorrupt) {
			t.Errorf("got %v, want corrupt data", err)
		}
	})
	t.Run("a missing parent", func(t *testing.T) {
		_, err := s.DeletePrefix(context.Background(), copyPrefix("b1"))
		mustDo(t, err)
		_, err = restoreCopy(s, t.TempDir(), "b1", "b2")
		if !errors.Is(err, incremental.ErrBrokenChain) || !strings.Contains(err.Error(), "parent copy in backup b1") {
			t.Errorf("got %v, want a broken chain that names the parent", err)
		}
	})
}

func TestIncrementalFallsBackToAFullCopy(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "a"), []byte("one"), 0o644)
	s, _ := newStore(t)

	// A parent written by a kbo without file indexes: format 1, no index.
	w, err := artifact.NewWriter(context.Background(), s, copyPrefix("old"), layout.VolumeName, artifact.Options{})
	mustDo(t, err)
	_, err = w.Write(tarStream(t, dirEntry("./"), fileEntry("a", "one")))
	mustDo(t, err)
	_, err = w.Commit(layout.Artifact{Kind: layout.KindVolume, Encoding: layout.EncodingTarZstd,
		Volume: &layout.VolumeDetails{Namespace: "shop", Claim: "data"}})
	mustDo(t, err)

	for _, parent := range []string{"old", "nonexistent"} {
		res := backupCopy(t, s, src, "new-"+parent, parent, "")
		desc, err := artifact.ReadDescriptor(context.Background(), s, copyPrefix("new-"+parent))
		mustDo(t, err)
		if res.Parent != "" || res.Warnings != 1 || desc.Volume.Incremental != nil || desc.FormatVersion != layout.BaseFormatVersion ||
			!strings.Contains(desc.Warnings[0], "full copy") {
			t.Errorf("parent %s: %+v, descriptor %+v, warnings %q; want a full copy with a warning", parent, res, desc.Volume, desc.Warnings)
		}
		dst := t.TempDir()
		_, err = restoreCopy(s, dst, "new-"+parent)
		mustDo(t, err)
		assertSameTree(t, snapshot(t, src), snapshot(t, dst))
	}
	// A copy of format 1 restores as it always did.
	dst := t.TempDir()
	_, err = restoreCopy(s, dst, "old")
	mustDo(t, err)
	if got := paths(t, dst); !slices.Equal(got, []string{"a"}) {
		t.Errorf("the format 1 copy restores %q", got)
	}
}

func TestIncrementalOfAnUnchangedTreeArchivesNothing(t *testing.T) {
	src := t.TempDir()
	buildTree(t, src)
	s, _ := newStore(t)
	full := backupCopy(t, s, src, "b1", "", "")
	inc := backupCopy(t, s, src, "b2", "b1", "")
	if inc.Files != 0 || inc.Bytes != 0 || inc.BytesSaved != full.Bytes {
		t.Errorf("the copy of an unchanged tree = %+v, want nothing archived and %d bytes saved", inc, full.Bytes)
	}
	if len(deletionsOf(t, s, "b2")) != 0 {
		t.Errorf("deletions in an unchanged tree")
	}
	dst := t.TempDir()
	_, err := restoreCopy(s, dst, "b1", "b2")
	mustDo(t, err)
	assertSameTree(t, snapshot(t, src), snapshot(t, dst))
}

func TestIncrementalRestoreOverwritesWhatTheTreeHas(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(src, "keep"), []byte("one"), 0o644)
	writeFile(t, filepath.Join(src, "change"), []byte("one"), 0o644)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")
	mustDo(t, os.WriteFile(filepath.Join(src, "change"), []byte("two"), 0o644))
	backupCopy(t, s, src, "b2", "b1", "")

	writeFile(t, filepath.Join(dst, "change"), []byte("stale"), 0o644)
	writeFile(t, filepath.Join(dst, "other"), []byte("not in the backup"), 0o644)
	res, err := restoreCopy(s, dst, "b1", "b2")
	mustDo(t, err)
	if !res.Skipped {
		t.Fatalf("a restore into a volume with files and no overwrite = %+v, want skipped", res)
	}
	_, err = Restore(context.Background(), s, copyPrefix("b2"), RestoreOptions{
		Target: dst, Overwrite: true, Backup: "b2",
		Parents: []incremental.Layer{{Backup: "b1", Store: s, Prefix: copyPrefix("b1")}},
	})
	mustDo(t, err)
	for name, want := range map[string]string{"keep": "one", "change": "two", "other": "not in the backup"} {
		if got, _ := os.ReadFile(filepath.Join(dst, name)); string(got) != want {
			t.Errorf("%s holds %q, want %q", name, got, want)
		}
	}
}

// entryPath returns the path of an archive entry as a file index writes it.
func entryPath(name string) string {
	name = strings.TrimSuffix(name, "/")
	if name == "." || name == "" {
		return layout.RootPath
	}
	return strings.TrimPrefix(name, "./")
}
