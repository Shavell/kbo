package layout

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

const sum = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func TestComparePaths(t *testing.T) {
	// The order a walk of the tree yields: a directory, then what it holds,
	// each directory's names in byte order.
	ordered := []string{".", "a", "a/b", "a/b/c", "a/c", "a.c", "a0", "b", "b/a"}
	for i, a := range ordered {
		for j, b := range ordered {
			want := 0
			switch {
			case i < j:
				want = -1
			case i > j:
				want = 1
			}
			if got := ComparePaths(a, b); got != want {
				t.Errorf("ComparePaths(%q, %q) = %d, want %d", a, b, got, want)
			}
		}
	}
	shuffled := slices.Clone(ordered)
	slices.Reverse(shuffled)
	slices.SortFunc(shuffled, ComparePaths)
	if !slices.Equal(shuffled, ordered) {
		t.Errorf("sorted: %q", shuffled)
	}
}

func TestValidPath(t *testing.T) {
	for p, want := range map[string]bool{
		".": true, "a": true, "a/b": true, "a b/ c": true, "\xff\xfe": true,
		"": false, "/a": false, "a/": false, "a//b": false, "./a": false, "a/../b": false, "..": false, "a/./b": false, "a\x00b": false,
	} {
		if got := ValidPath(p); got != want {
			t.Errorf("ValidPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestCleanSelectedPath(t *testing.T) {
	for in, want := range map[string]string{
		"a": "a", "/a": "a", "a/": "a", "/a/b/": "a/b", "a b/c d": "a b/c d", "..a/b..": "..a/b..", ".hidden": ".hidden", "*": "*",
		"\xff": "\xff",
	} {
		if got, err := CleanSelectedPath(in); err != nil || got != want {
			t.Errorf("CleanSelectedPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "/", "//", ".", "./", "/.", "..", "../a", "a/..", "a/../b", "a//b", "//a", "a//", "./a", "a/./b", "a\x00b", "/" + strings.Repeat("a", MaxSelectedPath)} {
		if got, err := CleanSelectedPath(in); !errors.Is(err, ErrInvalidSelectedPath) {
			t.Errorf("CleanSelectedPath(%q) = %q, %v; want it refused", in, got, err)
		}
	}
}

func TestWithinAndAbove(t *testing.T) {
	cases := []struct {
		p, sel        string
		within, above bool
	}{
		{".", "a", false, true},
		{"a", "a", true, false},
		{"a/b", "a", true, false},
		{"a/b/c", "a", true, false},
		{"ab", "a", false, false},
		{"a.b", "a", false, false},
		{"a", "a/b", false, true},
		{"a", "ab/c", false, false},
		{"a/b", "a/b/c/d", false, true},
		{"a/c", "a/b/c", false, false},
		{"b", "a", false, false},
	}
	for _, c := range cases {
		if got := Within(c.p, c.sel); got != c.within {
			t.Errorf("Within(%q, %q) = %v", c.p, c.sel, got)
		}
		if got := Above(c.p, c.sel); got != c.above {
			t.Errorf("Above(%q, %q) = %v", c.p, c.sel, got)
		}
	}
}

func TestFileIndexRoundTrip(t *testing.T) {
	entries := []FileEntry{
		{Path: ".", Type: FileTypeDir, Mode: 0o755, MTime: 1, CTime: 2, Inode: 2, Links: 3},
		{Path: "a", Type: FileTypeFile, Size: 5, Mode: 0o4755, UID: 1000, GID: 1000, MTime: 1_700_000_000_123_456_789, SHA256: sum, Xattrs: sum, Links: 2, Layer: 2},
		{Path: "a\xff", Type: FileTypeSymlink, Link: "target\xfe", Mode: 0o777},
		{Path: "b", Type: FileTypeHardlink, Link: "a", Links: 2, Layer: 1},
		{Path: "c", Type: FileTypeFifo, Mode: 0o600},
	}
	var buf bytes.Buffer
	for _, e := range entries {
		line, err := EncodeFileEntry(e)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(line)
	}
	r := NewFileIndexReader(&buf, 2)
	for _, want := range entries {
		got, err := r.Next()
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("read %+v, want %+v", got, want)
		}
	}
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("after the last entry: %v, want EOF", err)
	}
}

func TestFileIndexRefuses(t *testing.T) {
	root := `{"path":".","type":"dir","mode":493,"uid":0,"gid":0,"mtime":0,"ctime":0}` + "\n"
	file := func(path string) string {
		return `{"path":"` + path + `","type":"file","size":1,"mode":420,"uid":0,"gid":0,"mtime":0,"ctime":0,"sha256":"` + sum + `"}` + "\n"
	}
	for _, tc := range []struct{ name, data, want string }{
		{"no root first", file("a"), "not the root"},
		{"out of order", root + file("b") + file("a"), "not in order"},
		{"twice", root + file("a") + file("a"), "not in order"},
		{"unclean path", root + file("a/../b"), "not clean"},
		{"absolute path", root + file("/etc"), "not clean"},
		{"cut", root + strings.TrimSuffix(file("a"), "\n"), "no end"},
		{"no checksum", root + `{"path":"a","type":"file","mode":0,"uid":0,"gid":0,"mtime":0,"ctime":0}` + "\n", "checksum"},
		{"unknown type", root + `{"path":"a","type":"socket","mode":0,"uid":0,"gid":0,"mtime":0,"ctime":0}` + "\n", "unknown type"},
		{"later hard link", root + `{"path":"a","type":"hardlink","link":"b","mode":0,"uid":0,"gid":0,"mtime":0,"ctime":0}` + "\n", "earlier entry"},
		{"layer beyond the chain", root + `{"path":"a","type":"fifo","mode":0,"uid":0,"gid":0,"mtime":0,"ctime":0,"layer":3}` + "\n", "layer 3"},
		{"mode", root + `{"path":"a","type":"fifo","mode":65535,"uid":0,"gid":0,"mtime":0,"ctime":0}` + "\n", "mode"},
		{"both path forms", root + `{"path":"a","pathBytes":"YQ==","type":"fifo","mode":0,"uid":0,"gid":0,"mtime":0,"ctime":0}` + "\n", "both"},
		{"not JSON", root + "{\n", "invalid file index"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewFileIndexReader(strings.NewReader(tc.data), 1)
			var err error
			for err == nil {
				_, err = r.Next()
			}
			if errors.Is(err, io.EOF) || !errors.Is(err, ErrInvalidFileIndex) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want an invalid index with %q", err, tc.want)
			}
		})
	}
}

func TestDeletionsRoundTrip(t *testing.T) {
	want := []Deletion{{Path: "a", Type: FileTypeDir}, {Path: "a/x\xff", Type: FileTypeFile}, {Path: "b", Type: FileTypeSymlink}}
	var buf bytes.Buffer
	for _, d := range want {
		line, err := EncodeDeletion(d)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(line)
	}
	r := NewDeletionReader(&buf)
	var got []Deletion
	for {
		d, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, d)
	}
	if !slices.Equal(got, want) {
		t.Errorf("read %q, want %q", got, want)
	}
	for _, bad := range []string{
		`{"path":".","type":"dir"}` + "\n",
		`{"path":"b","type":"file"}` + "\n" + `{"path":"a","type":"file"}` + "\n",
		`{"path":"../a","type":"file"}` + "\n",
		`{"path":"a","type":"device"}` + "\n",
	} {
		r := NewDeletionReader(strings.NewReader(bad))
		var err error
		for err == nil {
			_, err = r.Next()
		}
		if !errors.Is(err, ErrInvalidFileIndex) {
			t.Errorf("%q: got %v, want an invalid list", bad, err)
		}
	}
}

