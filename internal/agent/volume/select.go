package volume

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/incremental"
	"github.com/Shavell/kbo/internal/layout"
)

// MaxPaths bounds the paths of one restore of some paths.
const MaxPaths = 256

// action is what a restore of some paths does with one entry of the tree.
type action int

const (
	// skipEntry leaves the entry out.
	skipEntry action = iota
	// restoreEntry restores the entry: it is at or below a selected path,
	// or the first name of a selected hard link.
	restoreEntry
	// aboveEntry is a directory on the way to a selected entry: it is made
	// when the target lacks it and left as it is when the target has it.
	aboveEntry
)

// selection is what a restore of some paths restores: the entries at or
// below the selected paths, the first names of the hard links among them
// (a hard link is a second name of a file, whose contents the archive
// holds under its first name), and the directories on the way to them.
type selection struct {
	// paths are the selected paths as a file index writes them.
	paths []string
	// links are the first names of selected hard links that no path
	// selects; linkDirs the directories on the way to them.
	links    map[string]struct{}
	linkDirs map[string]struct{}
	// found records, for each path, that the tree holds it.
	found []bool
}

// newSelection compiles the paths of a restore. A path that does not name
// an entry below the root of a volume is refused.
func newSelection(paths []string) (*selection, error) {
	if len(paths) > MaxPaths {
		return nil, fmt.Errorf("%d paths are more than the %d a restore takes", len(paths), MaxPaths)
	}
	s := &selection{links: map[string]struct{}{}, linkDirs: map[string]struct{}{}}
	for _, p := range paths {
		clean, err := layout.CleanSelectedPath(p)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(s.paths, clean) {
			s.paths = append(s.paths, clean)
		}
	}
	if len(s.paths) == 0 {
		return nil, errors.New("no path to restore")
	}
	s.found = make([]bool, len(s.paths))
	return s, nil
}

// classify returns what the restore does with the entry at path p, a
// directory when dir is set. It changes nothing, so the reader of a chain
// and the extraction may ask it at the same time.
func (s *selection) classify(p string, dir bool) action {
	if s == nil {
		return restoreEntry
	}
	above := false
	for _, sel := range s.paths {
		if layout.Within(p, sel) {
			return restoreEntry
		}
		above = above || (dir && layout.Above(p, sel))
	}
	if _, ok := s.links[p]; ok {
		return restoreEntry
	}
	if _, ok := s.linkDirs[p]; ok && dir {
		above = true
	}
	if above {
		return aboveEntry
	}
	return skipEntry
}

// wanted reports whether the entry at path p goes into the archive the
// extraction reads.
func (s *selection) wanted(p string, dir bool) bool { return s.classify(p, dir) != skipEntry }

// mark records that the tree holds the entry at path p.
func (s *selection) mark(p string) {
	for i, sel := range s.paths {
		if layout.Within(p, sel) {
			s.found[i] = true
		}
	}
}

// missing returns the selected paths the tree does not hold, quoted and
// joined for a message.
func (s *selection) missing() string {
	var out []string
	for i, sel := range s.paths {
		if !s.found[i] {
			out = append(out, fmt.Sprintf("%q", sel))
		}
	}
	return strings.Join(out, ", ")
}

// prepare reads the file index of the tree a chain stands for, before
// anything is written: it records which selected paths the tree holds and
// adds the first names of selected hard links. It reports whether the
// newest copy has a file index; one written before kbo knew file indexes
// has none, and the extraction then finds out as it goes.
func (s *selection) prepare(ctx context.Context, ch *incremental.Chain) (bool, error) {
	last := len(ch.Layers) - 1
	desc, l := ch.Last(), ch.Layers[last]
	if desc.Volume == nil || desc.Volume.Files == nil {
		return false, nil
	}
	rc, err := artifact.OpenStream(ctx, l.Store, l.Prefix, *desc.Volume.Files)
	if err != nil {
		return true, fmt.Errorf("read the file index of backup %s: %w", l.Backup, err)
	}
	defer rc.Close()
	if err := s.scan(layout.NewFileIndexReader(rc, last)); err != nil {
		return true, fmt.Errorf("read the file index of backup %s: %w", l.Backup, err)
	}
	return true, nil
}

// scan reads a file index to its end (which verifies its checksum) and
// records what prepare describes.
func (s *selection) scan(index *layout.FileIndexReader) error {
	for {
		e, err := index.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for i, sel := range s.paths {
			if e.Path == sel {
				s.found[i] = true
			}
		}
		if e.Type != layout.FileTypeHardlink || s.classify(e.Path, false) != restoreEntry || s.classify(e.Link, false) == restoreEntry {
			continue
		}
		// The index refuses a link that is not a clean, earlier path.
		s.links[e.Link] = struct{}{}
		for dir := e.Link; ; {
			i := strings.LastIndexByte(dir, '/')
			if i < 0 {
				break
			}
			dir = dir[:i]
			s.linkDirs[dir] = struct{}{}
		}
	}
}
