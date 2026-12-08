package volume

import (
	"archive/tar"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRestoreSkipsAVolumeThatHoldsSomething(t *testing.T) {
	tests := []struct {
		name  string
		fill  func(target string) error
		holds string
	}{
		{
			name: "a file",
			fill: func(target string) error {
				return os.WriteFile(filepath.Join(target, "existing"), []byte("mine"), 0o644)
			},
			holds: "existing",
		},
		{
			name:  "an empty directory",
			fill:  func(target string) error { return os.Mkdir(filepath.Join(target, "existing"), 0o755) },
			holds: "existing",
		},
		{
			name:  "a file called lost+found",
			fill:  func(target string) error { return os.WriteFile(filepath.Join(target, "lost+found"), nil, 0o644) },
			holds: "lost+found",
		},
		{
			name: "a file next to the directory lost+found",
			fill: func(target string) error {
				if err := os.Mkdir(filepath.Join(target, "lost+found"), 0o700); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(target, "zz"), nil, 0o644)
			},
			holds: "zz",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := t.TempDir()
			if err := tt.fill(target); err != nil {
				t.Fatal(err)
			}
			before := paths(t, target)
			s, _ := newStore(t)
			storeArchive(t, s, dirEntry("./"), fileEntry("restored", "data"))

			res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})

			if err != nil {
				t.Fatalf("Restore returned the error %v, want a skip without an error", err)
			}
			if !res.OK || !res.Skipped || !strings.Contains(res.Message, fmt.Sprintf("%q", tt.holds)) {
				t.Errorf("Result = %+v, want a skip that names %q", res, tt.holds)
			}
			if after := paths(t, target); !slices.Equal(after, before) {
				t.Errorf("the skipped volume holds %q, it held %q", after, before)
			}
		})
	}
}

func TestRestoreTreatsAVolumeWithOnlyLostAndFoundAsEmpty(t *testing.T) {
	target := t.TempDir()
	if err := os.Mkdir(filepath.Join(target, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, _ := newStore(t)
	storeArchive(t, s, dirEntry("./"), fileEntry("restored", "data"))

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})
	if err != nil {
		t.Fatal(err)
	}

	if !res.OK || res.Skipped || res.Files != 2 || res.Bytes != 4 {
		t.Errorf("Result = %+v, want OK with 2 entries and 4 bytes", res)
	}
	if got, want := paths(t, target), []string{"lost+found", "restored"}; !slices.Equal(got, want) {
		t.Errorf("the volume holds %q, want %q", got, want)
	}
}

func TestRestoreWithOverwriteReplacesFilesOfTheArchiveAndKeepsOthers(t *testing.T) {
	target := t.TempDir()
	writeFile(t, filepath.Join(target, "config"), []byte("old content, longer than the new one"), 0o600)
	writeFile(t, filepath.Join(target, "dir", "untouched"), []byte("not in the archive"), 0o644)
	writeFile(t, filepath.Join(target, "dir", "replaced"), []byte("old"), 0o644)
	if err := os.Chmod(filepath.Join(target, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, _ := newStore(t)
	dir := dirEntry("dir/")
	dir.Mode = 0o750
	config := fileEntry("config", "new content")
	config.Mode = 0o640
	storeArchive(t, s, dirEntry("./"), config, dir, fileEntry("dir/replaced", "new"), fileEntry("dir/added", "added"))

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target, Overwrite: true})
	if err != nil {
		t.Fatal(err)
	}

	if !res.OK || res.Skipped || res.Files != 5 {
		t.Errorf("Result = %+v, want OK with 5 entries", res)
	}
	want := map[string]string{
		"config":        "new content",
		"dir/untouched": "not in the archive",
		"dir/replaced":  "new",
		"dir/added":     "added",
	}
	for path, content := range want {
		got, err := os.ReadFile(filepath.Join(target, path))
		if err != nil || string(got) != content {
			t.Errorf("%s holds %q (%v), want %q", path, got, err, content)
		}
	}
	tree := snapshot(t, target)
	if tree["config"].mode != 0o640 || tree["dir"].mode != 0o750 {
		t.Errorf("config has the mode %04o and the kept directory %04o; want those of the archive, 0640 and 0750",
			tree["config"].mode, tree["dir"].mode)
	}
	if got, want := paths(t, target), []string{"config", "dir", "dir/added", "dir/replaced", "dir/untouched"}; !slices.Equal(got, want) {
		t.Errorf("the volume holds %q, want %q: no temporary file may stay", got, want)
	}
}

