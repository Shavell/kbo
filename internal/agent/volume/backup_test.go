package volume

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

func TestBackupStoresRelativePathsInTheOrderOfTheNames(t *testing.T) {
	src := t.TempDir()
	for _, path := range []string{"b/y", "b/x", "a", "c/d/e", "B"} {
		writeFile(t, filepath.Join(src, path), []byte(path), 0o644)
	}
	if err := os.Symlink("/etc", filepath.Join(src, "b", "z-link")); err != nil {
		t.Fatal(err)
	}
	s, _ := newStore(t)

	if _, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src}); err != nil {
		t.Fatal(err)
	}

	// The root first, a directory before what it holds, names in byte
	// order, and nothing from behind the symbolic link.
	want := []string{"./", "B", "a", "b/", "b/x", "b/y", "b/z-link", "c/", "c/d/", "c/d/e"}
	entries := readArchive(t, s)
	if got := names(entries); !slices.Equal(got, want) {
		t.Fatalf("archive holds %q, want %q", got, want)
	}
	if link := find(t, entries, "b/z-link").hdr; link.Typeflag != tar.TypeSymlink || link.Linkname != "/etc" {
		t.Errorf("b/z-link is stored with the type %q and the target %q, want a symbolic link to /etc", link.Typeflag, link.Linkname)
	}
	for _, e := range entries {
		if e.hdr.Format != tar.FormatPAX {
			t.Errorf("%q is stored in the format %v, want PAX", e.hdr.Name, e.hdr.Format)
		}
		if e.hdr.Uname != "" || e.hdr.Gname != "" {
			t.Errorf("%q carries the owner names %q and %q, want numeric owners only", e.hdr.Name, e.hdr.Uname, e.hdr.Gname)
		}
	}
}

func TestBackupDescribesTheVolumeInTheDescriptor(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "a", "one"), []byte("12345"), 0o644)
	writeFile(t, filepath.Join(src, "two"), []byte("123"), 0o644)
	s, _ := newStore(t)

	res, err := Backup(context.Background(), s, prefix, BackupOptions{
		Source:  src,
		Version: "v9.9.9",
		Details: layoutDetails,
	})
	if err != nil {
		t.Fatal(err)
	}

	desc, err := artifact.ReadDescriptor(context.Background(), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if desc.Kind != "volume" || desc.Encoding != "tar+zstd" || desc.Version != "v9.9.9" {
		t.Errorf("descriptor is kind %q, encoding %q, version %q; want volume, tar+zstd, v9.9.9", desc.Kind, desc.Encoding, desc.Version)
	}
	want := layoutDetails
	want.Entries, want.FileBytes = 4, 8 // the root, a, a/one, two
	if desc.Volume == nil || desc.Volume.Files == nil || desc.Volume.Files.Entries != 4 || desc.Volume.Incremental != nil {
		t.Fatalf("descriptor describes the file index as %+v, want 4 entries of a full copy", desc.Volume)
	}
	files := desc.Volume.Files
	want.Files = files
	if !reflect.DeepEqual(*desc.Volume, want) {
		t.Errorf("descriptor describes the volume as %+v, want %+v", desc.Volume, want)
	}
	if desc.WarningCount != 0 || len(desc.Warnings) != 0 {
		t.Errorf("descriptor has %d warnings %q, want none", desc.WarningCount, desc.Warnings)
	}
	if !res.OK || res.Files != 4 || res.Bytes != 8 || res.StoredBytes != desc.StoredBytes+files.StoredBytes || desc.StoredBytes == 0 {
		t.Errorf("Result = %+v, want OK with 4 files, 8 bytes and the %d stored bytes of the archive and its index", res, desc.StoredBytes+files.StoredBytes)
	}
}

func TestBackupLeavesOutLostAndFoundAtTheTopOnly(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "lost+found", "#1234"), []byte("recovered"), 0o600)
	writeFile(t, filepath.Join(src, "data", "lost+found", "mine"), []byte("data"), 0o600)
	s, _ := newStore(t)

	res, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"./", "data/", "data/lost+found/", "data/lost+found/mine"}
	if got := names(readArchive(t, s)); !slices.Equal(got, want) {
		t.Errorf("archive holds %q, want %q", got, want)
	}
	if res.Warnings != 0 {
		t.Errorf("leaving out lost+found counted %d warnings, want none", res.Warnings)
	}
}

func TestBackupArchivesAFileCalledLostAndFound(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "lost+found"), []byte("a file, not the directory of the file system"), 0o600)
	s, _ := newStore(t)

	if _, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src}); err != nil {
		t.Fatal(err)
	}

	if got, want := names(readArchive(t, s)), []string{"./", "lost+found"}; !slices.Equal(got, want) {
		t.Errorf("archive holds %q, want %q", got, want)
	}
}

