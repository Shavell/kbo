package volume

import (
	"archive/tar"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// pendingDir is a directory of the archive whose modification time, and
// sometimes mode, is set when the restore is over: every file created in
// the directory changes its time, and a read-only mode would keep a process
// without privileges from creating them.
type pendingDir struct {
	path    string
	mode    uint32
	fixMode bool
	mtime   time.Time
	// warned says that the entry has its warning already.
	warned bool
}

// apply gives the entry name of d what hdr says about it, in the order the
// system asks for: the owner first, because changing it clears the setuid
// and setgid bits and the file capabilities; then the mode; then the
// extended attributes, which include those capabilities and access control
// lists; with times, the modification time last. It returns what could not
// be set. That is never an error of the restore: a process without
// privileges may set little of this, and the file contents are in place.
func (r *restorer) apply(d *dir, name string, hdr *tar.Header, mode uint32, times bool) []string {
	var problems []string
	if err := chown(d, name, hdr.Uid, hdr.Gid); err != nil {
		problems = append(problems, fmt.Sprintf("the owner %d:%d (%v)", hdr.Uid, hdr.Gid, err))
	}
	// A symbolic link has no mode of its own.
	if hdr.Typeflag != tar.TypeSymlink {
		if err := chmod(d, name, mode); err != nil {
			problems = append(problems, fmt.Sprintf("the mode %04o (%v)", mode, err))
		}
	}
	problems = append(problems, r.setXattrs(d, name, hdr.PAXRecords)...)
	if times {
		if err := setMtime(d, name, hdr.ModTime); err != nil {
			problems = append(problems, fmt.Sprintf("the modification time (%v)", err))
		}
	}
	return problems
}

// attributeWarning records the attributes of the entry at rel that could
// not be set, as one warning for the entry.
func (r *restorer) attributeWarning(rel string, problems []string) {
	if len(problems) > 0 {
		r.warn.add(rel, "%s", describe(problems))
	}
}

// describe makes the text of a warning from what could not be set. An
// archive can carry any number of attributes for one entry; the text names
// the first few.
func describe(problems []string) string {
	const shown = 3
	text := "could not set " + strings.Join(problems[:min(len(problems), shown)], ", ")
	if more := len(problems) - shown; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

// chown sets the owner of the entry name of d, without following a link.
func chown(d *dir, name string, uid, gid int) error {
	// The system call reads -1 as "leave unchanged" and has 32 bits for an
	// ID; an archive can say anything.
	const maxID = math.MaxUint32 - 1
	if uid < 0 || gid < 0 || int64(uid) > maxID || int64(gid) > maxID {
		return errors.New("not a valid user or group ID")
	}
	return reason(d.root.Lchown(name, uid, gid))
}

// chmod sets the permission, setuid, setgid and sticky bits of the entry
// name of d, which is not a symbolic link.
func chmod(d *dir, name string, mode uint32) error {
	bits := fs.FileMode(mode & 0o777)
	if mode&unix.S_ISUID != 0 {
		bits |= fs.ModeSetuid
	}
	if mode&unix.S_ISGID != 0 {
		bits |= fs.ModeSetgid
	}
	if mode&unix.S_ISVTX != 0 {
		bits |= fs.ModeSticky
	}
	if err := d.root.Chmod(name, bits); err != nil {
		return reason(err)
	}
	if mode&(unix.S_ISUID|unix.S_ISGID) == 0 {
		return nil
	}
	// The system drops the setgid bit without an error when the process is
	// not a member of the file's group and has no privilege to set it.
	info, err := d.root.Lstat(name)
	if err != nil {
		return reason(err)
	}
	if got := stat(info).Mode & 0o7777; got != mode {
		return fmt.Errorf("the system made it %04o", got)
	}
	return nil
}

// setXattrs sets the extended attributes among the PAX records of an
// archive entry on the entry name of d and returns those it could not set.
func (r *restorer) setXattrs(d *dir, name string, records map[string]string) []string {
	var problems []string
	for _, key := range slices.Sorted(maps.Keys(records)) {
		attr, ok := strings.CutPrefix(key, xattrRecord)
		if !ok || attr == selinuxAttr {
			continue
		}
		if !r.xattrs {
			return append(problems, "its extended attributes (the proc file system is not available)")
		}
		err := retry(func() error {
			return unix.Lsetxattr(d.procPath(name), attr, []byte(records[key]), 0)
		})
		if err != nil {
			problems = append(problems, fmt.Sprintf("the extended attribute %q (%v)", attr, err))
		}
	}
	return problems
}

// setMtime sets the modification time of the entry name of d, of a
// symbolic link itself and not of its target. The access time stays.
func setMtime(d *dir, name string, t time.Time) error {
	mtime, err := unix.TimeToTimespec(t)
	if err != nil {
		return err
	}
	times := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, mtime}
	return retry(func() error {
		return unix.UtimesNanoAt(d.fd(), name, times, unix.AT_SYMLINK_NOFOLLOW)
	})
}

// finishDirs gives the directories of the archive their modification time
// and, where it was held back, their mode. It goes through them in reverse
// order, so that a directory comes after everything below it.
func (r *restorer) finishDirs() {
	for _, p := range slices.Backward(r.dirs) {
		if r.ctx.Err() != nil {
			return
		}
		parent, name := r.top, "."
		if p.path != "" {
			elems := strings.Split(p.path, "/")
			var err error
			if parent, err = r.dest.enter(elems[:len(elems)-1], false); err != nil {
				continue // a later entry of the archive took its place
			}
			name = elems[len(elems)-1]
			if info, err := parent.root.Lstat(name); err != nil || !info.IsDir() {
				continue
			}
		}
		var problems []string
		if p.fixMode {
			if err := chmod(parent, name, p.mode); err != nil {
				problems = append(problems, fmt.Sprintf("the mode %04o (%v)", p.mode, err))
			}
		}
		if err := setMtime(parent, name, p.mtime); err != nil {
			problems = append(problems, fmt.Sprintf("the modification time (%v)", err))
		}
		switch {
		case len(problems) == 0:
		case p.warned:
			r.warn.again(p.path, describe(problems))
		default:
			r.attributeWarning(p.path, problems)
		}
	}
}