func TestRestoreReplacesAnEntryOfAnotherKindOnlyWithOverwrite(t *testing.T) {
	tests := []struct {
		name    string
		archive []entry
		// want is the kind of "x" after a restore that may overwrite.
		want fs.FileMode
	}{
		{
			name:    "a directory where a file is",
			archive: []entry{fileEntry("x", "a file"), dirEntry("x/"), fileEntry("x/inner", "data")},
			want:    fs.ModeDir,
		},
		{
			name:    "a file where a directory with contents is",
			archive: []entry{dirEntry("x/"), fileEntry("x/inner", "data"), fileEntry("x", "a file")},
			want:    0,
		},
		{
			name:    "a symbolic link where a directory is",
			archive: []entry{dirEntry("x/"), symlinkEntry("x", "elsewhere")},
			want:    fs.ModeSymlink,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name+", without overwrite", func(t *testing.T) {
			target := t.TempDir()
			s, _ := newStore(t)
			storeArchive(t, s, tt.archive...)

			res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})

			if err == nil || !strings.Contains(err.Error(), "in the way") || res.OK {
				t.Errorf("Restore = %+v, %v; want an error that says what is in the way", res, err)
			}
		})
		t.Run(tt.name+", with overwrite", func(t *testing.T) {
			target := t.TempDir()
			s, _ := newStore(t)
			storeArchive(t, s, tt.archive...)

			res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target, Overwrite: true})
			if err != nil {
				t.Fatal(err)
			}

			if got := snapshot(t, target)["x"].kind; got != tt.want {
				t.Errorf("x is restored as %v, want %v: the last entry of the archive", got, tt.want)
			}
			if res.Files != int64(len(tt.archive)) {
				t.Errorf("Result counts %d entries, want %d", res.Files, len(tt.archive))
			}
		})
	}
}

func TestRestoreMakesDirectoriesTheArchiveNamesLaterOrNever(t *testing.T) {
	target := t.TempDir()
	s, _ := newStore(t)
	late := dirEntry("late/")
	late.Mode = 0o2750
	late.ModTime = time.Unix(1_500_000_000, 42)
	storeArchive(t, s, fileEntry("late/inner/file", "data"), fileEntry("never/file", "data"), late)

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})
	if err != nil {
		t.Fatal(err)
	}

	if res.Files != 3 || res.Warnings != 0 {
		t.Errorf("Result = %+v, want the 3 entries of the archive and no warnings", res)
	}
	tree := snapshot(t, target)
	if got, want := paths(t, target), []string{"late", "late/inner", "late/inner/file", "never", "never/file"}; !slices.Equal(got, want) {
		t.Fatalf("the volume holds %q, want %q", got, want)
	}
	if tree["late"].mode != 0o2750 || !tree["late"].mtime.Equal(late.ModTime) {
		t.Errorf("late has the mode %04o and the time %v; want what its entry says, 2750 and %v",
			tree["late"].mode, tree["late"].mtime.UTC(), late.ModTime.UTC())
	}
	// Directories without an entry keep what they were created with; the
	// umask may take bits away.
	if mode := tree["never"].mode; mode&^0o755 != 0 || mode&0o700 != 0o700 {
		t.Errorf("never, which has no entry, has the mode %04o; want 0755 less the umask", mode)
	}
}

func TestRestoreWarnsAboutEntryTypesItDoesNotRestore(t *testing.T) {
	target := t.TempDir()
	s, _ := newStore(t)
	device := entry{Header: tar.Header{Typeflag: tar.TypeChar, Name: "null", Devmajor: 1, Devminor: 3}}
	storeArchive(t, s, fileEntry("before", "data"), device, fileEntry("after", "data"))

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})
	if err != nil {
		t.Fatal(err)
	}

	if !res.OK || res.Warnings != 1 || res.Files != 2 {
		t.Errorf("Result = %+v, want OK with 2 entries and one warning for the device node", res)
	}
	if got, want := paths(t, target), []string{"after", "before"}; !slices.Equal(got, want) {
		t.Errorf("the volume holds %q, want %q", got, want)
	}
}

