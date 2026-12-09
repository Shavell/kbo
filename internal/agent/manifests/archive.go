package manifests

import (
	"archive/tar"
	"encoding/json"
	"io"
	"time"

	"github.com/Shavell/kbo/internal/filter"
	"github.com/Shavell/kbo/internal/layout"
)

// archive writes the tar archive of an export and keeps its index.
type archive struct {
	tw      *tar.Writer
	modTime time.Time
	// last is the path of the newest entry; the entries are sorted.
	last string

	objects    []layout.ManifestEntry
	namespaces map[string]struct{}
	resources  map[filter.Resource]struct{}
}

func newArchive(w io.Writer, modTime time.Time) *archive {
	return &archive{
		tw:         tar.NewWriter(w),
		modTime:    modTime,
		objects:    []layout.ManifestEntry{},
		namespaces: map[string]struct{}{},
		resources:  map[filter.Resource]struct{}{},
	}
}

// follows reports whether an entry at path keeps the archive sorted and
// free of duplicates.
func (a *archive) follows(path string) bool { return path > a.last }

// add writes the file of one object.
func (a *archive) add(f file) error {
	if err := a.write(f.entry.Path, f.data); err != nil {
		return err
	}
	a.last = f.entry.Path
	a.objects = append(a.objects, f.entry)
	if f.entry.Namespace != "" {
		a.namespaces[f.entry.Namespace] = struct{}{}
	}
	a.resources[filter.Resource{Group: f.entry.Group, Resource: f.entry.Resource}] = struct{}{}
	return nil
}

// close writes the index as the last entry and ends the archive. The
// caller fills in everything of the index but the objects.
func (a *archive) close(index layout.ManifestIndex) (layout.ManifestsDetails, error) {
	index.FormatVersion = layout.BaseFormatVersion
	index.Objects = a.objects
	data, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return layout.ManifestsDetails{}, err
	}
	if err := a.write(layout.ManifestIndexFile, append(data, '\n')); err != nil {
		return layout.ManifestsDetails{}, err
	}
	if err := a.tw.Close(); err != nil {
		return layout.ManifestsDetails{}, err
	}
	return layout.ManifestsDetails{
		Objects:       len(a.objects),
		Namespaces:    len(a.namespaces),
		ResourceTypes: len(a.resources),
		Cleaned:       index.Cleaned,
	}, nil
}

// write adds a regular file. Every entry has the same owner, mode and
// time, so that the same objects make the same archive.
func (a *archive) write(path string, data []byte) error {
	err := a.tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     path,
		Mode:     0o644,
		Size:     int64(len(data)),
		ModTime:  a.modTime,
		Format:   tar.FormatPAX,
	})
	if err != nil {
		return err
	}
	_, err = a.tw.Write(data)
	return err
}
