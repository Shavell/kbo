package volume

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// Ways of recognizing an unchanged regular file (layout.IncrementalDetails).
const (
	// ChangeDetectionMetadata takes a file as unchanged when its size,
	// modification time, mode, owner and extended attributes are those of
	// the parent's entry and its change time and inode number are too. A
	// file whose change time or inode differs although the rest matches is
	// read and its checksum compared: the modification time alone is never
	// trusted.
	ChangeDetectionMetadata = "Metadata"
	// ChangeDetectionContent reads every file whose metadata matches and
	// compares its checksum.
	ChangeDetectionContent = "Content"
)

// errParent marks a failure to read the parent's file index. The copy is
// then made again as a full one.
var errParent = errors.New("the parent copy cannot be used")

// Parent names the copy an incremental copy is based on.
type Parent struct {
	// Backup is the name of the parent's backup.
	Backup string
	// Store reads the parent's artifact, in the directory Prefix.
	Store  store.Store
	Prefix string
}

// parentIndex reads the file index of the parent copy alongside the walk
// of the volume. Both are in the same order (layout.ComparePaths), so the
// two are merged like sorted lists: an entry of the parent that the walk
// passes without meeting is gone, and goes to the deletion list.
type parentIndex struct {
	desc   layout.Artifact
	depth  int // the parent's depth in its chain
	rc     io.ReadCloser
	reader *layout.FileIndexReader
	cur    *layout.FileEntry
	err    error
}

// openParent reads the descriptor of the parent copy and starts reading
// its file index.
func openParent(ctx context.Context, p *Parent, details *layout.VolumeDetails) (*parentIndex, error) {
	desc, err := artifact.ReadDescriptor(ctx, p.Store, p.Prefix)
	if err != nil {
		return nil, err
	}
	switch v := desc.Volume; {
	case desc.Kind != layout.KindVolume || v == nil:
		return nil, fmt.Errorf("%s does not hold a volume copy", p.Prefix)
	case v.Namespace != details.Namespace || v.Claim != details.Claim:
		return nil, fmt.Errorf("%s holds a copy of %s/%s, not of %s/%s", p.Prefix, v.Namespace, v.Claim, details.Namespace, details.Claim)
	case v.Files == nil:
		return nil, fmt.Errorf("%s has no file index: it was written by a version of kbo without incremental copies", p.Prefix)
	}
	rc, err := artifact.OpenStream(ctx, p.Store, p.Prefix, *desc.Volume.Files)
	if err != nil {
		return nil, err
	}
	depth := desc.Volume.Depth()
	pi := &parentIndex{desc: desc, depth: depth, rc: rc, reader: layout.NewFileIndexReader(rc, depth)}
	pi.advance()
	return pi, nil
}

// advance reads the next entry of the parent's index.
func (p *parentIndex) advance() {
	if p.err != nil {
		p.cur = nil
		return
	}
	e, err := p.reader.Next()
	switch {
	case errors.Is(err, io.EOF):
		p.cur = nil
	case err != nil:
		p.cur, p.err = nil, err
	default:
		p.cur = &e
	}
}

func (p *parentIndex) close() {
	if p != nil && p.rc != nil {
		p.rc.Close()
	}
}

// fileIndex writes the file index and the deletion list of a copy.
type fileIndex struct {
	files     io.Writer
	deletions io.Writer // nil for a full copy
	parent    *parentIndex
	// layer is the depth of the copy being written.
	layer int

	entries, deleted int64
}

// write adds the entry e of the tree to the index.
func (x *fileIndex) write(e layout.FileEntry) error {
	line, err := layout.EncodeFileEntry(e)
	if err != nil {
		return err
	}
	if _, err := x.files.Write(line); err != nil {
		return fmt.Errorf("write the file index: %w", err)
	}
	x.entries++
	return nil
}

// previous returns the parent's entry for the path p when it has the type
// typ, after recording what the parent has before p as deleted. An entry
// with another type is deleted as well: the path is a new entry.
func (x *fileIndex) previous(p, typ string) (*layout.FileEntry, error) {
	if x.parent == nil {
		return nil, nil
	}
	for x.parent.cur != nil && layout.ComparePaths(x.parent.cur.Path, p) < 0 {
		if err := x.delete(x.parent.cur); err != nil {
			return nil, err
		}
		x.parent.advance()
	}
	if x.parent.err != nil {
		return nil, fmt.Errorf("%w: read its file index: %w", errParent, x.parent.err)
	}
	cur := x.parent.cur
	if cur == nil || cur.Path != p {
		return nil, nil
	}
	x.parent.advance()
	if cur.Type != typ {
		return nil, x.delete(cur)
	}
	return cur, nil
}

// finish records what is left of the parent's index as deleted and reads
// the index to its end, which verifies its checksum.
func (x *fileIndex) finish() error {
	if x.parent == nil {
		return nil
	}
	for x.parent.cur != nil {
		if err := x.delete(x.parent.cur); err != nil {
			return err
		}
		x.parent.advance()
	}
	if x.parent.err != nil {
		return fmt.Errorf("%w: read its file index: %w", errParent, x.parent.err)
	}
	return nil
}

func (x *fileIndex) delete(e *layout.FileEntry) error {
	line, err := layout.EncodeDeletion(layout.Deletion{Path: e.Path, Type: e.Type})
	if err != nil {
		return err
	}
	if _, err := x.deletions.Write(line); err != nil {
		return fmt.Errorf("write the deletion list: %w", err)
	}
	x.deleted++
	return nil
}

// indexPath returns the path of the entry at rel ("" for the root) in a
// file index.
func indexPath(rel string) string {
	if rel == "" {
		return layout.RootPath
	}
	return rel
}

// indexEntry describes info, the entry at rel, as a line of the file index.
func indexEntry(info fs.FileInfo, rel, typ string) layout.FileEntry {
	st := stat(info)
	e := layout.FileEntry{
		Path:  indexPath(rel),
		Type:  typ,
		Mode:  uint32(st.Mode & 0o7777),
		UID:   int64(st.Uid),
		GID:   int64(st.Gid),
		MTime: info.ModTime().UnixNano(),
		CTime: st.Ctim.Nano(),
		Inode: uint64(st.Ino),
		Links: uint64(st.Nlink),
	}
	if typ == layout.FileTypeFile {
		e.Size = info.Size()
	}
	return e
}

// xattrDigest returns a digest of the extended attribute records of an
// entry; "" when it has none.
func xattrDigest(records map[string]string) string {
	if len(records) == 0 {
		return ""
	}
	h := sha256.New()
	for _, k := range slices.Sorted(maps.Keys(records)) {
		fmt.Fprintf(h, "%d:%s%d:%s", len(k), k, len(records[k]), records[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// sameAttributes reports whether two entries of one type have the same
// metadata, apart from times of change and inode numbers.
func sameAttributes(a, b *layout.FileEntry) bool {
	return a.Mode == b.Mode && a.UID == b.UID && a.GID == b.GID && a.MTime == b.MTime &&
		a.Xattrs == b.Xattrs && a.Size == b.Size && a.Link == b.Link
}