// FuzzFileIndex reads arbitrary bytes as a file index. Whatever it accepts
// is clean and in order, and encodes to the same entries again.
func FuzzFileIndex(f *testing.F) {
	f.Add([]byte(`{"path":".","type":"dir","mode":493,"uid":0,"gid":0,"mtime":0,"ctime":0}` + "\n" +
		`{"path":"a","type":"file","size":1,"mode":420,"uid":0,"gid":0,"mtime":0,"ctime":0,"sha256":"` + sum + `"}` + "\n" +
		`{"pathBytes":"/w==","type":"hardlink","link":"a","mode":0,"uid":0,"gid":0,"mtime":0,"ctime":0,"layer":1}` + "\n"))
	f.Add([]byte("{}\n"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, data []byte) {
		r := NewFileIndexReader(bytes.NewReader(data), 3)
		var last string
		for i := 0; ; i++ {
			e, err := r.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, ErrInvalidFileIndex) {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !ValidPath(e.Path) || (i > 0 && ComparePaths(last, e.Path) >= 0) {
				t.Fatalf("accepted %q after %q", e.Path, last)
			}
			last = e.Path
			line, err := EncodeFileEntry(e)
			if err != nil {
				t.Fatal(err)
			}
			again, err := DecodeFileEntry(bytes.TrimSuffix(line, []byte("\n")), 3)
			if err != nil || again != e {
				t.Fatalf("%+v does not survive encoding: %+v, %v", e, again, err)
			}
		}
	})
}

// FuzzDeletions reads arbitrary bytes as a deletion list.
func FuzzDeletions(f *testing.F) {
	f.Add([]byte(`{"path":"a","type":"dir"}` + "\n" + `{"path":"a/b","type":"file"}` + "\n"))
	f.Add([]byte(`{"pathBytes":"Li4=","type":"file"}` + "\n"))
	f.Add([]byte("\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		r := NewDeletionReader(bytes.NewReader(data))
		var last string
		for i := 0; ; i++ {
			d, err := r.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, ErrInvalidFileIndex) {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !ValidPath(d.Path) || d.Path == RootPath || (i > 0 && ComparePaths(last, d.Path) >= 0) {
				t.Fatalf("accepted %q after %q", d.Path, last)
			}
			last = d.Path
		}
	})
}
