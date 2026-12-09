package mcpserver

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/types"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

const (
	// defaultContentLimit and maxContentLimit bound the objects or files
	// list_backup_contents returns.
	defaultContentLimit = 200
	maxContentLimit     = 2000
	// contentTimeout bounds one call that reads a storage.
	contentTimeout = 5 * time.Minute
	// maxManifestIndexSize bounds the index of a manifest archive. It is
	// decoded as a stream, so this only stops runaway input.
	maxManifestIndexSize = 256 << 20
	// maxPathLength clips the paths of a listing.
	maxPathLength = 4096
)

// errNoManifestIndex reports a manifest archive without its index.
var errNoManifestIndex = errors.New("the manifest archive has no " + layout.ManifestIndexFile)

// ContentsInput selects what list_backup_contents lists.
type ContentsInput struct {
	Backup     string `json:"backup" jsonschema:"the Backup"`
	Manifests  bool   `json:"manifests,omitempty" jsonschema:"also list the objects in the backup's manifest archive"`
	Namespace  string `json:"namespace,omitempty" jsonschema:"with manifests: only the objects of this namespace"`
	Kind       string `json:"kind,omitempty" jsonschema:"with manifests: only the objects of this kind, e.g. Deployment (a resource name such as deployments works too)"`
	Volume     string `json:"volume,omitempty" jsonschema:"also list the files of this volume of the backup, as <namespace>/<claim>"`
	PathPrefix string `json:"pathPrefix,omitempty" jsonschema:"with volume: only the files whose path starts with this, e.g. data/db"`
	Limit      int    `json:"limit,omitempty" jsonschema:"at most this many objects or files (default 200, at most 2000)"`
}

// ContentPart is one part of a backup as its status describes it.
type ContentPart struct {
	// Part is datastore, manifests or volume.
	Part      string `json:"part"`
	Namespace string `json:"namespace,omitempty"`
	Claim     string `json:"claim,omitempty"`
	Phase     string `json:"phase,omitempty"`
	Message   string `json:"message,omitempty"`
	// Datastore is Etcd or SQLite (datastore part).
	Datastore string `json:"datastore,omitempty"`
	// Objects is the number of objects (manifests part).
	Objects int32 `json:"objects,omitempty"`
	// Files and Bytes count the entries and file contents (volume part)
	// the copy stored; an incremental copy stores only what changed.
	Files       int64 `json:"files,omitempty"`
	Bytes       int64 `json:"bytes,omitempty"`
	StoredBytes int64 `json:"storedBytes,omitempty"`
	Warnings    int32 `json:"warnings,omitempty"`
	// Copy is Full or Incremental (volume part); unset for a copy made by
	// a kbo version without incremental copies.
	Copy string `json:"copy,omitempty"`
	// Parent, Depth and BytesSaved describe an incremental copy: the
	// Backup it is based on, its place in the chain (1 for the first
	// incremental copy after a full one) and the file contents not stored
	// again.
	Parent     string `json:"parent,omitempty"`
	Depth      int32  `json:"depth,omitempty"`
	BytesSaved int64  `json:"bytesSaved,omitempty"`
}

// ManifestObject is one object of a manifest archive.
type ManifestObject struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
}

// ObjectListing lists objects of a manifest archive.
type ObjectListing struct {
	Objects []ManifestObject `json:"objects"`
	// Matching is the number of objects that match the filters, Total the
	// number of objects in the archive.
	Matching int `json:"matching"`
	Total    int `json:"total"`
	// Truncated says that more objects match than are listed.
	Truncated bool `json:"truncated,omitempty"`
}

// VolumeFile is one entry of a volume archive.
type VolumeFile struct {
	// Path relative to the root of the volume; "." is the root itself.
	Path string `json:"path"`
	// Type is file, dir, symlink, hardlink, char, block, fifo or other.
	Type string `json:"type"`
	Size int64  `json:"size"`
	// Mode is the octal permission bits, e.g. 0644.
	Mode     string `json:"mode"`
	UID      int    `json:"uid"`
	GID      int    `json:"gid"`
	Modified string `json:"modified,omitempty"`
	// Link is the target of a link.
	Link string `json:"link,omitempty"`
}

// FileListing lists files of a volume archive.
type FileListing struct {
	Volume string       `json:"volume"`
	Files  []VolumeFile `json:"files"`
	// Truncated says that the listing stopped at the limit: more entries
	// may match.
	Truncated bool `json:"truncated,omitempty"`
}

// BackupContents is the result of list_backup_contents.
type BackupContents struct {
	Backup  string         `json:"backup"`
	Storage string         `json:"storage"`
	Phase   string         `json:"phase,omitempty"`
	Parts   []ContentPart  `json:"parts"`
	Objects *ObjectListing `json:"objects,omitempty"`
	Files   *FileListing   `json:"files,omitempty"`
}

