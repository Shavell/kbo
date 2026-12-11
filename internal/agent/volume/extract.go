package volume

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/Shavell/kbo/internal/layout"
)

// restorer extracts an archive into a volume.
type restorer struct {
	ctx       context.Context
	warn      *warnings
	top       *dir
	overwrite bool
	// sel selects the entries of a restore of some paths; nil restores
	// every entry.
	sel *selection
	// xattrs says whether extended attributes can be set.
	xattrs bool

	// dest holds the directory the current entry goes into; sources the
	// directory of the last hard link's target.
	dest    chain
	sources chain
	// dirs are the directories of the archive, in its order, for the
	// attributes that can only be set after their contents.
	dirs []pendingDir

	buf   []byte
	zeros []byte

	entries int64
	bytes   int64
	// skipped counts the selected entries left as they were because the
	// target has them and overwrite is not set.
	skipped int64
}

// keepsExisting reports whether an entry the target has stays as it is:
// in a restore of some paths without overwrite. A restore of the whole
// volume without overwrite starts from an empty target.
func (r *restorer) keepsExisting() bool { return r.sel != nil && !r.overwrite }

// exists reports whether parent has an entry called name.
func exists(parent *dir, name string) (fs.FileInfo, bool, error) {
	info, err := parent.root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, false, nil
	case err != nil:
		return nil, false, reason(err)
	}
	return info, true, nil
}

func (r *restorer) close() {
	r.dest.reset()
	r.sources.reset()
}

// extract restores one entry of the archive, whose content, if it has any,
// is read from content.
func (r *restorer) extract(hdr *tar.Header, content io.Reader) error {
	if hdr.Typeflag == tar.TypeXGlobalHeader {
		return nil // defaults for the entries after it, not an entry
	}
	elems, err := splitName(hdr.Name)
	if err != nil {
		return err
	}
	if r.sel != nil {
		p := layout.RootPath
		if len(elems) > 0 {
			p = strings.Join(elems, "/")
		}
		switch r.sel.classify(p, hdr.Typeflag == tar.TypeDir) {
		case skipEntry:
			return nil // the reader skips its contents
		case aboveEntry:
			return r.above(elems, hdr)
		}
		r.sel.mark(p)
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		return r.directory(elems, hdr)
	case tar.TypeReg, tar.TypeSymlink, tar.TypeLink, tar.TypeFifo:
		return r.file(elems, hdr, content)
	default:
		r.warn.add(strings.Join(elems, "/"), "is an archive entry of the type %q, which is not restored", hdr.Typeflag)
		return nil
	}
}

// above handles a directory on the way to a selected entry: the target
// keeps a directory it has as it is, and gets one it lacks as the entry
// describes it. Something else in the way gives way only to overwrite.
func (r *restorer) above(elems []string, hdr *tar.Header) error {
	if len(elems) == 0 {
		return nil // the target itself
	}
	parent, err := r.dest.enter(elems[:len(elems)-1], true)
	if err != nil {
		return err
	}
	info, found, err := exists(parent, elems[len(elems)-1])
	if err != nil {
		return err
	}
	if found && info.IsDir() {
		return nil
	}
	return r.directory(elems, hdr)
}

// directory restores a directory entry: the directory is made unless it
// exists, and gets the owner, mode and attributes of the entry. In a
// restore of some paths without overwrite a directory the target has is
// left as it is.
func (r *restorer) directory(elems []string, hdr *tar.Header) error {
	parent, name := r.top, "."
	if len(elems) > 0 {
		var err error
		if parent, err = r.dest.enter(elems[:len(elems)-1], true); err != nil {
			return err
		}
		name = elems[len(elems)-1]
		if r.keepsExisting() {
			info, found, err := exists(parent, name)
			if err != nil {
				return err
			}
			if found && info.IsDir() {
				r.skipped++
				return nil
			}
		}
		if err := r.makeDir(parent, name); err != nil {
			return err
		}
	} else if r.keepsExisting() {
		r.skipped++ // the target directory, which exists
		return nil
	}
	rel := strings.Join(elems, "/")
	mode := uint32(hdr.Mode) & 0o7777
	// The process must be able to fill the directory, also when it runs
	// without privileges and the archive says the directory is read-only.
	// The owner keeps full access until the contents are in place.
	interim := mode | 0o700
	problems := r.apply(parent, name, hdr, interim, false)
	r.attributeWarning(rel, problems)
	r.dirs = append(r.dirs, pendingDir{
		path:    rel,
		mode:    mode,
		fixMode: interim != mode,
		mtime:   hdr.ModTime,
		warned:  len(problems) > 0,
	})
	r.entries++
	return nil
}

// makeDir makes the directory name in parent unless it exists. Something
// else with that name gives way only to a restore that may overwrite.
func (r *restorer) makeDir(parent *dir, name string) error {
	info, err := parent.root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return reason(err)
	case info.IsDir():
		return nil
	case !r.overwrite:
		return errors.New("something that is not a directory is in the way of this directory")
	default:
		if err := parent.root.Remove(name); err != nil {
			return fmt.Errorf("remove what is in the way of the directory: %w", reason(err))
		}
	}
	// Private until the owner and mode of the entry are set.
	if err := parent.root.Mkdir(name, 0o700); err != nil {
		return fmt.Errorf("create the directory: %w", reason(err))
	}
	return nil
}

