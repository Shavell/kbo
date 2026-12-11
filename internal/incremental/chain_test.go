package incremental_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Shavell/kbo/internal/agent/volume"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/incremental"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	fsstore "github.com/Shavell/kbo/internal/store/fs"
)

func prefixOf(backup string) string { return layout.VolumePrefix(backup, "app", "data") }

// fullCopy stores a full copy of a small tree as backup b0.
func fullCopy(t testing.TB) store.Store {
	t.Helper()
	s, err := fsstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	for name, data := range map[string]string{"a": "one", "d/b": "two"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(src, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, err = volume.Backup(context.Background(), s, prefixOf("b0"), volume.BackupOptions{
		Source: src, Details: layout.VolumeDetails{Namespace: "app", Claim: "data"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// storeIncremental stores archive and index as the copy of backup b1,
// incremental on b0, with a descriptor that links them correctly.
func storeIncremental(t testing.TB, s store.Store, archive, index []byte) {
	t.Helper()
	ctx := context.Background()
	parent, err := artifact.ReadDescriptor(ctx, s, prefixOf("b0"))
	if err != nil {
		t.Fatal(err)
	}
	// It replaces the copy of b1 the test stored before, which a writer
	// never does on its own.
	if _, err := s.DeletePrefix(ctx, prefixOf("b1")); err != nil {
		t.Fatal(err)
	}
	w, err := artifact.NewWriter(ctx, s, prefixOf("b1"), layout.VolumeName, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	stream := func(name string, data []byte) *layout.Stream {
		sw, err := artifact.NewStream(ctx, s, prefixOf("b1"), name, artifact.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sw.Write(data); err != nil {
			t.Fatal(err)
		}
		st, err := sw.Finish()
		if err != nil {
			t.Fatal(err)
		}
		return &st
	}
	files, deletions := stream(layout.FilesName, index), stream(layout.DeletionsName, nil)
	if _, err := w.Write(archive); err != nil {
		t.Fatal(err)
	}
	_, err = w.Commit(layout.Artifact{
		FormatVersion: layout.IncrementalFormatVersion, Kind: layout.KindVolume, Encoding: layout.EncodingTarZstd,
		Volume: &layout.VolumeDetails{Namespace: "app", Claim: "data", Files: files, Incremental: &layout.IncrementalDetails{
			Parent: "b0", ParentSHA256: parent.SHA256, ParentFilesSHA256: parent.Volume.Files.SHA256, Depth: 1, Deletions: deletions,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func line(t testing.TB, e layout.FileEntry) []byte {
	t.Helper()
	data, err := layout.EncodeFileEntry(e)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func tarOf(t testing.TB, entries ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range entries {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write(bytes.Repeat([]byte("x"), int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const xxx = "b9c1e0e4c1a3a83b1a7cd1d7ddbdaf2b5d4f58a2c6f2e8b9e1e9e72b6e3e33f0" // not the checksum of "xxx"

func chainOf(s store.Store) []incremental.Layer {
	return []incremental.Layer{{Backup: "b0", Store: s, Prefix: prefixOf("b0")}, {Backup: "b1", Store: s, Prefix: prefixOf("b1")}}
}

func TestWriteTarRefusesAnIndexThatDisagreesWithTheArchives(t *testing.T) {
	root := layout.FileEntry{Path: ".", Type: layout.FileTypeDir, Mode: 0o755}
	for _, tc := range []struct {
		name    string
		archive []byte
		index   [][]byte
		want    error
	}{
		{"an entry the archive lacks", tarOf(t), [][]byte{line(t, root), line(t, layout.FileEntry{Path: "new", Type: "fifo", Layer: 1})}, incremental.ErrBrokenChain},
		{"an entry of another type", tarOf(t, &tar.Header{Name: "new", Typeflag: tar.TypeDir, Mode: 0o755}),
			[][]byte{line(t, root), line(t, layout.FileEntry{Path: "new", Type: "fifo", Layer: 1})}, incremental.ErrBrokenChain},
		{"contents that do not match the index", tarOf(t, &tar.Header{Name: "new", Typeflag: tar.TypeReg, Size: 3, Mode: 0o644}),
			[][]byte{line(t, root), line(t, layout.FileEntry{Path: "new", Type: "file", Size: 3, SHA256: xxx, Layer: 1})}, artifact.ErrCorrupt},
		{"an unclean archive path", tarOf(t, &tar.Header{Name: "../new", Typeflag: tar.TypeFifo}),
			[][]byte{line(t, root), line(t, layout.FileEntry{Path: "new", Type: "fifo", Layer: 1})}, artifact.ErrCorrupt},
		{"a layer beyond the chain", tarOf(t), [][]byte{line(t, root), []byte(`{"path":"a","type":"fifo","mode":0,"uid":0,"gid":0,"mtime":0,"ctime":0,"layer":2}` + "\n")}, layout.ErrInvalidFileIndex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fullCopy(t)
			storeIncremental(t, s, tc.archive, bytes.Join(tc.index, nil))
			c, err := incremental.ReadChain(context.Background(), chainOf(s))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.WriteTar(context.Background(), io.Discard); !errors.Is(err, tc.want) {
				t.Errorf("WriteTar = %v, want %v", err, tc.want)
			}
		})
	}
}

// entriesOf returns the paths and contents of an archive, by path as a
// file index writes it.
func entriesOf(t *testing.T, data []byte) ([]string, map[string]string) {
	t.Helper()
	var names []string
	contents := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names, contents
		}
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Clean(hdr.Name)
		names = append(names, name)
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		contents[name] = string(body)
	}
}

func TestWriteTarSelectedWritesTheChosenEntriesOfTheNewestTree(t *testing.T) {
	s, err := fsstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(src, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	backup := func(name, parent string) {
		t.Helper()
		opts := volume.BackupOptions{Source: src, Details: layout.VolumeDetails{Namespace: "app", Claim: "data"}}
		if parent != "" {
			opts.Parent = &volume.Parent{Backup: parent, Store: s, Prefix: prefixOf(parent)}
		}
		if _, err := volume.Backup(context.Background(), s, prefixOf(name), opts); err != nil {
			t.Fatal(err)
		}
	}
	write("a", "one")
	write("d/b", "two")
	write("d/e/f", "three")
	write("z", "last")
	backup("b0", "")
	write("a", "one, changed")
	write("d/c", "added")
	if err := os.Remove(filepath.Join(src, "d/b")); err != nil {
		t.Fatal(err)
	}
	backup("b1", "b0")

	underD := func(p string, dir bool) bool { return layout.Within(p, "d") || (dir && layout.Above(p, "d")) }
	for _, tc := range []struct {
		name     string
		layers   []incremental.Layer
		keep     func(string, bool) bool
		want     []string
		contents map[string]string
	}{
		{"a full copy", chainOf(s)[:1], underD, []string{".", "d", "d/b", "d/e", "d/e/f"}, map[string]string{"d/b": "two", "d/e/f": "three"}},
		{"a chain: newest versions, no deleted entries", chainOf(s), underD, []string{".", "d", "d/c", "d/e", "d/e/f"}, map[string]string{"d/c": "added", "d/e/f": "three"}},
		{"a changed file of the chain", chainOf(s), func(p string, dir bool) bool { return p == "a" || p == "." }, []string{".", "a"}, map[string]string{"a": "one, changed"}},
		{"everything", chainOf(s), nil, []string{".", "a", "d", "d/c", "d/e", "d/e/f", "z"}, map[string]string{"a": "one, changed", "z": "last"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := incremental.ReadChain(context.Background(), tc.layers)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := c.WriteTarSelected(context.Background(), &out, tc.keep); err != nil {
				t.Fatal(err)
			}
			names, contents := entriesOf(t, out.Bytes())
			if !slices.Equal(names, tc.want) {
				t.Errorf("entries %q, want %q", names, tc.want)
			}
			for name, want := range tc.contents {
				if contents[name] != want {
					t.Errorf("%s holds %q, want %q", name, contents[name], want)
				}
			}
		})
	}
}

func TestWriteTarSelectedVerifiesWhatItLeavesOut(t *testing.T) {
	s := fullCopy(t)
	ctx := context.Background()
	desc, err := artifact.ReadDescriptor(ctx, s, prefixOf("b0"))
	if err != nil {
		t.Fatal(err)
	}
	// A damaged chunk of the archive fails the selection too, even though
	// the entry it damages is not selected.
	key := store.Join(prefixOf("b0"), desc.Chunks[0].Name)
	rc, _, err := s.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 0xff
	if _, err := s.Put(ctx, key, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	c, err := incremental.ReadChain(ctx, chainOf(s)[:1])
	if err != nil {
		t.Fatal(err)
	}
	keep := func(p string, dir bool) bool { return p == "." }
	if err := c.WriteTarSelected(ctx, io.Discard, keep); err == nil {
		t.Fatal("WriteTarSelected of a damaged copy succeeded")
	}
}

func TestFindChain(t *testing.T) {
	s := fullCopy(t)
	storeIncremental(t, s, tarOf(t), line(t, layout.FileEntry{Path: ".", Type: layout.FileTypeDir}))
	layers, err := incremental.FindChain(context.Background(), s, "b1", "app", "data")
	if err != nil || len(layers) != 2 || layers[0].Backup != "b0" || layers[1].Backup != "b1" {
		t.Fatalf("FindChain = %+v, %v", layers, err)
	}
	if _, err := s.DeletePrefix(context.Background(), prefixOf("b0")); err != nil {
		t.Fatal(err)
	}
	if _, err := incremental.FindChain(context.Background(), s, "b1", "app", "data"); !errors.Is(err, incremental.ErrBrokenChain) {
		t.Errorf("FindChain without b0 = %v, want a broken chain", err)
	}
}

// FuzzWriteTar reads an arbitrary archive and file index as the
// incremental copy on a valid full copy. Whatever they hold, WriteTar must
// not panic, and what it accepts is a readable tar archive.
func FuzzWriteTar(f *testing.F) {
	root := `{"path":".","type":"dir","mode":493,"uid":0,"gid":0,"mtime":0,"ctime":0}` + "\n"
	f.Add(tarOf(f), []byte(root))
	f.Add(tarOf(f, &tar.Header{Name: "c", Typeflag: tar.TypeFifo}), []byte(root+`{"path":"a","type":"file","size":3,"mode":420,"uid":0,"gid":0,"mtime":0,"ctime":0,"sha256":"`+xxx+`"}`+"\n"+
		`{"path":"c","type":"fifo","mode":0,"uid":0,"gid":0,"mtime":0,"ctime":0,"layer":1}`+"\n"))
	f.Add([]byte("not a tar archive"), []byte(root+`{"path":"d","type":"dir","mode":0,"uid":0,"gid":0,"mtime":0,"ctime":0}`+"\n"))
	base := fullCopy(f)
	f.Fuzz(func(t *testing.T, archive, index []byte) {
		storeIncremental(t, base, archive, index)
		c, err := incremental.ReadChain(context.Background(), chainOf(base))
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := c.WriteTar(context.Background(), &out); err != nil {
			return
		}
		tr := tar.NewReader(&out)
		for {
			if _, err := tr.Next(); err != nil {
				if err != io.EOF {
					t.Fatalf("WriteTar wrote an archive that cannot be read: %v", err)
				}
				return
			}
		}
	})
}
