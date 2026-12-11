package volume

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/incremental"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// selectTree writes the tree the tests of a restore of some paths copy.
func selectTree(t *testing.T, root string) {
	t.Helper()
	writeFile(t, filepath.Join(root, "app.conf"), []byte("listen 80\n"), 0o640)
	writeFile(t, filepath.Join(root, "data", "a.db"), []byte("rows of a"), 0o600)
	writeFile(t, filepath.Join(root, "data", "b.db"), []byte("rows of b"), 0o600)
	writeFile(t, filepath.Join(root, "data", "logs", "today.log"), []byte("log line\n"), 0o644)
	writeFile(t, filepath.Join(root, "data.old"), []byte("not below data"), 0o644)
	writeFile(t, filepath.Join(root, "other", "keep.txt"), []byte("untouched"), 0o644)
	mustDo(t, os.Symlink("data/a.db", filepath.Join(root, "current")))
	mustDo(t, os.Chmod(filepath.Join(root, "data"), 0o750))
}

// restorePaths restores the copy of shop/data in the chain of backups (the
// full copy first) into dst with the options given.
func restorePaths(s store.Store, dst string, opts RestoreOptions, chain ...string) (agent.Result, error) {
	var parents []incremental.Layer
	for _, b := range chain[:len(chain)-1] {
		parents = append(parents, incremental.Layer{Backup: b, Store: s, Prefix: copyPrefix(b)})
	}
	last := chain[len(chain)-1]
	opts.Target, opts.Parents, opts.Backup = dst, parents, last
	return Restore(context.Background(), s, copyPrefix(last), opts)
}

// liveCopy returns a volume restored in full from backup b1, standing for
// the live volume a restore of some paths repairs.
func liveCopy(t *testing.T, s store.Store) string {
	t.Helper()
	dst := t.TempDir()
	if _, err := restoreCopy(s, dst, "b1"); err != nil {
		t.Fatal(err)
	}
	return dst
}

// unchanged fails the test unless every entry of before but those named
// is in after with the same inode and modification time.
func unchanged(t *testing.T, before, after map[string]state, changed ...string) {
	t.Helper()
	for p, b := range before {
		if slices.Contains(changed, p) || b.kind.IsDir() {
			continue // directories get new entries; their times move
		}
		a, ok := after[p]
		switch {
		case !ok:
			t.Errorf("%s is gone", p)
		case a.inode != b.inode || !a.mtime.Equal(b.mtime) || a.sha256 != b.sha256:
			t.Errorf("%s was rewritten (inode %d -> %d, mtime %v -> %v)", p, b.inode, a.inode, b.mtime, a.mtime)
		}
	}
}

func TestRestoreOfSomePathsRepairsThemInPlace(t *testing.T) {
	src := t.TempDir()
	selectTree(t, src)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")
	want := snapshot(t, src)

	dst := liveCopy(t, s)
	mustDo(t, os.WriteFile(filepath.Join(dst, "data", "a.db"), []byte("damaged"), 0o600))
	mustDo(t, os.Remove(filepath.Join(dst, "app.conf")))
	writeFile(t, filepath.Join(dst, "data", "new.db"), []byte("written after the backup"), 0o600)
	before := snapshot(t, dst)

	res, err := restorePaths(s, dst, RestoreOptions{Overwrite: true, Paths: []string{"data/a.db", "/app.conf"}}, "b1")
	mustDo(t, err)
	if !res.OK || res.Files != 2 || res.SkippedFiles != 0 || res.Bytes != int64(len("rows of a")+len("listen 80\n")) {
		t.Fatalf("Restore = %+v, want 2 files", res)
	}
	after := snapshot(t, dst)
	for _, p := range []string{"data/a.db", "app.conf"} {
		if after[p].sha256 != want[p].sha256 || after[p].mode != want[p].mode || !after[p].mtime.Equal(want[p].mtime) {
			t.Errorf("%s is %+v, want %+v", p, after[p], want[p])
		}
	}
	unchanged(t, before, after, "data/a.db", "app.conf")
	if _, ok := after["data/new.db"]; !ok {
		t.Error("a file the backup does not have was removed")
	}
	if after["data"].mode != want["data"].mode {
		t.Errorf("the directory on the way has the mode %o", after["data"].mode)
	}
}