func (t *tools) listBackupContents(ctx context.Context, _ *mcp.CallToolRequest, in ContentsInput) (*mcp.CallToolResult, BackupContents, error) {
	var b kbov1.Backup
	if err := t.c.Get(ctx, types.NamespacedName{Name: in.Backup}, &b); err != nil {
		return nil, BackupContents{}, notFound(err, "Backup", in.Backup)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultContentLimit
	}
	limit = min(limit, maxContentLimit)
	out := BackupContents{Backup: b.Name, Storage: b.Spec.StorageRef.Name, Phase: string(b.Status.Phase), Parts: partsOf(&b)}
	if !in.Manifests && in.Volume == "" {
		return nil, out, nil
	}
	if t.open == nil {
		return nil, BackupContents{}, errors.New("this server does not read storages; only the parts of the backup can be listed")
	}
	ctx, cancel := context.WithTimeout(ctx, contentTimeout)
	defer cancel()

	if in.Manifests {
		m := b.Status.Manifests
		if m == nil || !storedPhase(m.Phase) {
			return nil, BackupContents{}, fmt.Errorf("Backup %s has no stored manifests", b.Name)
		}
		listing, err := t.readArtifact(ctx, b.Spec.StorageRef.Name, layout.ManifestsPrefix(b.Name), func(r io.Reader) (any, error) {
			return listManifestObjects(r, objectFilter{namespace: in.Namespace, kind: in.Kind}, limit)
		})
		if err != nil {
			return nil, BackupContents{}, fmt.Errorf("manifests of Backup %s: %w", b.Name, err)
		}
		objects := listing.(ObjectListing)
		out.Objects = &objects
	}
	if in.Volume != "" {
		namespace, claim, ok := strings.Cut(in.Volume, "/")
		item := volumeOf(&b, namespace, claim)
		switch {
		case !ok || namespace == "" || claim == "":
			return nil, BackupContents{}, fmt.Errorf("volume %q: want <namespace>/<claim>", in.Volume)
		case item == nil:
			return nil, BackupContents{}, fmt.Errorf("Backup %s has no volume %s", b.Name, in.Volume)
		case !storedPhase(item.Phase):
			return nil, BackupContents{}, fmt.Errorf("volume %s of Backup %s was not stored (%s)", in.Volume, b.Name, item.Phase)
		}
		files, err := t.listVolume(ctx, b.Spec.StorageRef.Name, layout.VolumePrefix(b.Name, namespace, claim), in.PathPrefix, limit)
		if err != nil {
			return nil, BackupContents{}, fmt.Errorf("volume %s of Backup %s: %w", in.Volume, b.Name, err)
		}
		files.Volume = in.Volume
		out.Files = &files
	}
	return nil, out, nil
}

// readArtifact opens the artifact in prefix through a reader limited to
// that prefix and hands its decompressed stream to list.
func (t *tools) readArtifact(ctx context.Context, storage, prefix string, list func(io.Reader) (any, error)) (any, error) {
	s, release, err := t.open(ctx, storage, prefix)
	if err != nil {
		return nil, err
	}
	defer release()
	_, rc, err := artifact.Open(ctx, s, prefix)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return list(rc)
}

// listVolume lists the files of the copy of a volume in prefix: from its
// file index, which lists the whole tree also for an incremental copy, or,
// for a copy without one, from its archive.
func (t *tools) listVolume(ctx context.Context, storage, prefix, pathPrefix string, limit int) (FileListing, error) {
	s, release, err := t.open(ctx, storage, prefix)
	if err != nil {
		return FileListing{}, err
	}
	defer release()
	desc, err := artifact.ReadDescriptor(ctx, s, prefix)
	if err != nil {
		return FileListing{}, err
	}
	if v := desc.Volume; v != nil && v.Files != nil {
		rc, err := artifact.OpenStream(ctx, s, prefix, *v.Files)
		if err != nil {
			return FileListing{}, err
		}
		defer rc.Close()
		return listIndexFiles(rc, v.Depth(), pathPrefix, limit)
	}
	_, rc, err := artifact.Open(ctx, s, prefix)
	if err != nil {
		return FileListing{}, err
	}
	defer rc.Close()
	return listVolumeFiles(rc, pathPrefix, limit)
}

