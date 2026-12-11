// Package incremental reads chains of incremental volume copies: it finds
// and checks the copies a copy is based on, and writes the tree the newest
// one stands for as one tar archive, the way a full copy holds it. It is
// what restores and downloads of an incremental copy read with; the copies
// themselves are written by the volume agent (docs/design.md §3, §5.4).
package incremental

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// Layer is one copy of a volume in a chain: the full copy first, then the
// incremental copies, each based on the one before.
type Layer struct {
	// Backup is the name of the copy's backup.
	Backup string
	// Store reads the copy's artifact, in the directory Prefix.
	Store  store.Store
	Prefix string
}

// ErrBrokenChain reports an incremental copy whose parent copy is missing,
// damaged or not the one it was based on.
var ErrBrokenChain = errors.New("the chain of incremental copies is broken")

// Chain is a checked chain of copies of one volume.
type Chain struct {
	Layers      []Layer
	Descriptors []layout.Artifact
}

// Last returns the descriptor of the newest copy, the one the chain stands for.
func (c *Chain) Last() layout.Artifact { return c.Descriptors[len(c.Descriptors)-1] }

// ReadChain reads the descriptors of layers and checks that they form a
// chain: the first is a full copy, every other one is an incremental copy
// whose parent is the one before it, with the checksums it recorded, of
// the same claim, at the next depth.
func ReadChain(ctx context.Context, layers []Layer) (*Chain, error) {
	if len(layers) == 0 {
		return nil, errors.New("no copy to read")
	}
	if len(layers) > layout.MaxChain {
		return nil, fmt.Errorf("%w: it has more than %d copies", ErrBrokenChain, layout.MaxChain)
	}
	c := &Chain{Layers: layers}
	for i, l := range layers {
		desc, err := artifact.ReadDescriptor(ctx, l.Store, l.Prefix)
		if err != nil {
			if i == len(layers)-1 {
				return nil, err
			}
			return nil, fmt.Errorf("%w: the parent copy in backup %s cannot be read: %w", ErrBrokenChain, l.Backup, err)
		}
		if desc.Kind != layout.KindVolume || desc.Encoding != layout.EncodingTarZstd || desc.Volume == nil {
			return nil, fmt.Errorf("%s holds an artifact of kind %q (%s), not the archive of a volume", l.Prefix, desc.Kind, desc.Encoding)
		}
		c.Descriptors = append(c.Descriptors, desc)
	}
	for i, desc := range slices.Backward(c.Descriptors) {
		inc := desc.Volume.Incremental
		switch {
		case i == 0 && inc != nil:
			return nil, fmt.Errorf("%w: the copy in backup %s is incremental on backup %s, which was not given; restore needs the chain from the full copy",
				ErrBrokenChain, layers[i].Backup, inc.Parent)
		case i == 0:
			continue
		case inc == nil:
			return nil, fmt.Errorf("%w: the copy in backup %s is a full copy, not one based on backup %s", ErrBrokenChain, layers[i].Backup, layers[i-1].Backup)
		}
		parent, prev := layers[i-1], c.Descriptors[i-1]
		switch {
		case inc.Parent != parent.Backup:
			return nil, fmt.Errorf("%w: the copy in backup %s is based on backup %s, not on %s", ErrBrokenChain, layers[i].Backup, inc.Parent, parent.Backup)
		case prev.Volume.Files == nil || prev.SHA256 != inc.ParentSHA256 || prev.Volume.Files.SHA256 != inc.ParentFilesSHA256:
			return nil, fmt.Errorf("%w: the copy in backup %s is not the one the copy in backup %s is based on (its checksums differ): it was replaced",
				ErrBrokenChain, parent.Backup, layers[i].Backup)
		case prev.Volume.Namespace != desc.Volume.Namespace || prev.Volume.Claim != desc.Volume.Claim:
			return nil, fmt.Errorf("%w: the copy in backup %s is of another claim", ErrBrokenChain, parent.Backup)
		case prev.Volume.Depth() != inc.Depth-1 || inc.Depth != i:
			return nil, fmt.Errorf("%w: the copy in backup %s has the depth %d, its parent %d", ErrBrokenChain, layers[i].Backup, inc.Depth, prev.Volume.Depth())
		}
	}
	return c, nil
}

