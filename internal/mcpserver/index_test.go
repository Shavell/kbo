package mcpserver

import (
	"bytes"
	"slices"
	"testing"
	"time"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
)

// The parts of a backup say which volume copies are incremental and on
// which backup they are based.
func TestPartsShowTheCopyType(t *testing.T) {
	b := backup("b2", "s3", kbov1.BackupCompleted, t0, nil)
	b.Status.Volumes = &kbov1.VolumesBackupStatus{Phase: kbov1.ComponentCompleted, Items: []kbov1.VolumeBackupStatus{
		{Namespace: "shop", Name: "data", Phase: kbov1.ComponentCompleted, Type: kbov1.VolumeCopyIncremental, Parent: "b1", Depth: 1, BytesSaved: 4096},
		{Namespace: "shop", Name: "logs", Phase: kbov1.ComponentCompleted, Type: kbov1.VolumeCopyFull},
		{Namespace: "shop", Name: "old", Phase: kbov1.ComponentCompleted},
	}}
	got := partsOf(b)
	want := []ContentPart{
		{Part: "volume", Namespace: "shop", Claim: "data", Phase: "Completed", Copy: "Incremental", Parent: "b1", Depth: 1, BytesSaved: 4096},
		{Part: "volume", Namespace: "shop", Claim: "logs", Phase: "Completed", Copy: "Full"},
		{Part: "volume", Namespace: "shop", Claim: "old", Phase: "Completed"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("parts = %+v\nwant %+v", got, want)
	}
}

// The file index of an incremental copy lists the whole tree; the listing
// reads it instead of the archive, which holds only what changed.
func TestListIndexFilesListsTheWholeTree(t *testing.T) {
	sum := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	mtime := time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC).UnixNano()
	var index bytes.Buffer
	for _, e := range []layout.FileEntry{
		{Path: ".", Type: "dir", Mode: 0o755, UID: 1000, GID: 1000, MTime: mtime},
		{Path: "db", Type: "dir", Mode: 0o700, UID: 999, GID: 999, MTime: mtime, Layer: 1},
		{Path: "db/data.sql", Type: "file", Size: 26, Mode: 0o600, UID: 999, GID: 999, MTime: mtime, SHA256: sum},
		{Path: "db/latest", Type: "symlink", Mode: 0o777, UID: 999, GID: 999, MTime: mtime, Link: "data.sql", Layer: 1},
	} {
		line, err := layout.EncodeFileEntry(e)
		if err != nil {
			t.Fatal(err)
		}
		index.Write(line)
	}
	got, err := listIndexFiles(bytes.NewReader(index.Bytes()), 1, "db/", 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []VolumeFile{
		{Path: "db/data.sql", Type: "file", Size: 26, Mode: "0600", UID: 999, GID: 999, Modified: "2026-12-01T02:00:00Z"},
		{Path: "db/latest", Type: "symlink", Mode: "0777", UID: 999, GID: 999, Modified: "2026-12-01T02:00:00Z", Link: "data.sql"},
	}
	if !slices.Equal(got.Files, want) || got.Truncated {
		t.Errorf("files = %+v\nwant %+v", got.Files, want)
	}
	if got, err := listIndexFiles(bytes.NewReader(index.Bytes()), 1, "", 2); err != nil || len(got.Files) != 2 || !got.Truncated {
		t.Errorf("limited listing = %+v, %v", got, err)
	}
	if _, err := listIndexFiles(bytes.NewReader(index.Bytes()), 0, "", 10); err == nil {
		t.Errorf("an index with layers beyond the chain was accepted")
	}
}