func TestRestoreOfSomePathsWithoutOverwriteKeepsWhatExists(t *testing.T) {
	src := t.TempDir()
	selectTree(t, src)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")

	dst := liveCopy(t, s)
	mustDo(t, os.WriteFile(filepath.Join(dst, "data", "a.db"), []byte("changed on purpose"), 0o600))
	mustDo(t, os.Remove(filepath.Join(dst, "data", "b.db")))
	mustDo(t, os.RemoveAll(filepath.Join(dst, "data", "logs")))
	mustDo(t, os.Chmod(filepath.Join(dst, "data"), 0o700))
	before := snapshot(t, dst)

	res, err := restorePaths(s, dst, RestoreOptions{Paths: []string{"data"}}, "b1")
	mustDo(t, err)
	// data, data/a.db exist; data/b.db, data/logs and data/logs/today.log do not.
	if !res.OK || res.Files != 3 || res.SkippedFiles != 2 {
		t.Fatalf("Restore = %+v, want 3 restored and 2 skipped", res)
	}
	after := snapshot(t, dst)
	if got, _ := os.ReadFile(filepath.Join(dst, "data", "a.db")); string(got) != "changed on purpose" {
		t.Errorf("an existing file was replaced: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dst, "data", "logs", "today.log")); string(got) != "log line\n" {
		t.Errorf("a missing file was not restored: %q", got)
	}
	if after["data"].mode != 0o700 {
		t.Errorf("an existing directory got the mode %o", after["data"].mode)
	}
	unchanged(t, before, after)
}

func TestRestoreOfSomePathsIntoAnotherDirectory(t *testing.T) {
	src := t.TempDir()
	selectTree(t, src)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")
	want := snapshot(t, src)

	dst := t.TempDir()
	writeFile(t, filepath.Join(dst, "live.txt"), []byte("the claim's own data"), 0o644)
	res, err := restorePaths(s, dst, RestoreOptions{Paths: []string{"data/logs", "current"}, TargetPath: "restored/today/"}, "b1")
	mustDo(t, err)
	if !res.OK || res.Files != 4 {
		t.Fatalf("Restore = %+v, want data (made on the way), data/logs, its file and the link", res)
	}
	got := paths(t, dst)
	wantPaths := []string{"live.txt", "restored", "restored/today", "restored/today/current", "restored/today/data", "restored/today/data/logs", "restored/today/data/logs/today.log"}
	if !slices.Equal(got, wantPaths) {
		t.Errorf("the target holds %q, want %q", got, wantPaths)
	}
	after := snapshot(t, dst)
	if after["restored/today/data/logs/today.log"].sha256 != want["data/logs/today.log"].sha256 || after["restored/today/current"].target != "data/a.db" {
		t.Error("the restored entries differ from the backup")
	}
	// A directory on the way the target lacked is made as the backup has it.
	if after["restored/today/data"].mode != want["data"].mode {
		t.Errorf("data was made with the mode %o, want %o", after["restored/today/data"].mode, want["data"].mode)
	}
}

func TestRestoreOfTheWholeVolumeIntoADirectoryNeedsItEmpty(t *testing.T) {
	src := t.TempDir()
	selectTree(t, src)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")

	dst := t.TempDir()
	writeFile(t, filepath.Join(dst, "live.txt"), []byte("the claim's own data"), 0o644)
	res, err := restorePaths(s, dst, RestoreOptions{TargetPath: "copy"}, "b1")
	mustDo(t, err)
	if !res.OK || res.Skipped {
		t.Fatalf("Restore into a missing directory = %+v", res)
	}
	assertSameTree(t, snapshot(t, src), snapshot(t, filepath.Join(dst, "copy")))

	res, err = restorePaths(s, dst, RestoreOptions{TargetPath: "copy"}, "b1")
	mustDo(t, err)
	if !res.Skipped || !strings.Contains(res.Message, `the directory "copy" of the volume is not empty`) {
		t.Errorf("a second restore into the directory = %+v, want it skipped", res)
	}
}

func TestRestoreOfAPathTheBackupLacksWritesNothing(t *testing.T) {
	src := t.TempDir()
	selectTree(t, src)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")

	dst := t.TempDir()
	res, err := restorePaths(s, dst, RestoreOptions{Paths: []string{"app.conf", "data/c.db", "dat"}, TargetPath: "restored"}, "b1")
	if err == nil || res.OK {
		t.Fatalf("Restore = %+v, %v; want a failure", res, err)
	}
	if !strings.Contains(err.Error(), `nothing at "data/c.db", "dat": nothing was restored`) {
		t.Errorf("the error %q does not name the missing paths", err)
	}
	if got := paths(t, dst); len(got) != 0 {
		t.Errorf("the target holds %q", got)
	}
}

func TestRestoreOfAHardLinkBringsItsFirstName(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "a", "first"), []byte("shared contents"), 0o644)
	mustDo(t, os.MkdirAll(filepath.Join(src, "b"), 0o755))
	mustDo(t, os.Link(filepath.Join(src, "a", "first"), filepath.Join(src, "b", "second")))
	writeFile(t, filepath.Join(src, "a", "other"), []byte("not selected"), 0o644)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")

	dst := t.TempDir()
	res, err := restorePaths(s, dst, RestoreOptions{Paths: []string{"b/second"}}, "b1")
	mustDo(t, err)
	if !res.OK || res.Warnings != 0 {
		t.Fatalf("Restore = %+v", res)
	}
	got := snapshot(t, dst)
	if _, ok := got["a/other"]; ok {
		t.Error("an entry next to the first name was restored")
	}
	if got["b/second"].sha256 != got["a/first"].sha256 || got["b/second"].inode != got["a/first"].inode {
		t.Errorf("b/second and a/first are not one file: %+v, %+v", got["b/second"], got["a/first"])
	}
}