// WriteTar writes the tree the newest copy of the chain stands for to w as
// one tar archive, as a full copy's archive would hold it. Every entry is
// taken from the copy the file index names; the data and the index of
// every copy are read to their end, so that every checksum is verified.
// What w received before an error may be incomplete.
func (c *Chain) WriteTar(ctx context.Context, w io.Writer) error {
	return c.WriteTarSelected(ctx, w, nil)
}

// WriteTarSelected is WriteTar for the entries keep accepts, called with
// the path of each entry of the newest file index and whether it is a
// directory; nil keeps every entry. The contents of the entries left out
// are not written, but still read and verified with their archives. A
// full copy without a file index (written before kbo knew them) cannot be
// selected from: it is written whole, and the reader picks its entries.
func (c *Chain) WriteTarSelected(ctx context.Context, w io.Writer, keep func(path string, dir bool) bool) error {
	if len(c.Layers) == 1 && (keep == nil || c.Descriptors[0].Volume.Files == nil) {
		l := c.Layers[0]
		rc, err := artifact.OpenStream(ctx, l.Store, l.Prefix, streamOf(c.Descriptors[0]))
		if err != nil {
			return err
		}
		defer rc.Close()
		_, err = io.Copy(w, rc)
		return err
	}
	m := &merger{ctx: ctx, chain: c, keep: keep, readers: make([]*layerReader, len(c.Layers))}
	defer m.close()
	return m.run(w)
}

// streamOf returns the data stream of an artifact.
func streamOf(desc layout.Artifact) layout.Stream {
	return layout.Stream{Name: layout.VolumeName, Chunks: desc.Chunks, Bytes: desc.Bytes, SHA256: desc.SHA256}
}

// merger writes the tree of a chain.
type merger struct {
	ctx   context.Context
	chain *Chain
	// keep selects the entries written; nil keeps all of them.
	keep    func(path string, dir bool) bool
	readers []*layerReader
}

// layerReader reads the archive of one copy, entry by entry.
type layerReader struct {
	backup string
	rc     io.ReadCloser
	tr     *tar.Reader
	// hdr is the entry read last and not yet used; nil at the start.
	hdr  *tar.Header
	path string
	eof  bool
}

func (m *merger) close() {
	for _, r := range m.readers {
		if r != nil {
			r.rc.Close()
		}
	}
}

// reader returns the reader of the archive of layer i, opened on first use.
func (m *merger) reader(i int) (*layerReader, error) {
	if m.readers[i] == nil {
		l := m.chain.Layers[i]
		rc, err := artifact.OpenStream(m.ctx, l.Store, l.Prefix, streamOf(m.chain.Descriptors[i]))
		if err != nil {
			return nil, err
		}
		m.readers[i] = &layerReader{backup: l.Backup, rc: rc, tr: tar.NewReader(rc)}
	}
	return m.readers[i], nil
}

func (m *merger) run(w io.Writer) error {
	last := len(m.chain.Layers) - 1
	l, desc := m.chain.Layers[last], m.chain.Descriptors[last]
	rc, err := artifact.OpenStream(m.ctx, l.Store, l.Prefix, *desc.Volume.Files)
	if err != nil {
		return err
	}
	defer rc.Close()
	index := layout.NewFileIndexReader(rc, last)
	tw := tar.NewWriter(w)
	buf := make([]byte, 256<<10)
	for {
		if err := m.ctx.Err(); err != nil {
			return err
		}
		e, err := index.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the file index of backup %s: %w", l.Backup, err)
		}
		if m.keep != nil && !m.keep(e.Path, e.Type == layout.FileTypeDir) {
			continue // its archive skips it below, and is verified to its end
		}
		r, err := m.reader(e.Layer)
		if err != nil {
			return fmt.Errorf("read the copy in backup %s: %w", m.chain.Layers[e.Layer].Backup, err)
		}
		hdr, err := r.find(e)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("write the archive: %w", err)
		}
		if hdr.Typeflag == tar.TypeReg {
			h := sha256.New()
			if _, err := io.CopyBuffer(io.MultiWriter(tw, h), io.LimitReader(r.tr, hdr.Size), buf); err != nil {
				return fmt.Errorf("copy %q from backup %s: %w", e.Path, r.backup, err)
			}
			if hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
				return fmt.Errorf("%w: %q in backup %s does not match the checksum of the file index", artifact.ErrCorrupt, e.Path, r.backup)
			}
		}
		r.hdr = nil
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("write the archive: %w", err)
	}
	// Every copy is read to its end: its checksums are verified there, and
	// a copy the tree takes nothing from is verified too.
	for i := range m.readers {
		r, err := m.reader(i)
		if err != nil {
			return fmt.Errorf("read the copy in backup %s: %w", m.chain.Layers[i].Backup, err)
		}
		if _, err := io.Copy(io.Discard, r.rc); err != nil {
			return fmt.Errorf("read the copy in backup %s: %w", r.backup, err)
		}
	}
	return nil
}