// listIndexFiles lists the entries of a file index (layout.FileEntry
// lines) whose path starts with prefix, at most limit of them.
func listIndexFiles(index io.Reader, depth int, prefix string, limit int) (FileListing, error) {
	listing := FileListing{Files: []VolumeFile{}}
	prefix = strings.TrimPrefix(strings.TrimPrefix(prefix, "./"), "/")
	r := layout.NewFileIndexReader(index, depth)
	for {
		e, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return FileListing{}, err
		}
		if prefix != "" && !strings.HasPrefix(e.Path, prefix) {
			continue
		}
		if len(listing.Files) == limit {
			listing.Truncated = true
			return listing, nil
		}
		listing.Files = append(listing.Files, VolumeFile{
			Path: clip(e.Path), Type: e.Type, Size: e.Size, Mode: fmt.Sprintf("%04o", e.Mode),
			UID: int(e.UID), GID: int(e.GID), Link: clip(e.Link),
			Modified: time.Unix(0, e.MTime).UTC().Format(time.RFC3339),
		})
	}
	// The whole index was read: read the rest of the stream too, so that
	// its checksum is verified.
	if _, err := io.Copy(io.Discard, index); err != nil {
		return FileListing{}, err
	}
	return listing, nil
}

// storedPhase reports whether a part in this phase has stored data.
func storedPhase(p kbov1.ComponentPhase) bool {
	return p == kbov1.ComponentCompleted || p == kbov1.ComponentPartiallyFailed
}

func volumeOf(b *kbov1.Backup, namespace, claim string) *kbov1.VolumeBackupStatus {
	if b.Status.Volumes == nil {
		return nil
	}
	for i := range b.Status.Volumes.Items {
		if v := &b.Status.Volumes.Items[i]; v.Namespace == namespace && v.Name == claim {
			return v
		}
	}
	return nil
}

// partsOf lists the parts of a backup from its status.
func partsOf(b *kbov1.Backup) []ContentPart {
	parts := []ContentPart{}
	if e := b.Status.Etcd; e != nil {
		parts = append(parts, ContentPart{Part: "datastore", Phase: string(e.Phase), Message: e.Message,
			Datastore: string(e.Datastore), Bytes: e.SnapshotBytes, StoredBytes: e.StoredBytes})
	}
	if m := b.Status.Manifests; m != nil {
		parts = append(parts, ContentPart{Part: "manifests", Phase: string(m.Phase), Message: m.Message,
			Objects: m.Objects, StoredBytes: m.StoredBytes, Warnings: m.Warnings})
	}
	if v := b.Status.Volumes; v != nil {
		for _, item := range v.Items {
			parts = append(parts, ContentPart{Part: "volume", Namespace: item.Namespace, Claim: item.Name,
				Phase: string(item.Phase), Message: item.Message, Files: item.Files, Bytes: item.Bytes,
				StoredBytes: item.StoredBytes, Warnings: item.Warnings,
				Copy: string(item.Type), Parent: item.Parent, Depth: item.Depth, BytesSaved: item.BytesSaved})
		}
	}
	return parts
}

// objectFilter selects objects of a manifest archive.
type objectFilter struct {
	namespace string
	// kind matches the kind, the resource or "<resource>.<group>",
	// ignoring case.
	kind string
}

func (f objectFilter) matches(e *layout.ManifestEntry) bool {
	if f.namespace != "" && e.Namespace != f.namespace {
		return false
	}
	if f.kind == "" {
		return true
	}
	return strings.EqualFold(f.kind, e.Kind) || strings.EqualFold(f.kind, e.Resource) ||
		(e.Group != "" && strings.EqualFold(f.kind, e.Resource+"."+e.Group))
}

// listManifestObjects reads a manifest archive to its end, so that the
// checksums of the artifact are verified, and lists the objects of its
// index that match f, at most limit of them. The index is decoded record
// by record; the archive is never held in memory.
func listManifestObjects(archive io.Reader, f objectFilter, limit int) (ObjectListing, error) {
	var listing ObjectListing
	found := false
	tr := tar.NewReader(archive)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ObjectListing{}, err
		}
		if hdr.Typeflag != tar.TypeReg || strings.TrimPrefix(hdr.Name, "./") != layout.ManifestIndexFile {
			continue
		}
		if hdr.Size > maxManifestIndexSize {
			return ObjectListing{}, fmt.Errorf("%s has %d bytes, more than the %d this version reads", layout.ManifestIndexFile, hdr.Size, maxManifestIndexSize)
		}
		// Should an archive hold more than one index, the last one
		// counts, as when the archive is unpacked.
		if listing, err = decodeManifestIndex(tr, f, limit); err != nil {
			return ObjectListing{}, fmt.Errorf("%s: %w", layout.ManifestIndexFile, err)
		}
		found = true
	}
	// The archive ends before the stream does (padding); the checksum of
	// the data is verified only when the stream was read to its end.
	if _, err := io.Copy(io.Discard, archive); err != nil {
		return ObjectListing{}, err
	}
	if !found {
		return ObjectListing{}, errNoManifestIndex
	}
	return listing, nil
}