func TestRestoreOfSomePathsOfAChainTakesTheNewestVersions(t *testing.T) {
	src := t.TempDir()
	selectTree(t, src)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")
	mustDo(t, os.WriteFile(filepath.Join(src, "data", "a.db"), []byte("rows of a, second version"), 0o600))
	mustDo(t, os.Remove(filepath.Join(src, "data", "b.db")))
	writeFile(t, filepath.Join(src, "data", "c.db"), []byte("rows of c"), 0o600)
	backupCopy(t, s, src, "b2", "b1", "")
	mustDo(t, os.WriteFile(filepath.Join(src, "app.conf"), []byte("listen 8080\n"), 0o640))
	backupCopy(t, s, src, "b3", "b2", "")
	want := snapshot(t, src)

	dst := t.TempDir()
	res, err := restorePaths(s, dst, RestoreOptions{Paths: []string{"data", "app.conf"}}, "b1", "b2", "b3")
	mustDo(t, err)
	if !res.OK {
		t.Fatalf("Restore = %+v", res)
	}
	got := snapshot(t, dst)
	if !slices.Equal(paths(t, dst), []string{"app.conf", "data", "data/a.db", "data/c.db", "data/logs", "data/logs/today.log"}) {
		t.Errorf("restored %q", paths(t, dst))
	}
	for _, p := range []string{"app.conf", "data/a.db", "data/c.db", "data/logs/today.log"} {
		if got[p].sha256 != want[p].sha256 {
			t.Errorf("%s is not the newest version", p)
		}
	}

	// A file deleted in the chain is not in its tree.
	_, err = restorePaths(s, t.TempDir(), RestoreOptions{Paths: []string{"data/b.db"}}, "b1", "b2", "b3")
	if err == nil || !strings.Contains(err.Error(), `nothing at "data/b.db"`) {
		t.Errorf("restoring a deleted file: %v", err)
	}
	// It is in the tree of the full copy.
	_, err = restorePaths(s, t.TempDir(), RestoreOptions{Paths: []string{"data/b.db"}}, "b1")
	mustDo(t, err)
}

func TestRestoreOfSomePathsNeverWritesThroughALink(t *testing.T) {
	src := t.TempDir()
	selectTree(t, src)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")

	for _, overwrite := range []bool{false, true} {
		base := t.TempDir()
		dst, outside := filepath.Join(base, "volume"), filepath.Join(base, "outside")
		writeFile(t, filepath.Join(outside, "a.db"), []byte("outside the volume"), 0o644)
		mustDo(t, os.Mkdir(dst, 0o755))
		// The directory on the way to the selected file is a link out of
		// the volume.
		mustDo(t, os.Symlink(outside, filepath.Join(dst, "data")))

		_, err := restorePaths(s, dst, RestoreOptions{Overwrite: overwrite, Paths: []string{"data/a.db"}}, "b1")
		if got, _ := os.ReadFile(filepath.Join(outside, "a.db")); string(got) != "outside the volume" {
			t.Errorf("overwrite %v: the file outside the volume now holds %q", overwrite, got)
		}
		if names := paths(t, outside); !slices.Equal(names, []string{"a.db"}) {
			t.Errorf("overwrite %v: the directory outside holds %q", overwrite, names)
		}
		if !overwrite {
			if err == nil {
				t.Error("a restore through a link that may not be replaced succeeded")
			}
			continue
		}
		mustDo(t, err)
		info, err := os.Lstat(filepath.Join(dst, "data"))
		mustDo(t, err)
		if !info.IsDir() {
			t.Errorf("data is %v, want a directory in place of the link", info.Mode())
		}
	}

	// A target directory through a link is refused.
	base := t.TempDir()
	dst := filepath.Join(base, "volume")
	mustDo(t, os.Mkdir(dst, 0o755))
	mustDo(t, os.Mkdir(filepath.Join(base, "outside"), 0o755))
	mustDo(t, os.Symlink(filepath.Join(base, "outside"), filepath.Join(dst, "restored")))
	if _, err := restorePaths(s, dst, RestoreOptions{TargetPath: "restored/x", Paths: []string{"app.conf"}}, "b1"); !errors.Is(err, errRefused) {
		t.Errorf("a target directory through a link: %v, want it refused", err)
	}
	if names := paths(t, filepath.Join(base, "outside")); len(names) != 0 {
		t.Errorf("the directory outside holds %q", names)
	}
}

