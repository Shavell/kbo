package volume

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"slices"
	"syscall"
	"time"

	"github.com/Shavell/kbo/internal/layout"
)

// inode identifies a file with several names.
type inode struct{ dev, ino uint64 }

// archiver writes the tree of a volume as a tar stream, and its file index.
// With the parent's index it writes an incremental copy: an entry that did
// not change since the parent is only in the index.
type archiver struct {
	ctx       context.Context
	tw        *tar.Writer
	warn      *warnings
	afterStat func(rel string)
	// now is the clock that tells recently changed files; nil is the
	// system's.
	now func() time.Time
	// contentsAt is when a snapshot captured the tree; zero for a live
	// volume.
	contentsAt time.Time
	index      *fileIndex
	// content says that every file whose metadata matches its parent's
	// entry is read and its checksum compared (ChangeDetectionContent).
	hashAll bool

	// rootDev is the device of the volume's root directory.
	rootDev uint64
	// xattrs says whether extended attributes can be read.
	xattrs bool
	// links maps the files with more than one name to the first path they
	// were recorded under. Files with a single name, nearly all of a
	// volume, never enter the map.
	links map[inode]string
	// emitted says, for the files in links, whether their first name is in
	// this archive. Their other names must be too: a restore replaces the
	// first name with a new file.
	emitted map[inode]bool
	buf     []byte
	// sum hashes the contents of the regular file being archived.
	sum hash.Hash

	entries   int64
	fileBytes int64
	// unchangedEntries and unchangedBytes count what an incremental copy
	// leaves to its parents.
	unchangedEntries int64
	unchangedBytes   int64
}

// racyWindow is how long before it is examined a file's change makes its
// metadata unfit to vouch for its contents (see regular). It exceeds the
// coarsest change times of the file systems volumes use (one second), with
// room for the read itself.
const racyWindow = 3 * time.Second

func (a *archiver) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// stat returns the system's description of a file. Package os fills it in
// for every FileInfo it returns on Unix.
func stat(info fs.FileInfo) *syscall.Stat_t {
	return info.Sys().(*syscall.Stat_t)
}

// header describes info as an archive entry called name. Owners are
// numeric only: names of users mean nothing on the node that restores.
func header(info fs.FileInfo, name string, typeflag byte) *tar.Header {
	st := stat(info)
	return &tar.Header{
		// PAX is what keeps nanoseconds, long names, large owner IDs and
		// the records with the extended attributes.
		Format:   tar.FormatPAX,
		Typeflag: typeflag,
		Name:     name,
		Mode:     int64(st.Mode & 0o7777),
		Uid:      int(st.Uid),
		Gid:      int(st.Gid),
		ModTime:  info.ModTime(),
	}
}

// archive writes the whole tree below src. An error is one of the
// destination, of the parent's index or of the context; problems of the
// tree are warnings.
func (a *archiver) archive(src *dir) error {
	info, err := src.file.Stat()
	if err != nil {
		return fmt.Errorf("examine the volume: %w", err)
	}
	a.rootDev = uint64(stat(info).Dev)
	if a.xattrs = src.procUsable(); !a.xattrs {
		a.warn.add("", "extended attributes are not in the archive: the proc file system is not available")
	}
	// The root is an entry of its own so that a restore can give the mount
	// point the owner, mode, time and attributes the volume had.
	root := header(info, "./", tar.TypeDir)
	root.PAXRecords = a.readXattrs(src, ".", "")
	if _, _, err := a.plain(root, info, "", layout.FileTypeDir); err != nil {
		return err
	}
	if err := a.walk(src, ""); err != nil {
		return err
	}
	if err := a.index.finish(); err != nil {
		return err
	}
	if err := a.tw.Close(); err != nil {
		return fmt.Errorf("write the archive: %w", err)
	}
	return nil
}

// walk archives the entries of the directory d, whose path in the volume is
// rel, in the order of their names: the same tree always yields the same
// archive.
func (a *archiver) walk(d *dir, rel string) error {
	names, err := d.file.Readdirnames(-1)
	if err != nil {
		a.warn.add(rel, "cannot be listed completely; entries are missing from the archive: %v", reason(err))
	}
	slices.Sort(names)
	for _, name := range names {
		child := name
		if rel != "" {
			child = rel + "/" + name
		}
		if err := a.entry(d, name, child, rel == ""); err != nil {
			return err
		}
	}
	return nil
}