func TestBackupStoresLaterNamesOfAFileAsLinks(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "b", "first"), []byte("shared content"), 0o644)
	if err := os.Link(filepath.Join(src, "b", "first"), filepath.Join(src, "c")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(src, "b", "first"), filepath.Join(src, "b", "second")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(src, "single"), []byte("one name"), 0o644)
	s, _ := newStore(t)

	res, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src})
	if err != nil {
		t.Fatal(err)
	}

	entries := readArchive(t, s)
	first := find(t, entries, "b/first")
	if first.hdr.Typeflag != tar.TypeReg || string(first.data) != "shared content" {
		t.Errorf("b/first, the first name in the archive, has the type %q and the content %q; want the file itself", first.hdr.Typeflag, first.data)
	}
	for _, name := range []string{"b/second", "c"} {
		link := find(t, entries, name)
		if link.hdr.Typeflag != tar.TypeLink || link.hdr.Linkname != "b/first" || len(link.data) != 0 {
			t.Errorf("%s has the type %q, the target %q and %d bytes; want a link to b/first without content",
				name, link.hdr.Typeflag, link.hdr.Linkname, len(link.data))
		}
	}
	if got := res.Bytes; got != int64(len("shared content")+len("one name")) {
		t.Errorf("Result counts %d content bytes, want the shared content once", got)
	}
}

func TestBackupSkipsASocketWithoutAWarning(t *testing.T) {
	src := t.TempDir()
	if err := unix.Mknod(filepath.Join(src, "socket"), unix.S_IFSOCK|0o600, 0); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(src, "file"), []byte("data"), 0o644)
	s, _ := newStore(t)

	res, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src})
	if err != nil {
		t.Fatal(err)
	}

	if got, want := names(readArchive(t, s)), []string{"./", "file"}; !slices.Equal(got, want) {
		t.Errorf("archive holds %q, want %q", got, want)
	}
	if res.Warnings != 0 {
		t.Errorf("a socket counted %d warnings, want none", res.Warnings)
	}
}

func TestBackupSkipsADeviceNodeWithAWarning(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("making a device node needs root")
	}
	src := t.TempDir()
	if err := unix.Mknod(filepath.Join(src, "null"), unix.S_IFCHR|0o600, int(unix.Mkdev(1, 3))); err != nil {
		t.Skipf("this environment does not allow device nodes: %v", err)
	}
	writeFile(t, filepath.Join(src, "file"), []byte("data"), 0o644)
	s, _ := newStore(t)

	res, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src})
	if err != nil {
		t.Fatal(err)
	}

	if got, want := names(readArchive(t, s)), []string{"./", "file"}; !slices.Equal(got, want) {
		t.Errorf("archive holds %q, want %q", got, want)
	}
	desc, err := artifact.ReadDescriptor(context.Background(), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"null: is a device node and is not in the archive"}; res.Warnings != 1 || !slices.Equal(desc.Warnings, want) {
		t.Errorf("Result counts %d warnings, the descriptor says %q; want %q", res.Warnings, desc.Warnings, want)
	}
}

func TestBackupWarnsAboutAnAttributeNameATarArchiveCannotHold(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "file"), []byte("data"), 0o644)
	if !setXattr(t, filepath.Join(src, "file"), "user.a=b", "value") {
		t.Skip("no extended attributes on this file system")
	}
	setXattr(t, filepath.Join(src, "file"), "user.plain", "kept")
	s, _ := newStore(t)

	res, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src})
	if err != nil {
		t.Fatal(err)
	}

	file := find(t, readArchive(t, s), "file")
	if string(file.data) != "data" || file.hdr.PAXRecords["SCHILY.xattr.user.plain"] != "kept" {
		t.Errorf("the file is stored with the content %q and the records %q; want it complete but for the one attribute", file.data, file.hdr.PAXRecords)
	}
	desc, err := artifact.ReadDescriptor(context.Background(), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if res.Warnings != 1 || len(desc.Warnings) != 1 || !strings.Contains(desc.Warnings[0], `"user.a=b"`) {
		t.Errorf("Result counts %d warnings, the descriptor says %q; want one that names user.a=b", res.Warnings, desc.Warnings)
	}
}

func TestBackupStopsWithoutADescriptorWhenTheContextIsCancelled(t *testing.T) {
	src := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		writeFile(t, filepath.Join(src, name), random(2*copyBufferSize, 5), 0o644)
	}
	s, _ := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	res, err := Backup(ctx, s, prefix, BackupOptions{
		Source: src,
		afterStat: func(rel string) {
			if rel == "b" {
				cancel()
			}
		},
	})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Backup returned the error %v, want context.Canceled", err)
	}
	if res.OK {
		t.Errorf("Result = %+v, want a failure", res)
	}
	if _, err := s.Stat(context.Background(), layout.DescriptorKey(prefix)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a descriptor exists after the cancelled backup (Stat: %v)", err)
	}
}

func TestBackupOfAMissingDirectoryFails(t *testing.T) {
	s, _ := newStore(t)

	res, err := Backup(context.Background(), s, prefix, BackupOptions{Source: filepath.Join(t.TempDir(), "missing")})

	if !errors.Is(err, os.ErrNotExist) || res.OK {
		t.Fatalf("Backup = %+v, %v; want a failure that says the directory does not exist", res, err)
	}
}
