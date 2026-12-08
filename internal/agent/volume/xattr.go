package volume

import (
	"errors"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	// xattrRecord prefixes the PAX records that carry extended attributes,
	// a convention the common tar implementations share.
	xattrRecord = "SCHILY.xattr."

	// selinuxAttr is the label the node's policy gives a file. It is not
	// archived and not restored: the files of a restored volume get the
	// label of the pod that mounts them.
	selinuxAttr = "security.selinux"

	// maxXattrBytes bounds the attributes archived for one entry. The
	// records of an entry travel in one extended header, which tar readers
	// limit to about a megabyte.
	maxXattrBytes = 512 << 10
)

// readXattrs returns the extended attributes of the entry name in d as PAX
// records. Attributes that cannot be read or stored are warnings for the
// entry at rel; the entry is archived without them.
func (a *archiver) readXattrs(d *dir, name, rel string) map[string]string {
	if !a.xattrs {
		return nil
	}
	path := d.procPath(name)
	attrs, err := listXattrs(path)
	if err != nil {
		// A file system without extended attributes says ENOTSUP for every
		// entry; that is not a problem of the entry.
		if !errors.Is(err, unix.ENOTSUP) {
			a.warn.add(rel, "its extended attributes cannot be read and are not in the archive: %v", err)
		}
		return nil
	}
	var records map[string]string
	size := 0
	for _, attr := range attrs {
		if attr == selinuxAttr {
			continue
		}
		if strings.Contains(attr, "=") {
			a.warn.add(rel, "the extended attribute %q cannot be stored in a tar archive and is left out", attr)
			continue
		}
		value, err := getXattr(path, attr)
		if errors.Is(err, unix.ENODATA) {
			continue // removed since the listing
		}
		if err != nil {
			a.warn.add(rel, "the extended attribute %q cannot be read and is left out: %v", attr, err)
			continue
		}
		if size += len(attr) + len(value); size > maxXattrBytes {
			a.warn.add(rel, "its extended attributes exceed %d bytes; %q and those after it are left out", maxXattrBytes, attr)
			break
		}
		if records == nil {
			records = make(map[string]string)
		}
		records[xattrRecord+attr] = string(value)
	}
	return records
}

// listXattrs returns the names of the extended attributes of the file at
// path, without following a symbolic link.
func listXattrs(path string) ([]string, error) {
	for {
		var size int
		err := retry(func() (err error) {
			size, err = unix.Llistxattr(path, nil)
			return err
		})
		if err != nil || size == 0 {
			return nil, err
		}
		buf := make([]byte, size)
		err = retry(func() (err error) {
			size, err = unix.Llistxattr(path, buf)
			return err
		})
		if errors.Is(err, unix.ERANGE) {
			continue // the list grew between the two calls
		}
		if err != nil {
			return nil, err
		}
		// The kernel returns the names one after the other, each ended by
		// a zero byte.
		return strings.Split(strings.TrimSuffix(string(buf[:size]), "\x00"), "\x00"), nil
	}
}

// getXattr returns the value of one extended attribute of the file at path.
func getXattr(path, attr string) ([]byte, error) {
	for {
		var size int
		err := retry(func() (err error) {
			size, err = unix.Lgetxattr(path, attr, nil)
			return err
		})
		if err != nil || size == 0 {
			return nil, err
		}
		buf := make([]byte, size)
		err = retry(func() (err error) {
			size, err = unix.Lgetxattr(path, attr, buf)
			return err
		})
		if errors.Is(err, unix.ERANGE) {
			continue // the value grew between the two calls
		}
		if err != nil {
			return nil, err
		}
		return buf[:size], nil
	}
}