// entry archives the entry name of d, whose path in the volume is rel.
func (a *archiver) entry(d *dir, name, rel string, top bool) error {
	if err := a.ctx.Err(); err != nil {
		return err
	}
	info, err := d.root.Lstat(name)
	if err != nil {
		a.leftOut(rel, err)
		return nil
	}
	if a.afterStat != nil {
		a.afterStat(rel)
	}
	mode := info.Mode()
	switch {
	case mode.IsDir():
		if top && name == lostAndFound {
			return nil
		}
		return a.directory(d, name, rel, info)
	case mode&fs.ModeSocket != 0:
		// A socket is the endpoint of a running process. The process makes
		// a new one when it starts; an archived one would be a dead name.
		return nil
	case mode&fs.ModeDevice != 0:
		a.warn.add(rel, "is a device node and is not in the archive")
		return nil
	}

	st := stat(info)
	key := inode{dev: uint64(st.Dev), ino: uint64(st.Ino)}
	if st.Nlink > 1 {
		if first, ok := a.links[key]; ok {
			return a.hardlink(info, rel, first, key)
		}
	}
	var stored, emitted bool
	switch {
	case mode.IsRegular():
		stored, emitted, err = a.regular(d, name, rel, info)
	case mode&fs.ModeSymlink != 0:
		stored, emitted, err = a.symlink(d, name, rel, info)
	case mode&fs.ModeNamedPipe != 0:
		fifo := header(info, rel, tar.TypeFifo)
		fifo.PAXRecords = a.readXattrs(d, name, rel)
		stored, emitted, err = a.plain(fifo, info, rel, layout.FileTypeFifo)
	default:
		a.warn.add(rel, "has the unsupported type %q and is not in the archive", mode.Type())
	}
	// Only a path that is in the tree the copy stands for can be the
	// target of later link entries; after a failure the next name of the
	// file is tried as a file of its own.
	if stored && st.Nlink > 1 {
		a.links[key] = rel
		a.emitted[key] = emitted
	}
	return err
}

// hardlink records rel, a further name of the file whose first name is
// first. An incremental copy archives the link again when it is new, names
// another file than before, or its file is archived again.
func (a *archiver) hardlink(info fs.FileInfo, rel, first string, key inode) error {
	e := indexEntry(info, rel, layout.FileTypeHardlink)
	e.Link = first
	prev, err := a.index.previous(e.Path, e.Type)
	if err != nil {
		return err
	}
	if prev != nil && prev.Link == first && !a.emitted[key] {
		return a.unchanged(e, prev)
	}
	link := header(info, rel, tar.TypeLink)
	link.Linkname = first
	if stored, err := a.writeHeader(link, rel); !stored {
		return err
	}
	return a.stored(e)
}

// unchanged records an entry that the parent chain holds already.
func (a *archiver) unchanged(e layout.FileEntry, prev *layout.FileEntry) error {
	e.Layer = prev.Layer
	if e.Type == layout.FileTypeFile {
		e.SHA256 = prev.SHA256
		a.unchangedBytes += e.Size
	}
	a.unchangedEntries++
	return a.index.write(e)
}

// stored records an entry that is in this archive.
func (a *archiver) stored(e layout.FileEntry) error {
	e.Layer = a.index.layer
	return a.index.write(e)
}

// plain archives an entry whose header says everything about it (a
// directory, a FIFO, a symbolic link), unless the parent chain has it
// already. It reports whether the entry is in the tree the copy stands for
// and whether it is in this archive.
func (a *archiver) plain(hdr *tar.Header, info fs.FileInfo, rel, typ string) (stored, emitted bool, err error) {
	e := indexEntry(info, rel, typ)
	e.Link = hdr.Linkname
	e.Xattrs = xattrDigest(hdr.PAXRecords)
	prev, err := a.index.previous(e.Path, e.Type)
	if err != nil {
		return false, false, err
	}
	if prev != nil && sameAttributes(&e, prev) {
		return true, false, a.unchanged(e, prev)
	}
	if ok, err := a.writeHeader(hdr, rel); !ok {
		return false, false, err
	}
	return true, true, a.stored(e)
}