// decodeManifestIndex decodes a layout.ManifestIndex as a stream.
func decodeManifestIndex(r io.Reader, f objectFilter, limit int) (ObjectListing, error) {
	listing := ObjectListing{Objects: []ManifestObject{}}
	dec := json.NewDecoder(r)
	if err := expectDelim(dec, '{'); err != nil {
		return listing, err
	}
	version := 0
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return listing, err
		}
		switch tok {
		case "formatVersion":
			if err := dec.Decode(&version); err != nil {
				return listing, err
			}
		case "objects":
			// An archive without objects has "objects": null (the writer
			// marshals a nil slice).
			tok, err := dec.Token()
			if err != nil {
				return listing, err
			}
			if tok == nil {
				continue
			}
			if tok != json.Delim('[') {
				return listing, fmt.Errorf("unexpected %v, want [", tok)
			}
			for dec.More() {
				var e layout.ManifestEntry
				if err := dec.Decode(&e); err != nil {
					return listing, err
				}
				if e.Version == "" || e.Kind == "" || e.Name == "" {
					return listing, fmt.Errorf("record %d is incomplete", listing.Total)
				}
				listing.Total++
				if !f.matches(&e) {
					continue
				}
				listing.Matching++
				if len(listing.Objects) < limit {
					apiVersion := e.Version
					if e.Group != "" {
						apiVersion = e.Group + "/" + e.Version
					}
					listing.Objects = append(listing.Objects, ManifestObject{APIVersion: apiVersion, Kind: e.Kind, Namespace: e.Namespace, Name: e.Name})
				}
			}
			if err := expectDelim(dec, ']'); err != nil {
				return listing, err
			}
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return listing, err
			}
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return listing, err
	}
	switch {
	case version < 1:
		return listing, errors.New("no format version")
	case version > layout.FormatVersion:
		return listing, fmt.Errorf("storage format %d; this version of kbo reads up to format %d", version, layout.FormatVersion)
	}
	listing.Truncated = listing.Matching > len(listing.Objects)
	return listing, nil
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok != want {
		return fmt.Errorf("unexpected %v, want %v", tok, want)
	}
	return nil
}

// listVolumeFiles lists the entries of a volume archive whose path starts
// with prefix, at most limit of them. It stops reading at the first match
// beyond the limit, so a listing of a large volume does not read all of it;
// such a listing does not verify the checksum of the whole stream.
func listVolumeFiles(archive io.Reader, prefix string, limit int) (FileListing, error) {
	listing := FileListing{Files: []VolumeFile{}}
	prefix = strings.TrimPrefix(strings.TrimPrefix(prefix, "./"), "/")
	tr := tar.NewReader(archive)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return FileListing{}, err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		path := strings.TrimSuffix(strings.TrimPrefix(hdr.Name, "./"), "/")
		if path == "" || path == "." {
			path = "."
		}
		if prefix != "" && !strings.HasPrefix(path, prefix) {
			continue
		}
		if len(listing.Files) == limit {
			listing.Truncated = true
			return listing, nil
		}
		file := VolumeFile{Path: clip(path), Type: entryType(hdr.Typeflag), Mode: fmt.Sprintf("%04o", hdr.Mode&0o7777),
			UID: hdr.Uid, GID: hdr.Gid, Link: clip(hdr.Linkname)}
		if file.Type == "file" {
			file.Size = hdr.Size
		}
		if !hdr.ModTime.IsZero() {
			file.Modified = hdr.ModTime.UTC().Format(time.RFC3339)
		}
		listing.Files = append(listing.Files, file)
	}
	// The whole archive was read: read the rest of the stream too, so that
	// its checksum is verified.
	if _, err := io.Copy(io.Discard, archive); err != nil {
		return FileListing{}, err
	}
	return listing, nil
}

func entryType(flag byte) string {
	switch flag {
	case tar.TypeReg:
		return "file"
	case tar.TypeDir:
		return "dir"
	case tar.TypeSymlink:
		return "symlink"
	case tar.TypeLink:
		return "hardlink"
	case tar.TypeChar:
		return "char"
	case tar.TypeBlock:
		return "block"
	case tar.TypeFifo:
		return "fifo"
	}
	return "other"
}

// clip shortens a path from an archive to maxPathLength bytes, keeping
// characters whole.
func clip(s string) string {
	if len(s) <= maxPathLength {
		return s
	}
	cut := maxPathLength
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// StorageOpener opens a storage for reading below prefix, the directory of
// one part of a backup. release frees what it holds.
type StorageOpener func(ctx context.Context, storage, prefix string) (s store.Store, release func(), err error)
