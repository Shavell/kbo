// Package volume archives the files of one volume into an artifact and
// extracts such an artifact into a volume. It is the work of the agents
// "volume-backup" and "volume-restore", which run with the volume mounted.
//
// The archive is a tar stream in PAX format that holds directories, regular
// files, symbolic links, hard links and FIFOs with their numeric owner,
// mode, modification time and extended attributes, so that it can be read
// with standard tools. Problems with single files (a file that cannot be
// read, an attribute that may not be set) are warnings: they are counted
// and reported, and do not fail the volume.
//
// Neither direction ever follows a symbolic link of the volume: every entry
// is reached through its opened parent directory and one path element.
package volume

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"

	"golang.org/x/sys/unix"

	"github.com/Shavell/kbo/internal/agent"
)

// lostAndFound is the directory a file system keeps at its top for
// recovered blocks. It belongs to the file system, not to the data: it is
// not archived, and a volume that holds nothing else counts as empty.
const lostAndFound = "lost+found"

// copyBufferSize is the size of the buffer file contents are copied with.
const copyBufferSize = 256 << 10

// errReplaced reports an entry that became another file between the moment
// it was examined and the moment it was opened.
var errReplaced = errors.New("was replaced while it was processed")

// logger returns l, or a logger that discards everything when l is nil.
func logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.New(slog.DiscardHandler)
	}
	return l
}

// failed returns what Backup and Restore return for a run that ended with err.
func failed(err error) (agent.Result, error) {
	return agent.Failure(err), err
}

// reason strips the operation and the path that package os puts around a
// system error. Warnings and errors here name the entry themselves, by its
// path in the volume.
func reason(err error) error {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return pathErr.Err
	}
	if linkErr, ok := errors.AsType[*os.LinkError](err); ok {
		return linkErr.Err
	}
	return err
}

// retry repeats a system call that a signal interrupted. The Go runtime
// sends signals of its own, and network file systems let them interrupt
// calls that never fail this way on a local disk.
func retry(call func() error) error {
	for {
		if err := call(); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
