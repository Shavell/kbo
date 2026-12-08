package volume

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
)

// dir is an opened directory of a volume. Every entry is reached through
// the dir of its parent and one path element, so no path is ever resolved
// through a symbolic link, and the os.Root keeps each operation inside the
// directory even when the tree changes underneath.
type dir struct {
	root *os.Root
	// file is the same directory once more: for listing it, and for the
	// system calls os.Root does not offer, which take a directory
	// descriptor.
	file *os.File
}

// openDir opens the directory a volume is mounted at.
func openDir(path string) (*dir, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return newDir(root)
}

func newDir(root *os.Root) (*dir, error) {
	file, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	return &dir{root: root, file: file}, nil
}

// child opens the directory name, which Lstat described as want. os.Root
// follows a symbolic link (inside d only) that took the directory's place
// since then; comparing what was opened with want turns that into
// errReplaced before anything is read or written through it.
func (d *dir) child(name string, want fs.FileInfo) (*dir, error) {
	root, err := d.root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	c, err := newDir(root)
	if err != nil {
		return nil, err
	}
	got, err := c.file.Stat()
	if err == nil && !os.SameFile(want, got) {
		err = errReplaced
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (d *dir) Close() {
	d.file.Close()
	d.root.Close()
}

// fd returns the directory's descriptor for system calls that work relative
// to a directory. It is valid until Close.
func (d *dir) fd() int { return int(d.file.Fd()) }

// procPath names the entry name of d for the system calls that take only a
// path: the ones for extended attributes. The kernel resolves the path from
// the opened directory, exactly like a call relative to its descriptor; the
// "l" variants of those calls do not follow name itself.
func (d *dir) procPath(name string) string {
	return "/proc/self/fd/" + strconv.Itoa(d.fd()) + "/" + name
}

// procUsable reports whether procPath reaches d, which it does wherever the
// proc file system is mounted.
func (d *dir) procUsable() bool {
	direct, err := d.file.Stat()
	if err != nil {
		return false
	}
	viaProc, err := os.Stat(d.procPath("."))
	return err == nil && os.SameFile(direct, viaProc)
}

// level is one opened directory of a chain.
type level struct {
	name string
	dir  *dir
}

// chain keeps the directories from a volume's root down to one directory
// open. Consecutive entries of an archive mostly share their directory, so
// the walk from the root happens once per directory, not once per entry.
type chain struct {
	top    *dir
	levels []level
	// created says that enter made a directory that was missing.
	created bool
}

// enter returns the directory with the path elems below the root, walking
// one element at a time and refusing symbolic links on the way. With
// create, missing directories are made. Directories opened for an earlier
// path that are not on the way to this one are closed, so the chain never
// holds a directory that the caller is about to replace below elems.
func (c *chain) enter(elems []string, create bool) (*dir, error) {
	keep := 0
	for keep < len(c.levels) && keep < len(elems) && c.levels[keep].name == elems[keep] {
		keep++
	}
	c.truncate(keep)
	cur := c.top
	if keep > 0 {
		cur = c.levels[keep-1].dir
	}
	for _, name := range elems[keep:] {
		next, err := c.step(cur, name, create)
		if err != nil {
			return nil, err
		}
		c.levels = append(c.levels, level{name: name, dir: next})
		cur = next
	}
	return cur, nil
}

func (c *chain) step(parent *dir, name string, create bool) (*dir, error) {
	info, err := parent.root.Lstat(name)
	if create && errors.Is(err, fs.ErrNotExist) {
		// The archive has no entry for this directory, or has it later;
		// the entry sets the attributes when it comes.
		if err := parent.root.Mkdir(name, 0o755); err != nil {
			return nil, fmt.Errorf("create the directory %q: %w", name, reason(err))
		}
		c.created = true
		info, err = parent.root.Lstat(name)
	}
	switch {
	case err != nil:
		return nil, fmt.Errorf("directory %q: %w", name, reason(err))
	case info.Mode()&fs.ModeSymlink != 0:
		return nil, fmt.Errorf("%w: %q is a symbolic link, and nothing is reached through a link", errRefused, name)
	case !info.IsDir():
		return nil, fmt.Errorf("%q is in the way: it is not a directory", name)
	}
	next, err := parent.child(name, info)
	if err != nil {
		return nil, fmt.Errorf("directory %q: %w", name, reason(err))
	}
	return next, nil
}

// truncate closes the directories below the first n levels.
func (c *chain) truncate(n int) {
	for _, l := range c.levels[n:] {
		l.dir.Close()
	}
	c.levels = c.levels[:n]
}

// reset closes every directory of the chain but the root, which belongs to
// the caller.
func (c *chain) reset() { c.truncate(0) }