// directory archives the directory name of d and what it holds. An
// incremental copy archives a directory whose attributes changed; what it
// holds is compared entry by entry.
func (a *archiver) directory(d *dir, name, rel string, info fs.FileInfo) error {
	hdr := header(info, rel+"/", tar.TypeDir)
	hdr.PAXRecords = a.readXattrs(d, name, rel)
	// A directory on another device than the volume's root is the mount
	// point of another file system. The archive is of this volume only, so
	// the directory is stored and not entered. (No test covers this branch:
	// mounting a file system needs privileges the tests do not have.)
	if uint64(stat(info).Dev) != a.rootDev {
		a.warn.add(rel, "another file system is mounted here; what it holds is not in the archive")
		_, _, err := a.plain(hdr, info, rel, layout.FileTypeDir)
		return err
	}
	sub, err := d.child(name, info)
	if err != nil {
		a.leftOut(rel, err)
		return nil
	}
	defer sub.Close()
	if stored, _, err := a.plain(hdr, info, rel, layout.FileTypeDir); !stored {
		return err
	}
	return a.walk(sub, rel)
}

// symlink archives a symbolic link with its target as it is written in the
// link, wherever that points.
func (a *archiver) symlink(d *dir, name, rel string, info fs.FileInfo) (stored, emitted bool, err error) {
	target, err := d.root.Readlink(name)
	if err != nil {
		a.leftOut(rel, err)
		return false, false, nil
	}
	hdr := header(info, rel, tar.TypeSymlink)
	hdr.Linkname = target
	hdr.PAXRecords = a.readXattrs(d, name, rel)
	return a.plain(hdr, info, rel, layout.FileTypeSymlink)
}

// open opens the regular file name of d for reading and checks that it is
// the file that was examined.
func (a *archiver) open(d *dir, name, rel string, info fs.FileInfo) *os.File {
	// Should a FIFO have taken the file's place, opening it must not wait
	// for a writer; for a regular file the flag changes nothing.
	f, err := d.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		a.leftOut(rel, err)
		return nil
	}
	// os.Root follows a symbolic link that took the file's place (inside
	// the directory only). Nothing is read unless the opened file is the
	// one that was examined.
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		f.Close()
		a.leftOut(rel, errReplaced)
		return nil
	}
	return f
}

// regular archives a regular file, unless the parent chain has it. It
// reports whether the file is in the tree the copy stands for and whether
// it is in this archive.
func (a *archiver) regular(d *dir, name, rel string, info fs.FileInfo) (stored, emitted bool, err error) {
	// The contents are those of the moment the file is examined, or of an
	// earlier one: when its snapshot was taken.
	examined := a.clock()
	if !a.contentsAt.IsZero() && a.contentsAt.Before(examined) {
		examined = a.contentsAt
	}
	f := a.open(d, name, rel, info)
	if f == nil {
		return false, false, nil
	}
	defer f.Close()
	records := a.readXattrs(d, name, rel)
	e := indexEntry(info, rel, layout.FileTypeFile)
	e.Xattrs = xattrDigest(records)
	// A file that changed less than racyWindow before it was examined may
	// change again within the same tick of the file system's clock, after
	// it is read, and keep its change time. Its metadata then cannot vouch
	// for its contents: the entry gets no inode number, so that the next
	// copy reads the file and compares its checksum.
	if e.CTime > examined.Add(-racyWindow).UnixNano() {
		e.Inode = 0
	}
	prev, err := a.index.previous(e.Path, e.Type)
	if err != nil {
		return false, false, err
	}
	if prev != nil && a.unchangedFile(f, &e, prev) {
		return true, false, a.unchanged(e, prev)
	}
	hdr := header(info, rel, tar.TypeReg)
	hdr.Size = info.Size()
	hdr.PAXRecords = records
	if ok, err := a.content(f, hdr, rel); !ok {
		return false, false, err
	}
	e.SHA256 = hex.EncodeToString(a.sum.Sum(nil))
	return true, true, a.stored(e)
}