func TestRestoreRefusesPathsOutsideTheVolume(t *testing.T) {
	src := t.TempDir()
	selectTree(t, src)
	s, _ := newStore(t)
	backupCopy(t, s, src, "b1", "", "")
	for _, opts := range []RestoreOptions{
		{Paths: []string{"../outside"}},
		{Paths: []string{"data/../../outside"}},
		{Paths: []string{"data/./a.db"}},
		{Paths: []string{"/"}},
		{Paths: []string{"a\x00b"}},
		{TargetPath: "../outside"},
		{TargetPath: "a/../.."},
		{TargetPath: "/"},
	} {
		base := t.TempDir()
		dst := filepath.Join(base, "volume")
		mustDo(t, os.Mkdir(dst, 0o755))
		_, err := restorePaths(s, dst, opts, "b1")
		if !errors.Is(err, layout.ErrInvalidSelectedPath) {
			t.Errorf("%+v: %v, want the path refused", opts, err)
		}
		if names := paths(t, base); !slices.Equal(names, []string{"volume"}) {
			t.Errorf("%+v: wrote %q", opts, names)
		}
	}
}

func TestRestoreOfSomePathsOfACopyWithoutFileIndex(t *testing.T) {
	s, _ := newStore(t)
	storeArchive(t, s,
		dirEntry("./"), dirEntry("a/"), fileEntry("a/first", "shared"), fileEntry("a/other", "other"),
		dirEntry("b/"), linkEntry("b/second", "a/first"), fileEntry("c", "c"))

	dst := t.TempDir()
	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: dst, Paths: []string{"b", "c"}})
	mustDo(t, err)
	// The first name of the link cannot be known in advance: the link is
	// left out with a warning.
	if !res.OK || res.Warnings != 1 || !slices.Equal(paths(t, dst), []string{"b", "c"}) {
		t.Errorf("Restore = %+v, restored %q", res, paths(t, dst))
	}

	dst = t.TempDir()
	_, err = Restore(context.Background(), s, prefix, RestoreOptions{Target: dst, Paths: []string{"c", "d"}})
	if err == nil || !strings.Contains(err.Error(), `nothing at "d"`) {
		t.Errorf("Restore of a missing path = %v", err)
	}
	if !slices.Equal(paths(t, dst), []string{"c"}) {
		t.Errorf("restored %q", paths(t, dst))
	}
}

func TestSelectionClassifies(t *testing.T) {
	s, err := newSelection([]string{"/data/db/", "etc/app.conf", "data/db"})
	mustDo(t, err)
	s.links["x/y/first"] = struct{}{}
	s.linkDirs["x"], s.linkDirs["x/y"] = struct{}{}, struct{}{}
	for _, c := range []struct {
		path string
		dir  bool
		want action
	}{
		{".", true, aboveEntry},
		{"data", true, aboveEntry},
		{"data", false, skipEntry},
		{"data/db", true, restoreEntry},
		{"data/db/t1", false, restoreEntry},
		{"data/db2", false, skipEntry},
		{"data/d", true, skipEntry},
		{"etc", true, aboveEntry},
		{"etc/app.conf", false, restoreEntry},
		{"etc/app.conf.bak", false, skipEntry},
		{"x/y", true, aboveEntry},
		{"x/y/first", false, restoreEntry},
		{"x/y/second", false, skipEntry},
		{"other", true, skipEntry},
	} {
		if got := s.classify(c.path, c.dir); got != c.want {
			t.Errorf("classify(%q, %v) = %d, want %d", c.path, c.dir, got, c.want)
		}
	}
	if len(s.paths) != 2 {
		t.Errorf("paths %q, want the duplicate dropped", s.paths)
	}
	if _, err := newSelection(nil); err == nil {
		t.Error("an empty selection was accepted")
	}
	if _, err := newSelection(make([]string, MaxPaths+1)); err == nil {
		t.Error("too many paths were accepted")
	}
}

