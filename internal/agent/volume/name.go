package volume

import (
	"errors"
	"fmt"
	"strings"
)

// errRefused reports an archive entry that would reach outside the volume
// or through a symbolic link. Archives written by Backup hold no such
// entry, so the archive is damaged or was made to do harm, and the restore
// stops.
var errRefused = errors.New("refused")

// splitName returns the path elements of the name of an archive entry or of
// a hard link's target: "a/b/" and "./a//b" both yield [a b], and "./" the
// empty path that stands for the volume's root. An absolute name and a name
// with a ".." element are refused instead of being cleaned: no archive
// written by Backup holds one.
func splitName(name string) ([]string, error) {
	if strings.HasPrefix(name, "/") {
		return nil, fmt.Errorf("%w: %q is an absolute path", errRefused, name)
	}
	var elems []string
	for elem := range strings.SplitSeq(name, "/") {
		switch elem {
		case "", ".":
			continue
		case "..":
			return nil, fmt.Errorf("%w: %q leads out of the volume", errRefused, name)
		}
		elems = append(elems, elem)
	}
	return elems, nil
}
