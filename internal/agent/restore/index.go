package restore

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

const (
	// maxIndexSize bounds the index of an archive, which is held in
	// memory. A record takes a few hundred bytes, so this is room for
	// about a million objects.
	maxIndexSize = 256 << 20
	// maxObjectSize bounds one YAML file. The API server accepts objects
	// of a few megabytes at most.
	maxObjectSize = 16 << 20
)

// errNoIndex reports an archive without an index: it was not written by
// the manifests agent, or not to its end.
var errNoIndex = errors.New("the archive has no " + layout.ManifestIndexFile)

// readIndex reads the index of the manifests artifact in prefix. It reads
// the whole artifact, so that every checksum is verified before the first
// object is applied.
func readIndex(ctx context.Context, src store.Store, prefix string) (layout.ManifestIndex, error) {
	_, rc, err := artifact.Open(ctx, src, prefix)
	if err != nil {
		return layout.ManifestIndex{}, fmt.Errorf("open the manifests of the backup: %w", err)
	}
	defer rc.Close()
	index, err := scanIndex(rc)
	if err != nil {
		return layout.ManifestIndex{}, fmt.Errorf("read the manifests of the backup: %w", err)
	}
	return index, nil
}

// scanIndex reads a manifest archive to its end, skipping the manifests,
// and returns its index.
func scanIndex(archive io.Reader) (layout.ManifestIndex, error) {
	var index layout.ManifestIndex
	found := false
	tr := tar.NewReader(archive)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return index, err
		}
		if hdr.Typeflag != tar.TypeReg || entryName(hdr) != layout.ManifestIndexFile {
			continue
		}
		if hdr.Size > maxIndexSize {
			return index, fmt.Errorf("%s has %d bytes, more than the %d this version reads", layout.ManifestIndexFile, hdr.Size, maxIndexSize)
		}
		// The writer puts the index last. Should an archive hold more
		// than one, the last one counts, as when the archive is unpacked.
		if index, err = decodeIndex(tr); err != nil {
			return index, err
		}
		found = true
	}
	// The archive ends before the stream does (padding); the checksum of
	// the data is verified only when the stream was read to its end.
	if _, err := io.Copy(io.Discard, archive); err != nil {
		return index, err
	}
	if !found {
		return index, errNoIndex
	}
	return index, nil
}

// decodeIndex parses and checks an index. Everything the plan relies on is
// checked here, so that a damaged index is refused as a whole instead of
// restoring an arbitrary part of the backup.
func decodeIndex(r io.Reader) (layout.ManifestIndex, error) {
	var index layout.ManifestIndex
	dec := json.NewDecoder(r)
	if err := dec.Decode(&index); err != nil {
		return index, fmt.Errorf("%s: %w", layout.ManifestIndexFile, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return index, fmt.Errorf("%s: data after the document", layout.ManifestIndexFile)
	}
	if index.FormatVersion < 1 {
		return index, fmt.Errorf("%s has no format version", layout.ManifestIndexFile)
	}
	if index.FormatVersion > layout.FormatVersion {
		return index, fmt.Errorf("%s uses storage format %d; this version of kbo reads up to format %d",
			layout.ManifestIndexFile, index.FormatVersion, layout.FormatVersion)
	}
	paths := make(map[string]struct{}, len(index.Objects))
	for i, e := range index.Objects {
		if e.Version == "" || e.Kind == "" || e.Resource == "" || e.Name == "" || e.Path == "" {
			return index, fmt.Errorf("%s: record %d is incomplete", layout.ManifestIndexFile, i)
		}
		if e.Path == layout.ManifestIndexFile {
			return index, fmt.Errorf("%s: record %d names the index itself", layout.ManifestIndexFile, i)
		}
		if _, dup := paths[e.Path]; dup {
			return index, fmt.Errorf("%s: more than one record for %s", layout.ManifestIndexFile, e.Path)
		}
		paths[e.Path] = struct{}{}
	}
	return index, nil
}

// entryName returns the name of an archive entry as the index writes it.
// Archives repacked with common tools carry a leading "./".
func entryName(hdr *tar.Header) string {
	return strings.TrimPrefix(hdr.Name, "./")
}