func TestRestoreWarnsOncePerEntryAboutAttributesItCannotSet(t *testing.T) {
	target := t.TempDir()
	s, _ := newStore(t)
	// No file system has these attribute namespaces, whoever asks.
	records := map[string]string{
		"SCHILY.xattr.nonesuch.one": "1",
		"SCHILY.xattr.nonesuch.two": "2",
		// The label of the node the archive was made on is never set.
		"SCHILY.xattr.security.selinux": "system_u:object_r:nonesuch_t:s0",
	}
	dir := dirEntry("dir/")
	dir.PAXRecords = records
	file := fileEntry("dir/file", "data")
	file.PAXRecords = records
	storeArchive(t, s, dir, file, fileEntry("plain", "data"))

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})
	if err != nil {
		t.Fatalf("Restore returned the error %v; an attribute that cannot be set is a warning", err)
	}

	if !res.OK || res.Files != 3 || res.Warnings != 2 {
		t.Errorf("Result = %+v, want OK with 3 entries and one warning for each of the two entries with attributes", res)
	}
	if got, err := os.ReadFile(filepath.Join(target, "dir", "file")); err != nil || string(got) != "data" {
		t.Errorf("dir/file holds %q (%v), want its content despite the warning", got, err)
	}
}

func TestRestoreWarnsAboutOwnersItMayNotSet(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may give files to anyone")
	}
	target := t.TempDir()
	s, _ := newStore(t)
	foreign := func(e entry) entry {
		e.Uid, e.Gid = os.Geteuid()+1, os.Getegid()+1
		return e
	}
	storeArchive(t, s, foreign(dirEntry("dir/")), foreign(fileEntry("dir/file", "data")), foreign(symlinkEntry("link", "dir")), fileEntry("mine", "data"))

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})
	if err != nil {
		t.Fatalf("Restore returned the error %v; an owner that may not be set is a warning", err)
	}

	if !res.OK || res.Files != 4 || res.Warnings != 3 {
		t.Errorf("Result = %+v, want OK with 4 entries and a warning for each of the three with a foreign owner", res)
	}
	if got, want := paths(t, target), []string{"dir", "dir/file", "link", "mine"}; !slices.Equal(got, want) {
		t.Errorf("the volume holds %q, want %q", got, want)
	}
}

func TestRestoreWithOverwriteTwiceKeepsTheNamesOfAFileTogether(t *testing.T) {
	target := t.TempDir()
	s, _ := newStore(t)
	storeArchive(t, s, fileEntry("first", "shared"), dirEntry("dir/"), linkEntry("dir/second", "first"))

	for _, overwrite := range []bool{false, true} {
		if _, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target, Overwrite: overwrite}); err != nil {
			t.Fatalf("Restore with overwrite %v: %v", overwrite, err)
		}
	}

	tree := snapshot(t, target)
	if got, want := paths(t, target), []string{"dir", "dir/second", "first"}; !slices.Equal(got, want) {
		t.Fatalf("the volume holds %q, want %q", got, want)
	}
	if tree["first"].inode != tree["dir/second"].inode || tree["first"].nlink != 2 {
		t.Errorf("first and dir/second are the inodes %d and %d with %d names; want one file with two names",
			tree["first"].inode, tree["dir/second"].inode, tree["first"].nlink)
	}
}

func TestRestoreOfAHardLinkThatExistsLeavesNoTemporaryName(t *testing.T) {
	target := t.TempDir()
	s, _ := newStore(t)
	// The second link entry finds its name linked to the file already.
	storeArchive(t, s, fileEntry("first", "shared"), linkEntry("second", "first"), linkEntry("second", "first"))

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})
	if err != nil {
		t.Fatal(err)
	}

	if got, want := paths(t, target), []string{"first", "second"}; !slices.Equal(got, want) {
		t.Errorf("the volume holds %q, want %q", got, want)
	}
	if nlink := snapshot(t, target)["first"].nlink; nlink != 2 || res.Files != 3 {
		t.Errorf("the file has %d names and Restore counted %d entries; want 2 names from 3 entries", nlink, res.Files)
	}
}