// find advances to the entry of the archive for e and checks that it is
// what the index says. Entries before it were replaced by later copies.
func (r *layerReader) find(e layout.FileEntry) (*tar.Header, error) {
	for {
		if r.hdr == nil {
			if r.eof {
				return nil, fmt.Errorf("%w: the archive in backup %s lacks %q, which the file index places there", ErrBrokenChain, r.backup, e.Path)
			}
			hdr, err := r.tr.Next()
			if errors.Is(err, io.EOF) {
				r.eof = true
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("read the archive in backup %s: %w", r.backup, err)
			}
			if hdr.Typeflag == tar.TypeXGlobalHeader {
				continue
			}
			p := archivePath(hdr.Name)
			if !layout.ValidPath(p) {
				return nil, fmt.Errorf("%w: the archive in backup %s holds the entry %q", artifact.ErrCorrupt, r.backup, hdr.Name)
			}
			r.hdr, r.path = hdr, p
		}
		switch c := layout.ComparePaths(r.path, e.Path); {
		case c < 0:
			r.hdr = nil // replaced by a later copy, or gone
			continue
		case c > 0:
			return nil, fmt.Errorf("%w: the archive in backup %s lacks %q, which the file index places there", ErrBrokenChain, r.backup, e.Path)
		}
		if want := typeflagOf(e.Type); r.hdr.Typeflag != want || (want == tar.TypeReg && r.hdr.Size != e.Size) {
			return nil, fmt.Errorf("%w: %q in the archive in backup %s is not what the file index says", ErrBrokenChain, e.Path, r.backup)
		}
		return r.hdr, nil
	}
}

// archivePath returns the path of an archive entry as a file index writes
// it: "./" is the root, "a/" the directory a.
func archivePath(name string) string {
	name = strings.TrimSuffix(name, "/")
	if name == "." || name == "" {
		return layout.RootPath
	}
	return strings.TrimPrefix(name, "./")
}

// FindChain follows the parents of the copy of namespace/claim in backup
// through their descriptors in s and returns the chain, the full copy
// first. It is how a reader with the whole storage at hand finds a chain;
// ReadChain then checks it. A parent that cannot be read yields
// ErrBrokenChain with the chain as far as it was found.
func FindChain(ctx context.Context, s store.Store, backup, namespace, claim string) ([]Layer, error) {
	var layers []Layer
	var names []string
	for name := backup; name != ""; {
		if len(layers) >= layout.MaxChain || slices.Contains(names, name) {
			return nil, fmt.Errorf("%w: the parents of the copy in backup %s lead around in a circle", ErrBrokenChain, backup)
		}
		prefix := layout.VolumePrefix(name, namespace, claim)
		desc, err := artifact.ReadDescriptor(ctx, s, prefix)
		if err != nil {
			if name == backup {
				return nil, err
			}
			return nil, fmt.Errorf("%w: the copy of %s/%s in backup %s is incremental, and the copy in backup %s it depends on cannot be read (the chain, newest first: %s <- %s): %w",
				ErrBrokenChain, namespace, claim, backup, name, strings.Join(names, " <- "), name, err)
		}
		layers = append(layers, Layer{Backup: name, Store: s, Prefix: prefix})
		names = append(names, name)
		name = desc.Volume.Parent()
	}
	slices.Reverse(layers)
	return layers, nil
}

// typeflagOf returns the archive entry type of a file index type.
func typeflagOf(t string) byte {
	switch t {
	case layout.FileTypeDir:
		return tar.TypeDir
	case layout.FileTypeFile:
		return tar.TypeReg
	case layout.FileTypeSymlink:
		return tar.TypeSymlink
	case layout.FileTypeHardlink:
		return tar.TypeLink
	case layout.FileTypeFifo:
		return tar.TypeFifo
	}
	return 0
}