// unchangedFile decides whether the regular file e, open as f, holds what
// its parent entry prev says. Metadata that differs is a change. When it
// matches, a file whose change time or inode differs is read and compared
// by checksum, because the modification time can be set to anything; with
// ChangeDetectionContent every such file is. f is left at its start.
func (a *archiver) unchangedFile(f *os.File, e, prev *layout.FileEntry) bool {
	if !sameAttributes(e, prev) {
		return false
	}
	if !a.hashAll && prev.Inode != 0 && e.CTime == prev.CTime && e.Inode == prev.Inode {
		return true
	}
	// Reading for the comparison is quiet: a file that cannot be read is
	// archived, and that attempt reports the problem.
	h := sha256.New()
	n, err := io.CopyBuffer(h, &contextReader{ctx: a.ctx, r: f}, a.buf)
	same := err == nil && n == e.Size && hex.EncodeToString(h.Sum(nil)) == prev.SHA256
	if !same {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			a.warn.again(e.Path, "cannot be read again after its comparison")
		}
	}
	return same
}

// contextReader stops a long read when its context ends.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// content writes the header of a regular file and exactly the number of
// bytes the header promises, whatever happens to the file meanwhile: an
// archive is a stream, and the entry after this one starts where the
// promised size ends. a.sum holds the checksum of what was written.
func (a *archiver) content(f *os.File, hdr *tar.Header, rel string) (bool, error) {
	a.sum.Reset()
	// The first read comes before the header: a file that cannot be read
	// at all is left out instead of being archived as zeros.
	n, readErr := a.read(f, hdr.Size)
	if n == 0 && readErr != nil && !errors.Is(readErr, io.EOF) {
		a.leftOut(rel, readErr)
		return false, nil
	}
	if stored, err := a.writeHeader(hdr, rel); !stored {
		return false, err
	}
	remaining := hdr.Size
	for {
		if _, err := a.tw.Write(a.buf[:n]); err != nil {
			return false, fmt.Errorf("write the archive: %w", err)
		}
		a.sum.Write(a.buf[:n])
		remaining -= int64(n)
		if remaining == 0 || readErr != nil {
			break
		}
		if err := a.ctx.Err(); err != nil {
			return false, err
		}
		n, readErr = a.read(f, remaining)
	}
	a.fileBytes += hdr.Size

	switch {
	case remaining > 0:
		if err := a.pad(remaining); err != nil {
			return false, err
		}
		if errors.Is(readErr, io.EOF) {
			a.warn.add(rel, "shrank by %d bytes while it was read; the archive holds zeros in their place", remaining)
		} else {
			a.warn.add(rel, "could not be read after %d bytes; the archive holds zeros for the remaining %d: %v",
				hdr.Size-remaining, remaining, reason(readErr))
		}
	default:
		if now, err := f.Stat(); err == nil && now.Size() > hdr.Size {
			a.warn.add(rel, "grew while it was read; the archive holds its first %d bytes", hdr.Size)
		}
	}
	return true, nil
}

// read reads up to limit bytes of f into the buffer.
func (a *archiver) read(f *os.File, limit int64) (int, error) {
	if limit == 0 {
		return 0, nil
	}
	return f.Read(a.buf[:min(int64(len(a.buf)), limit)])
}

// pad writes n zero bytes as file content.
func (a *archiver) pad(n int64) error {
	clear(a.buf)
	for n > 0 {
		m, err := a.tw.Write(a.buf[:min(int64(len(a.buf)), n)])
		if err != nil {
			return fmt.Errorf("write the archive: %w", err)
		}
		a.sum.Write(a.buf[:m])
		n -= int64(m)
	}
	return nil
}

// writeHeader adds an entry to the archive and reports whether it did. An
// entry the format cannot express is refused by the tar writer before it
// writes anything: that is a warning, and the archive goes on without the
// entry. Any other error is one of the destination and ends the archive.
func (a *archiver) writeHeader(hdr *tar.Header, rel string) (bool, error) {
	err := a.tw.WriteHeader(hdr)
	switch {
	case err == nil:
		a.entries++
		return true, nil
	case errors.Is(err, tar.ErrHeader), errors.Is(err, tar.ErrFieldTooLong):
		a.warn.add(rel, "cannot be stored in a tar archive and is left out: %v", err)
		return false, nil
	default:
		return false, fmt.Errorf("write the archive: %w", err)
	}
}

// leftOut records that the entry at rel is not in the archive because of err.
func (a *archiver) leftOut(rel string, err error) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		a.warn.add(rel, "disappeared before it was read and is not in the archive")
	case errors.Is(err, errReplaced):
		a.warn.add(rel, "was replaced by another file before it was read and is not in the archive")
	default:
		a.warn.add(rel, "cannot be read and is not in the archive: %v", reason(err))
	}
}
