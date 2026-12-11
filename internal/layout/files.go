package layout

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// Base names of the side streams of a volume artifact (format 2).
const (
	// FilesName is the file index: one JSON line per entry of the tree.
	FilesName = "files.jsonl.zst"
	// DeletionsName is the deletion list of an incremental copy: one JSON
	// line per path of the parent's tree that this tree no longer has.
	DeletionsName = "deletions.jsonl.zst"
)

// Types of the entries of a file index.
const (
	FileTypeDir      = "dir"
	FileTypeFile     = "file"
	FileTypeSymlink  = "symlink"
	FileTypeHardlink = "hardlink"
	FileTypeFifo     = "fifo"
)

// RootPath is the path of the volume's root directory in a file index.
const RootPath = "."

// MaxIndexLine bounds one line of a file index or a deletion list. A path
// and a link target have at most a few KiB each on any file system.
const MaxIndexLine = 1 << 20

// ErrInvalidFileIndex reports a file index or a deletion list that cannot
// be used: a line that is not an entry, a path that is not clean, entries
// out of order.
var ErrInvalidFileIndex = errors.New("invalid file index")

// FileEntry is one line of the file index of a volume artifact: what one
// entry of the tree was when the volume was read. The index of every copy,
// full or incremental, lists the whole tree, in the order the archive
// would hold it (ComparePaths).
type FileEntry struct {
	// Path in the volume, "." for the root, elements separated by "/".
	Path string
	// Type is one of the FileType constants. A hardlink is the second or a
	// later name of a file; Link names the first.
	Type string
	// Size of a regular file's contents.
	Size int64
	// Mode holds the permission bits with setuid, setgid and sticky (07777).
	Mode uint32
	UID  int64
	GID  int64
	// MTime and CTime are the modification and change times in
	// nanoseconds since the epoch.
	MTime int64
	CTime int64
	// Inode and Links are the inode number and link count. Inode is 0
	// for a regular file that changed so shortly before it was read that
	// its metadata cannot vouch for its contents: the next copy compares
	// its checksum.
	Inode uint64
	Links uint64
	// Link is the target of a symbolic link, or the first name of a hard
	// link.
	Link string
	// SHA256 of a regular file's contents, hex-encoded.
	SHA256 string
	// Xattrs is a digest of the extended attributes in the archive; empty
	// when there are none.
	Xattrs string
	// Layer is the depth in the chain of the copy whose archive holds the
	// entry: 0 for the full copy, n for the nth incremental one.
	Layer int
}