// file restores an entry that is not a directory. The file is made under a
// temporary name, gets its attributes and is then renamed into place, so
// that a file it replaces is replaced in one step and never seen half
// written.
func (r *restorer) file(elems []string, hdr *tar.Header, content io.Reader) error {
	if len(elems) == 0 {
		return fmt.Errorf("%w: only a directory entry can stand for the volume's root", errRefused)
	}
	parent, err := r.dest.enter(elems[:len(elems)-1], true)
	if err != nil {
		return err
	}
	name := elems[len(elems)-1]
	if r.keepsExisting() {
		if _, found, err := exists(parent, name); err != nil || found {
			if found {
				r.skipped++
			}
			return err
		}
	}
	if hdr.Typeflag == tar.TypeLink && r.sel != nil {
		// The first name of a selected hard link is selected with it
		// when the copy has a file index (selection.prepare). An older
		// copy cannot tell in advance; linking to whatever the target
		// has under that name could give the link other contents.
		if target, err := splitName(hdr.Linkname); err == nil && len(target) > 0 &&
			r.sel.classify(strings.Join(target, "/"), false) != restoreEntry {
			r.warn.add(strings.Join(elems, "/"), "is a hard link to %q, which the restore does not select; select that path too", hdr.Linkname)
			return nil
		}
	}
	if err := r.clearDir(parent, name); err != nil {
		return err
	}

	temp := ".kbo-restore-" + rand.Text() + ".tmp"
	inPlace := false
	defer func() {
		if !inPlace {
			_ = parent.root.Remove(temp) // best effort: the temporary file may not exist
		}
	}()
	switch hdr.Typeflag {
	case tar.TypeReg:
		err = r.writeFile(parent, temp, content, hdr.Size)
	case tar.TypeSymlink:
		// The target is the text of the link and is stored as it is,
		// wherever it points: the restore never follows it.
		if err = parent.root.Symlink(hdr.Linkname, temp); err != nil {
			err = fmt.Errorf("create the symbolic link: %w", reason(err))
		}
	case tar.TypeFifo:
		if err = retry(func() error { return unix.Mkfifoat(parent.fd(), temp, 0o600) }); err != nil {
			err = fmt.Errorf("create the FIFO: %w", err)
		}
	case tar.TypeLink:
		err = r.link(parent, temp, hdr.Linkname)
	}
	if err != nil {
		return err
	}
	rel := strings.Join(elems, "/")
	if hdr.Typeflag != tar.TypeLink {
		// A hard link shares its attributes with the file it links to.
		r.attributeWarning(rel, r.apply(parent, temp, hdr, uint32(hdr.Mode)&0o7777, true))
	}
	if err := parent.root.Rename(temp, name); err != nil {
		return fmt.Errorf("move the entry into place: %w", reason(err))
	}
	// Renaming one name of a file onto another name of the same file does
	// nothing and leaves both. That happens when a restore repeats a hard
	// link that exists; the temporary name is then removed above.
	inPlace = hdr.Typeflag != tar.TypeLink
	r.entries++
	if hdr.Typeflag == tar.TypeReg {
		r.bytes += hdr.Size
	}
	return nil
}

// clearDir removes a directory that is in the way of a file, which only a
// restore that may overwrite does. Anything else with the name is replaced
// by the rename.
func (r *restorer) clearDir(parent *dir, name string) error {
	info, err := parent.root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return reason(err)
	case !info.IsDir():
		return nil
	case !r.overwrite:
		return errors.New("a directory is in the way of this entry")
	}
	// The directory may be one the chain of link targets holds open.
	r.sources.reset()
	if err := parent.root.RemoveAll(name); err != nil {
		return fmt.Errorf("remove the directory that is in the way: %w", reason(err))
	}
	return nil
}

// writeFile creates the regular file name in parent with size bytes read
// from content.
func (r *restorer) writeFile(parent *dir, name string, content io.Reader, size int64) error {
	// Private until the owner and mode of the entry are set.
	f, err := parent.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create the file: %w", reason(err))
	}
	if err := r.copyContent(f, content, size); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write the file: %w", reason(err))
	}
	return nil
}

// copyContent writes size bytes read from content to f. Blocks of zeros
// are not written but left as holes: a tar archive stores the holes of a
// sparse file as zeros, and writing them out could need more space than
// the volume has.
func (r *restorer) copyContent(f *os.File, content io.Reader, size int64) error {
	var offset int64
	hole := false // whether the file ends in zeros that were not written
	for offset < size {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		block := r.buf[:min(int64(len(r.buf)), size-offset)]
		if _, err := io.ReadFull(content, block); err != nil {
			return fmt.Errorf("read the archive: %w", err)
		}
		if hole = bytes.Equal(block, r.zeros[:len(block)]); !hole {
			if _, err := f.WriteAt(block, offset); err != nil {
				return fmt.Errorf("write the file: %w", reason(err))
			}
		}
		offset += int64(len(block))
	}
	if hole {
		if err := f.Truncate(size); err != nil {
			return fmt.Errorf("write the file: %w", reason(err))
		}
	}
	return nil
}

// link makes name in parent another name of the file that the archive
// calls target, which must be in the volume already.
func (r *restorer) link(parent *dir, name, target string) error {
	elems, err := splitName(target)
	if err != nil {
		return fmt.Errorf("hard link: %w", err)
	}
	if len(elems) == 0 {
		return fmt.Errorf("%w: a hard link to the volume's root", errRefused)
	}
	from, err := r.sources.enter(elems[:len(elems)-1], false)
	if err != nil {
		return fmt.Errorf("hard link to %q: %w", target, err)
	}
	// Without AT_SYMLINK_FOLLOW a target that is a symbolic link gets a
	// second name itself; the link is not followed.
	err = retry(func() error {
		return unix.Linkat(from.fd(), elems[len(elems)-1], parent.fd(), name, 0)
	})
	if err != nil {
		return fmt.Errorf("hard link to %q: %w", target, err)
	}
	return nil
}
