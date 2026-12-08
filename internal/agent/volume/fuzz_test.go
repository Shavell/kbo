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
)

// makeRemovable gives the owner access to every directory below root: an
// archive can say that a directory has no permissions at all, and the
// cleanup of the temporary directory runs as the user of the test.
func makeRemovable(root string) {
	os.Chmod(root, 0o700)
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if e.IsDir() {
			makeRemovable(filepath.Join(root, e.Name()))
		}
	}
}

// FuzzRestore extracts arbitrary bytes as the tar stream of a volume
// artifact. Whatever they say, Restore must not panic and must not create
// or change anything outside the directory it restores into.
func FuzzRestore(f *testing.F) {
	plain := func(name string, typeflag byte, link string) entry {
		return entry{Header: tar.Header{Typeflag: typeflag, Name: name, Linkname: link}}
	}
	withAttributes := fileEntry("dir/file", "content")
	withAttributes.PAXRecords = map[string]string{
		"SCHILY.xattr.user.kbo": "value",
		"SCHILY.xattr.nonesuch": "value",
		"SCHILY.xattr.":         "no name",
		"unrelated.record":      "ignored",
	}
	withAttributes.Mode = 0o6755
	closed := dirEntry("closed/")
	closed.Mode = 0o000
	seeds := [][]entry{
		// What Backup writes.
		{dirEntry("./"), dirEntry("dir/"), withAttributes, symlinkEntry("dir/link", "file"),
			linkEntry("hard", "dir/file"), plain("fifo", tar.TypeFifo, ""), closed, fileEntry("closed/file", "x")},
		// Every way out of the volume the tests know, aimed at the sentinel.
		{fileEntry("../sentinel/keep", "overwritten")},
		{fileEntry("/etc/kbo-fuzz", "absolute")},
		{dirEntry("a/"), fileEntry("a/../../sentinel/new", "x")},
		{symlinkEntry("escape", "../sentinel"), fileEntry("escape/keep", "overwritten")},
		{symlinkEntry("escape", "../sentinel"), dirEntry("escape/"), fileEntry("escape/new", "x")},
		{symlinkEntry("escape", "../sentinel"), linkEntry("stolen", "escape/keep"), fileEntry("stolen", "overwritten")},
		{linkEntry("stolen", "../sentinel/keep")},
		{symlinkEntry("escape", ".."), symlinkEntry("escape/sentinel/keep", "replaced")},
		{symlinkEntry("./", "../sentinel"), fileEntry("keep", "overwritten")},
		// Entries that take each other's place.
		{fileEntry("x", "file"), dirEntry("x/"), fileEntry("x/y", "inner"), symlinkEntry("x", "y"), plain("x", tar.TypeFifo, "")},
		{dirEntry("d/"), linkEntry("d/self", "d/self"), linkEntry("l", "d"), symlinkEntry("s", ""), linkEntry("e", "")},
		// Entries that are not restored.
		{plain("null", tar.TypeChar, ""), plain("disk", tar.TypeBlock, ""),
			{Header: tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "global"}}}},
	}
	for _, seed := range seeds {
		stream := tarStream(f, seed...)
		f.Add(stream, false)
		f.Add(stream, true)
	}
	valid := tarStream(f, seeds[0]...)
	f.Add(valid[:len(valid)-1500], false) // ends in the middle of an entry
	f.Add(valid[:700], true)              // ends in the middle of a header
	f.Add([]byte{}, false)
	f.Add([]byte("not a tar archive"), true)

	f.Fuzz(func(t *testing.T, stream []byte, overwrite bool) {
		base := t.TempDir()
		target, sentinel := filepath.Join(base, "target"), filepath.Join(base, "sentinel")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { makeRemovable(target) })
		writeFile(t, filepath.Join(sentinel, "keep"), []byte("outside the volume"), 0o644)
		before := snapshot(t, sentinel)
		s, _ := newStore(t)
		storeStream(t, s, stream)

		res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target, Overwrite: overwrite})

		if (err == nil) != res.OK {
			t.Errorf("Restore = %+v, %v; the Result and the error disagree", res, err)
		}
		if after := snapshot(t, sentinel); !reflect.DeepEqual(after, before) {
			t.Errorf("the directory next to the volume changed:\n%+v\nit was:\n%+v", after, before)
		}
		siblings, err := os.ReadDir(base)
		if err != nil {
			t.Fatal(err)
		}
		if len(siblings) != 2 {
			t.Errorf("next to the volume there are now %d entries, want the volume and the sentinel: %v", len(siblings), siblings)
		}
	})
}

// FuzzSplitName checks that no name of an archive entry yields a path that
// leaves the volume.
func FuzzSplitName(f *testing.F) {
	for _, seed := range []string{
		"", ".", "./", "a", "a/b/", "./a//b", "/", "/a", "..", "../a", "a/..", "a/../b", "a/./b",
		"...", "..a/b..", "a/ ../b", "a\\..\\b", "\x00", "a/\x00/..",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		elems, err := splitName(name)
		if err != nil {
			if !errors.Is(err, errRefused) {
				t.Errorf("splitName(%q) fails with %v, want errRefused", name, err)
			}
			if !strings.HasPrefix(name, "/") && !slices.Contains(strings.Split(name, "/"), "..") {
				t.Errorf("splitName(%q) refuses a name that is neither absolute nor has a .. element", name)
			}
			return
		}
		for _, elem := range elems {
			if elem == "" || elem == "." || elem == ".." || strings.Contains(elem, "/") {
				t.Errorf("splitName(%q) = %q, with an element that is not a plain name", name, elems)
			}
		}
		if joined := strings.Join(elems, "/"); joined != "" && !filepath.IsLocal(joined) {
			t.Errorf("splitName(%q) = %q, which is not a path below the volume", name, elems)
		}
	})
}
