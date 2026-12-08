package volume

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"syscall"
)

// inode identifies a file with several names.
type inode struct{ dev, ino uint64 }

// archiver writes the tree of a volume as a tar stream.
type archiver struct {
	ctx       context.Context
	tw        *tar.Writer
	warn      *warnings
	afterStat func(rel string)

	// rootDev is the device of the volume's root directory.
	rootDev uint64
	// xattrs says whether extended attributes can be read.
	xattrs bool
	// links maps the files with more than one name to the first path they
	// were archived under. Files with a single name, nearly all of a
	// volume, never enter the map.
	links map[inode]string
	buf   []byte

	entries   int64
	fileBytes int64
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
// destination or of the context; problems of the tree are warnings.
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
	if _, err := a.writeHeader(root, ""); err != nil {
		return err
	}
	if err := a.walk(src, ""); err != nil {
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
			link := header(info, rel, tar.TypeLink)
			link.Linkname = first
			_, err := a.writeHeader(link, rel)
			return err
		}
	}
	var stored bool
	switch {
	case mode.IsRegular():
		stored, err = a.regular(d, name, rel, info)
	case mode&fs.ModeSymlink != 0:
		stored, err = a.symlink(d, name, rel, info)
	case mode&fs.ModeNamedPipe != 0:
		fifo := header(info, rel, tar.TypeFifo)
		fifo.PAXRecords = a.readXattrs(d, name, rel)
		stored, err = a.writeHeader(fifo, rel)
	default:
		a.warn.add(rel, "has the unsupported type %q and is not in the archive", mode.Type())
	}
	// Only a path that is in the archive can be the target of later link
	// entries; after a failure the next name of the file is tried as a
	// file of its own.
	if stored && st.Nlink > 1 {
		a.links[key] = rel
	}
	return err
}

// directory archives the directory name of d and what it holds.
func (a *archiver) directory(d *dir, name, rel string, info fs.FileInfo) error {
	hdr := header(info, rel+"/", tar.TypeDir)
	hdr.PAXRecords = a.readXattrs(d, name, rel)
	// A directory on another device than the volume's root is the mount
	// point of another file system. The archive is of this volume only, so
	// the directory is stored and not entered. (No test covers this branch:
	// mounting a file system needs privileges the tests do not have.)
	if uint64(stat(info).Dev) != a.rootDev {
		a.warn.add(rel, "another file system is mounted here; what it holds is not in the archive")
		_, err := a.writeHeader(hdr, rel)
		return err
	}
	sub, err := d.child(name, info)
	if err != nil {
		a.leftOut(rel, err)
		return nil
	}
	defer sub.Close()
	if stored, err := a.writeHeader(hdr, rel); !stored {
		return err
	}
	return a.walk(sub, rel)
}

// symlink archives a symbolic link with its target as it is written in the
// link, wherever that points.
func (a *archiver) symlink(d *dir, name, rel string, info fs.FileInfo) (bool, error) {
	target, err := d.root.Readlink(name)
	if err != nil {
		a.leftOut(rel, err)
		return false, nil
	}
	hdr := header(info, rel, tar.TypeSymlink)
	hdr.Linkname = target
	hdr.PAXRecords = a.readXattrs(d, name, rel)
	return a.writeHeader(hdr, rel)
}

// regular archives a regular file. It reports whether the file is in the
// archive.
func (a *archiver) regular(d *dir, name, rel string, info fs.FileInfo) (bool, error) {
	// Should a FIFO have taken the file's place, opening it must not wait
	// for a writer; for a regular file the flag changes nothing.
	f, err := d.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		a.leftOut(rel, err)
		return false, nil
	}
	defer f.Close()
	// os.Root follows a symbolic link that took the file's place (inside
	// the directory only). Nothing is read unless the opened file is the
	// one that was examined.
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		a.leftOut(rel, errReplaced)
		return false, nil
	}
	hdr := header(info, rel, tar.TypeReg)
	hdr.Size = info.Size()
	hdr.PAXRecords = a.readXattrs(d, name, rel)
	return a.content(f, hdr, rel)
}

// content writes the header of a regular file and exactly the number of
// bytes the header promises, whatever happens to the file meanwhile: an
// archive is a stream, and the entry after this one starts where the
// promised size ends.
func (a *archiver) content(f *os.File, hdr *tar.Header, rel string) (bool, error) {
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