// FuzzRestoreSelected extracts arbitrary bytes as the tar stream of a
// volume artifact (without file index, so the extraction picks the
// entries) with arbitrary paths and target directory. Whatever they say,
// Restore must not panic and must not create or change anything outside
// the directory it restores into.
func FuzzRestoreSelected(f *testing.F) {
	seeds := [][]entry{
		{dirEntry("./"), dirEntry("dir/"), fileEntry("dir/file", "content"), symlinkEntry("dir/link", "file"), linkEntry("hard", "dir/file")},
		{fileEntry("../sentinel/keep", "overwritten")},
		{dirEntry("a/"), fileEntry("a/../../sentinel/new", "x")},
		{symlinkEntry("escape", "../sentinel"), fileEntry("escape/keep", "overwritten")},
		{symlinkEntry("escape", "../sentinel"), dirEntry("escape/"), fileEntry("escape/new", "x")},
		{symlinkEntry("escape", "../sentinel"), linkEntry("stolen", "escape/keep")},
		{fileEntry("x", "file"), dirEntry("x/"), fileEntry("x/y", "inner"), symlinkEntry("x", "y")},
	}
	for _, seed := range seeds {
		stream := tarStream(f, seed...)
		f.Add(stream, "dir,escape/keep,x/y,hard", "", false)
		f.Add(stream, "escape", "restored", true)
		f.Add(stream, "a,stolen", "escape", true)
	}
	f.Fuzz(func(t *testing.T, stream []byte, paths, targetPath string, overwrite bool) {
		base := t.TempDir()
		target, sentinel := filepath.Join(base, "target"), filepath.Join(base, "sentinel")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { makeRemovable(target) })
		writeFile(t, filepath.Join(sentinel, "keep"), []byte("outside the volume"), 0o644)
		// A link out of the volume that a target directory could follow.
		if err := os.Symlink(sentinel, filepath.Join(target, "escape")); err != nil {
			t.Fatal(err)
		}
		before := snapshot(t, sentinel)
		s, _ := newStore(t)
		storeStream(t, s, stream)

		res, err := Restore(context.Background(), s, prefix, RestoreOptions{
			Target: target, Overwrite: overwrite, Paths: strings.Split(paths, ","), TargetPath: targetPath,
		})

		if (err == nil) != res.OK {
			t.Errorf("Restore = %+v, %v; the Result and the error disagree", res, err)
		}
		if after := snapshot(t, sentinel); !reflect.DeepEqual(after, before) {
			t.Errorf("the directory next to the volume changed:\n%+v\nit was:\n%+v", after, before)
		}
		if siblings, err := os.ReadDir(base); err != nil || len(siblings) != 2 {
			t.Errorf("next to the volume there are now %v (%v), want the volume and the sentinel", siblings, err)
		}
	})
}

// FuzzSelectionScan reads arbitrary bytes as the file index a restore of
// some paths reads first. Whatever it holds, the scan must not panic, and
// the first names it adds are clean paths.
func FuzzSelectionScan(f *testing.F) {
	root := `{"path":".","type":"dir","mode":493,"uid":0,"gid":0,"mtime":0,"ctime":0}` + "\n"
	f.Add([]byte(root+`{"path":"a","type":"file","size":1,"mode":420,"uid":0,"gid":0,"mtime":0,"ctime":0,"sha256":"`+strings.Repeat("0", 64)+`"}`+"\n"+
		`{"path":"b","type":"dir","mode":493,"uid":0,"gid":0,"mtime":0,"ctime":0}`+"\n"+
		`{"path":"b/c","type":"hardlink","link":"a","mode":0,"uid":0,"gid":0,"mtime":0,"ctime":0}`+"\n"), "b")
	f.Add([]byte(root), "a")
	f.Add([]byte("{}\n"), "../x")
	f.Fuzz(func(t *testing.T, data []byte, path string) {
		s, err := newSelection([]string{path})
		if err != nil {
			return
		}
		_ = s.scan(layout.NewFileIndexReader(bytes.NewReader(data), 2))
		for link := range s.links {
			if !layout.ValidPath(link) || link == layout.RootPath {
				t.Fatalf("the scan added the first name %q", link)
			}
		}
		for dir := range s.linkDirs {
			if !layout.ValidPath(dir) || dir == layout.RootPath {
				t.Fatalf("the scan added the directory %q", dir)
			}
		}
		_ = s.missing()
	})
}
