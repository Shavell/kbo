package volume

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	fsstore "github.com/Shavell/kbo/internal/store/fs"
)

const prefix = "backups/b1/volumes/shop/data"

// newStore returns a file store in a temporary directory, and the directory.
func newStore(t testing.TB) (store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := fsstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

// random returns n pseudo-random bytes, which do not compress.
func random(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, 11))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// writeFile creates the file at path with its parent directories.
func writeFile(t testing.TB, path string, data []byte, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	// WriteFile is subject to the umask.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// archived is one entry read back from a stored archive.
type archived struct {
	hdr  *tar.Header
	data []byte
}

// readArchive returns the entries of the volume artifact in s.
func readArchive(t testing.TB, s store.Store) []archived {
	t.Helper()
	_, r, err := artifact.Open(context.Background(), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var entries []archived
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the stored archive is not a valid tar stream: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read %q from the stored archive: %v", hdr.Name, err)
		}
		entries = append(entries, archived{hdr: hdr, data: data})
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		t.Fatalf("the stored archive does not verify: %v", err)
	}
	return entries
}

// names returns the names of entries in the order of the archive.
func names(entries []archived) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.hdr.Name
	}
	return out
}

// find returns the entry called name.
func find(t testing.TB, entries []archived, name string) archived {
	t.Helper()
	for _, e := range entries {
		if e.hdr.Name == name {
			return e
		}
	}
	t.Fatalf("the archive has no entry %q; it has %q", name, names(entries))
	return archived{}
}

// entry is one entry of a hand-made archive.
type entry struct {
	tar.Header
	data string
}

// tarStream returns a hand-made archive. It writes the headers as they are,
// so that an archive can be as wrong as a test needs it.
func tarStream(t testing.TB, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := e.Header
		hdr.Format = tar.FormatPAX
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.data))
		}
		// A global header holds records only; every other entry gets what
		// the test left open.
		if hdr.Typeflag != tar.TypeXGlobalHeader {
			if hdr.Mode == 0 {
				hdr.Mode = 0o644
				if hdr.Typeflag == tar.TypeDir {
					hdr.Mode = 0o755
				}
			}
			if hdr.Uid == 0 && hdr.Gid == 0 {
				hdr.Uid, hdr.Gid = os.Geteuid(), os.Getegid()
			}
			if hdr.ModTime.IsZero() {
				hdr.ModTime = time.Unix(1_700_000_000, 0)
			}
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// storeArchive stores a hand-made archive as the volume artifact in s.
func storeArchive(t testing.TB, s store.Store, entries ...entry) {
	t.Helper()
	storeStream(t, s, tarStream(t, entries...))
}

func dirEntry(name string) entry { return entry{Header: tar.Header{Typeflag: tar.TypeDir, Name: name}} }

func fileEntry(name, data string) entry {
	return entry{Header: tar.Header{Typeflag: tar.TypeReg, Name: name}, data: data}
}

func symlinkEntry(name, target string) entry {
	return entry{Header: tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target}}
}

func linkEntry(name, target string) entry {
	return entry{Header: tar.Header{Typeflag: tar.TypeLink, Name: name, Linkname: target}}
}

// paths returns the paths below root, relative to it and sorted.
func paths(t testing.TB, root string) []string {
	t.Helper()
	tree := snapshot(t, root)
	delete(tree, ".")
	return slices.Sorted(maps.Keys(tree))
}

// storeStream stores data as the tar stream of the volume artifact in s.
func storeStream(t testing.TB, s store.Store, data []byte) {
	t.Helper()
	// It replaces what the test stored at prefix before, which a writer
	// never does on its own.
	if _, err := s.DeletePrefix(context.Background(), prefix); err != nil {
		t.Fatal(err)
	}
	w, err := artifact.NewWriter(context.Background(), s, prefix, layout.VolumeName, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	_, err = w.Commit(layout.Artifact{
		Kind: layout.KindVolume, Encoding: layout.EncodingTarZstd,
		Volume: &layout.VolumeDetails{Namespace: "shop", Claim: "data"},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// state is what a test compares of one entry of a tree.
type state struct {
	kind    fs.FileMode // the type bits
	mode    uint32      // permission, setuid, setgid and sticky bits
	size    int64       // regular files
	sha256  string      // regular files
	target  string      // symbolic links
	mtime   time.Time
	uid     uint32
	gid     uint32
	inode   uint64
	nlink   uint64
	xattrs  map[string]string
	noXattr bool // the file system has no extended attributes
}

// snapshot describes every entry below root, keyed by its path relative to
// root; the root itself is ".".
func snapshot(t testing.TB, root string) map[string]state {
	t.Helper()
	tree := make(map[string]state)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		s := state{
			kind:  info.Mode().Type(),
			mode:  st.Mode & 0o7777,
			mtime: info.ModTime(),
			uid:   st.Uid,
			gid:   st.Gid,
			inode: st.Ino,
			nlink: uint64(st.Nlink),
		}
		switch {
		case info.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			s.size, s.sha256 = info.Size(), hex.EncodeToString(sum[:])
		case info.Mode()&fs.ModeSymlink != 0:
			if s.target, err = os.Readlink(path); err != nil {
				return err
			}
		}
		s.xattrs, s.noXattr = userXattrs(t, path)
		tree[rel] = s
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// userXattrs returns the extended attributes of the user namespace of the
// file at path, and whether the file system has none at all.
func userXattrs(t testing.TB, path string) (map[string]string, bool) {
	t.Helper()
	attrs, err := listXattrs(path)
	if errors.Is(err, unix.ENOTSUP) {
		return nil, true
	}
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string)
	for _, attr := range attrs {
		if !strings.HasPrefix(attr, "user.") {
			continue
		}
		value, err := getXattr(path, attr)
		if err != nil {
			t.Fatal(err)
		}
		out[attr] = string(value)
	}
	return out, false
}

// setXattr sets an extended attribute and reports whether the file system
// at path has extended attributes of that kind.
func setXattr(t testing.TB, path, attr, value string) bool {
	t.Helper()
	err := unix.Lsetxattr(path, attr, []byte(value), 0)
	if errors.Is(err, unix.ENOTSUP) {
		t.Logf("the file system of %s has no extended attributes (%s); they are not tested", path, attr)
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

// setMtimeOf sets the modification time of the file at path, of a symbolic
// link itself.
func setMtimeOf(t testing.TB, path string, mtime time.Time) {
	t.Helper()
	ts, err := unix.TimeToTimespec(mtime)
	if err != nil {
		t.Fatal(err)
	}
	times := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, ts}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, times, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
}

// layoutDetails is what the caller of Backup knows about a volume.
var layoutDetails = layout.VolumeDetails{
	Namespace: "shop", Claim: "data", Node: "node-1", RunAs: "Workload",
	User: new(int64(1000)), Group: new(int64(2000)), Groups: []int64{2000, 3000},
}