// wireEntry is the JSON form of a FileEntry. A path or link target that is
// not valid UTF-8 (a file name can be any bytes) cannot be a JSON string
// without losing bytes; it is stored base64-encoded in the *Bytes field.
type wireEntry struct {
	Path      string `json:"path,omitempty"`
	PathBytes []byte `json:"pathBytes,omitempty"`
	Type      string `json:"type"`
	Size      int64  `json:"size,omitempty"`
	Mode      uint32 `json:"mode"`
	UID       int64  `json:"uid"`
	GID       int64  `json:"gid"`
	MTime     int64  `json:"mtime"`
	CTime     int64  `json:"ctime"`
	Inode     uint64 `json:"inode,omitempty"`
	Links     uint64 `json:"nlink,omitempty"`
	Link      string `json:"link,omitempty"`
	LinkBytes []byte `json:"linkBytes,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Xattrs    string `json:"xattrs,omitempty"`
	Layer     int    `json:"layer,omitempty"`
}

// Deletion is one line of the deletion list of an incremental copy: a path
// of the parent's tree that is gone, or whose type changed, in this one.
type Deletion struct {
	Path string
	// Type the entry had in the parent's tree.
	Type string
}

type wireDeletion struct {
	Path      string `json:"path,omitempty"`
	PathBytes []byte `json:"pathBytes,omitempty"`
	Type      string `json:"type"`
}

// splitText returns s as a JSON string field, or as bytes when it is not
// valid UTF-8.
func splitText(s string) (string, []byte) {
	if utf8.ValidString(s) {
		return s, nil
	}
	return "", []byte(s)
}

// joinText is the inverse of splitText.
func joinText(s string, b []byte) (string, error) {
	switch {
	case b != nil && s != "":
		return "", errors.New("both the text and the bytes form are set")
	case b != nil:
		return string(b), nil
	}
	return s, nil
}

// EncodeFileEntry returns the line of e, with its newline.
func EncodeFileEntry(e FileEntry) ([]byte, error) {
	w := wireEntry{
		Type: e.Type, Size: e.Size, Mode: e.Mode, UID: e.UID, GID: e.GID,
		MTime: e.MTime, CTime: e.CTime, Inode: e.Inode, Links: e.Links,
		SHA256: e.SHA256, Xattrs: e.Xattrs, Layer: e.Layer,
	}
	w.Path, w.PathBytes = splitText(e.Path)
	w.Link, w.LinkBytes = splitText(e.Link)
	data, err := json.Marshal(w)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// EncodeDeletion returns the line of d, with its newline.
func EncodeDeletion(d Deletion) ([]byte, error) {
	w := wireDeletion{Type: d.Type}
	w.Path, w.PathBytes = splitText(d.Path)
	data, err := json.Marshal(w)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// ValidPath reports whether p is a path a file index can hold: "." or
// elements separated by single slashes, none of them empty, "." or "..".
func ValidPath(p string) bool {
	if p == RootPath {
		return true
	}
	if p == "" || strings.ContainsRune(p, 0) {
		return false
	}
	for elem := range strings.SplitSeq(p, "/") {
		if elem == "" || elem == "." || elem == ".." {
			return false
		}
	}
	return true
}

// ErrInvalidSelectedPath reports a path of a selective restore that does
// not name an entry below the root of a volume.
var ErrInvalidSelectedPath = errors.New("not a path below the root of the volume")

// MaxSelectedPath bounds a path of a selective restore (PATH_MAX of Linux).
const MaxSelectedPath = 4096

// CleanSelectedPath returns a path of a selective restore (or the target
// directory of one) as a file index writes it: "data/db" for "data/db",
// "/data/db" or "data/db/". The root itself, empty elements, "." and ".."
// are refused, and so is a NUL byte: the path is never cleaned into
// another one.
func CleanSelectedPath(p string) (string, error) {
	if len(p) > MaxSelectedPath {
		return "", fmt.Errorf("%w: longer than %d bytes", ErrInvalidSelectedPath, MaxSelectedPath)
	}
	clean := strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/")
	if clean == "" || clean == RootPath || !ValidPath(clean) {
		return "", fmt.Errorf("%w: %q", ErrInvalidSelectedPath, p)
	}
	return clean, nil
}

// Within reports whether the path p of a file index is the path sel or
// below it. sel is a clean path that is not the root.
func Within(p, sel string) bool {
	return p == sel || (len(p) > len(sel) && p[len(sel)] == '/' && p[:len(sel)] == sel)
}

// Above reports whether the path p of a file index is a directory on the
// way to the path sel: the root, or a proper prefix of sel.
func Above(p, sel string) bool {
	return p == RootPath || (len(sel) > len(p) && sel[len(p)] == '/' && sel[:len(p)] == p)
}

// ComparePaths orders two paths of a file index the way an archive holds
// them: a directory before what it holds, the names of one directory in
// byte order. That is not the byte order of the whole paths: "a/b" comes
// before "a.c", because "a" comes before "a.c". It returns -1, 0 or 1.
func ComparePaths(a, b string) int {
	if a == b {
		return 0
	}
	if a == RootPath {
		return -1
	}
	if b == RootPath {
		return 1
	}
	for {
		ea, ra, moreA := strings.Cut(a, "/")
		eb, rb, moreB := strings.Cut(b, "/")
		if c := strings.Compare(ea, eb); c != 0 {
			return c
		}
		switch {
		case !moreA && !moreB:
			return 0
		case !moreA:
			return -1 // a is a directory that holds b
		case !moreB:
			return 1
		}
		a, b = ra, rb
	}
}

// lineReader reads the JSON lines of a file index or a deletion list.
type lineReader struct {
	r    *bufio.Reader
	line int
	last string
}

func newLineReader(r io.Reader) lineReader {
	return lineReader{r: bufio.NewReaderSize(r, 64<<10)}
}

// next returns the next line without its newline; io.EOF at the end. A
// last line without a newline is refused: the writer ends every line, so
// such a stream was cut.
func (l *lineReader) next() ([]byte, error) {
	var line []byte
	for {
		chunk, err := l.r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > MaxIndexLine {
			return nil, fmt.Errorf("%w: line %d is longer than %d bytes", ErrInvalidFileIndex, l.line+1, MaxIndexLine)
		}
		switch {
		case err == nil:
			l.line++
			return line[:len(line)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(line) == 0:
			return nil, io.EOF
		case errors.Is(err, io.EOF):
			return nil, fmt.Errorf("%w: the last line has no end", ErrInvalidFileIndex)
		default:
			return nil, err
		}
	}
}

// ordered checks that path p comes after the previous one.
func (l *lineReader) ordered(p string) error {
	if l.line > 1 && ComparePaths(l.last, p) >= 0 {
		return fmt.Errorf("%w: line %d (%q) is not in order after %q", ErrInvalidFileIndex, l.line, p, l.last)
	}
	l.last = p
	return nil
}

// FileIndexReader reads a file index line by line and checks every entry.
type FileIndexReader struct {
	lines    lineReader
	maxLayer int
}

// NewFileIndexReader reads the file index in r, uncompressed, whose
// entries may name layers up to maxLayer.
func NewFileIndexReader(r io.Reader, maxLayer int) *FileIndexReader {
	return &FileIndexReader{lines: newLineReader(r), maxLayer: maxLayer}
}

// Next returns the next entry; io.EOF after the last one. Errors other
// than those of the underlying reader wrap ErrInvalidFileIndex.
func (f *FileIndexReader) Next() (FileEntry, error) {
	line, err := f.lines.next()
	if err != nil {
		return FileEntry{}, err
	}
	e, err := DecodeFileEntry(line, f.maxLayer)
	if err != nil {
		return FileEntry{}, fmt.Errorf("line %d: %w", f.lines.line, err)
	}
	if f.lines.line == 1 && (e.Path != RootPath || e.Type != FileTypeDir) {
		return FileEntry{}, fmt.Errorf("%w: the first entry is not the root directory", ErrInvalidFileIndex)
	}
	if err := f.lines.ordered(e.Path); err != nil {
		return FileEntry{}, err
	}
	return e, nil
}

// DecodeFileEntry parses and checks one line of a file index.
func DecodeFileEntry(line []byte, maxLayer int) (FileEntry, error) {
	var w wireEntry
	if err := json.Unmarshal(line, &w); err != nil {
		return FileEntry{}, fmt.Errorf("%w: %w", ErrInvalidFileIndex, err)
	}
	e := FileEntry{
		Type: w.Type, Size: w.Size, Mode: w.Mode, UID: w.UID, GID: w.GID,
		MTime: w.MTime, CTime: w.CTime, Inode: w.Inode, Links: w.Links,
		SHA256: w.SHA256, Xattrs: w.Xattrs, Layer: w.Layer,
	}
	var err error
	if e.Path, err = joinText(w.Path, w.PathBytes); err != nil {
		return FileEntry{}, fmt.Errorf("%w: path: %w", ErrInvalidFileIndex, err)
	}
	if e.Link, err = joinText(w.Link, w.LinkBytes); err != nil {
		return FileEntry{}, fmt.Errorf("%w: link: %w", ErrInvalidFileIndex, err)
	}
	switch {
	case !ValidPath(e.Path):
		return FileEntry{}, fmt.Errorf("%w: the path %q is not clean", ErrInvalidFileIndex, e.Path)
	case e.Mode > 0o7777:
		return FileEntry{}, fmt.Errorf("%w: %q has the mode %o", ErrInvalidFileIndex, e.Path, e.Mode)
	case e.Size < 0 || (e.Size > 0 && e.Type != FileTypeFile):
		return FileEntry{}, fmt.Errorf("%w: %q has the size %d", ErrInvalidFileIndex, e.Path, e.Size)
	case e.Layer < 0 || e.Layer > maxLayer:
		return FileEntry{}, fmt.Errorf("%w: %q is in layer %d of a chain of %d", ErrInvalidFileIndex, e.Path, e.Layer, maxLayer+1)
	case e.Path == RootPath && e.Type != FileTypeDir:
		return FileEntry{}, fmt.Errorf("%w: the root is a %s", ErrInvalidFileIndex, e.Type)
	}
	switch e.Type {
	case FileTypeFile:
		if !isHex(e.SHA256, 64) {
			return FileEntry{}, fmt.Errorf("%w: %q has no valid checksum", ErrInvalidFileIndex, e.Path)
		}
	case FileTypeHardlink:
		if !ValidPath(e.Link) || e.Link == RootPath || ComparePaths(e.Link, e.Path) >= 0 {
			return FileEntry{}, fmt.Errorf("%w: the hard link %q names %q, which is not an earlier entry", ErrInvalidFileIndex, e.Path, e.Link)
		}
	case FileTypeSymlink:
		if e.Link == "" {
			return FileEntry{}, fmt.Errorf("%w: the symbolic link %q has no target", ErrInvalidFileIndex, e.Path)
		}
	case FileTypeDir, FileTypeFifo:
	default:
		return FileEntry{}, fmt.Errorf("%w: %q has the unknown type %q", ErrInvalidFileIndex, e.Path, e.Type)
	}
	if e.Type != FileTypeFile && e.SHA256 != "" {
		return FileEntry{}, fmt.Errorf("%w: %q is not a regular file and has a checksum", ErrInvalidFileIndex, e.Path)
	}
	if e.Xattrs != "" && !isHex(e.Xattrs, 64) {
		return FileEntry{}, fmt.Errorf("%w: %q has an invalid attribute digest", ErrInvalidFileIndex, e.Path)
	}
	return e, nil
}

// DeletionReader reads a deletion list line by line and checks every line.
type DeletionReader struct {
	lines lineReader
}

// NewDeletionReader reads the deletion list in r, uncompressed.
func NewDeletionReader(r io.Reader) *DeletionReader {
	return &DeletionReader{lines: newLineReader(r)}
}

// Next returns the next deletion; io.EOF after the last one.
func (d *DeletionReader) Next() (Deletion, error) {
	line, err := d.lines.next()
	if err != nil {
		return Deletion{}, err
	}
	del, err := DecodeDeletion(line)
	if err != nil {
		return Deletion{}, fmt.Errorf("line %d: %w", d.lines.line, err)
	}
	if err := d.lines.ordered(del.Path); err != nil {
		return Deletion{}, err
	}
	return del, nil
}

// DecodeDeletion parses and checks one line of a deletion list.
func DecodeDeletion(line []byte) (Deletion, error) {
	var w wireDeletion
	if err := json.Unmarshal(line, &w); err != nil {
		return Deletion{}, fmt.Errorf("%w: %w", ErrInvalidFileIndex, err)
	}
	p, err := joinText(w.Path, w.PathBytes)
	if err != nil {
		return Deletion{}, fmt.Errorf("%w: path: %w", ErrInvalidFileIndex, err)
	}
	if !ValidPath(p) || p == RootPath {
		return Deletion{}, fmt.Errorf("%w: the deleted path %q is not clean", ErrInvalidFileIndex, p)
	}
	switch w.Type {
	case FileTypeDir, FileTypeFile, FileTypeSymlink, FileTypeHardlink, FileTypeFifo:
	default:
		return Deletion{}, fmt.Errorf("%w: %q has the unknown type %q", ErrInvalidFileIndex, p, w.Type)
	}
	return Deletion{Path: p, Type: w.Type}, nil
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
