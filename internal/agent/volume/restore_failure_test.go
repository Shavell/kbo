package volume

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

func TestRestoreFailsOnACorruptChunkAndSaysTheVolumeIsPartial(t *testing.T) {
	src, target := t.TempDir(), t.TempDir()
	for i := range 10 {
		writeFile(t, filepath.Join(src, fmt.Sprintf("file-%02d", i)), random(100<<10, uint64(i)), 0o644)
	}
	s, storeDir := newStore(t)
	_, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src, Artifact: artifact.Options{ChunkSize: artifact.MinChunkSize}})
	if err != nil {
		t.Fatal(err)
	}
	desc, err := artifact.ReadDescriptor(context.Background(), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(desc.Chunks) < 10 {
		t.Fatalf("the artifact has %d chunks, the test needs the damage far from the start", len(desc.Chunks))
	}
	last := filepath.Join(storeDir, filepath.FromSlash(prefix), desc.Chunks[len(desc.Chunks)-1].Name)
	chunk, err := os.ReadFile(last)
	if err != nil {
		t.Fatal(err)
	}
	chunk[len(chunk)/2] ^= 0xff
	if err := os.WriteFile(last, chunk, 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})

	if !errors.Is(err, artifact.ErrCorrupt) {
		t.Fatalf("Restore returned the error %v, want artifact.ErrCorrupt", err)
	}
	if res.OK || !strings.Contains(err.Error(), "partial restore") || !strings.Contains(res.Message, "partial restore") {
		t.Errorf("Result = %+v, error %q; want a failure that says the volume holds a partial restore", res, err)
	}
	want, err := os.ReadFile(filepath.Join(src, "file-00"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(target, "file-00")); err != nil || !bytes.Equal(got, want) {
		t.Errorf("file-00, extracted before the damage, is not in the volume as archived (%v)", err)
	}
	for _, path := range paths(t, target) {
		if strings.HasPrefix(path, ".kbo-restore-") {
			t.Errorf("the temporary file %s stayed in the volume", path)
		}
	}
}

func TestRestoreFailsWhenTheArchiveDoesNotMatchItsChecksum(t *testing.T) {
	target := t.TempDir()
	s, storeDir := newStore(t)
	storeArchive(t, s, fileEntry("file", "data"))
	// Every chunk is intact; the checksum of the whole archive is not the
	// one of this data. That shows only where the data ends.
	descriptor := filepath.Join(storeDir, filepath.FromSlash(layout.DescriptorKey(prefix)))
	desc, err := artifact.ReadDescriptor(context.Background(), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("0", len(desc.SHA256))
	if err := os.WriteFile(descriptor, bytes.Replace(doc, []byte(`"sha256": "`+desc.SHA256), []byte(`"sha256": "`+other), 1), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})

	if !errors.Is(err, artifact.ErrCorrupt) || res.OK {
		t.Errorf("Restore = %+v, %v; want a failure with artifact.ErrCorrupt", res, err)
	}
}

func TestRestoreOfATruncatedArchiveLeavesNoTemporaryFile(t *testing.T) {
	target := t.TempDir()
	s, _ := newStore(t)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range []string{"complete", "cut-short"} {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: 4096}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(random(4096, 9)); err != nil {
			t.Fatal(err)
		}
	}
	storeStream(t, s, buf.Bytes()[:buf.Len()-2000])

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})

	if !errors.Is(err, io.ErrUnexpectedEOF) || res.OK || !strings.Contains(err.Error(), "partial restore") {
		t.Errorf("Restore = %+v, %v; want a failure for the archive that ends early, with a partial restore", res, err)
	}
	if got, want := paths(t, target), []string{"complete"}; !slices.Equal(got, want) {
		t.Errorf("the volume holds %q, want %q", got, want)
	}
}

// cancellingStore cancels a context when the object with the key trigger is
// opened, and delivers the object all the same.
type cancellingStore struct {
	store.Store
	trigger string
	cancel  context.CancelFunc
}

func (c cancellingStore) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	if key == c.trigger {
		c.cancel()
	}
	return c.Store.Get(ctx, key)
}

func TestRestoreStopsWhenTheContextIsCancelled(t *testing.T) {
	src, target := t.TempDir(), t.TempDir()
	for i := range 20 {
		writeFile(t, filepath.Join(src, fmt.Sprintf("file-%02d", i)), random(100<<10, uint64(i)), 0o644)
	}
	s, _ := newStore(t)
	_, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src, Artifact: artifact.Options{ChunkSize: artifact.MinChunkSize}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopping := cancellingStore{Store: s, trigger: store.Join(prefix, layout.ChunkName(layout.VolumeName, 6)), cancel: cancel}

	res, err := Restore(ctx, stopping, prefix, RestoreOptions{Target: target})

	if !errors.Is(err, context.Canceled) || res.OK {
		t.Fatalf("Restore = %+v, %v; want a failure with context.Canceled", res, err)
	}
	got := paths(t, target)
	if !slices.Contains(got, "file-00") || slices.Contains(got, "file-19") {
		t.Errorf("the volume holds %q; want the restore to have stopped between file-00 and file-19", got)
	}
}

func TestRestoreOfAMissingArtifactFails(t *testing.T) {
	target := t.TempDir()
	s, _ := newStore(t)

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})

	if !errors.Is(err, store.ErrNotFound) || res.OK || res.Skipped {
		t.Errorf("Restore = %+v, %v; want a failure with store.ErrNotFound", res, err)
	}
}

func TestRestoreRefusesAnArtifactThatIsNotAVolume(t *testing.T) {
	target := t.TempDir()
	s, _ := newStore(t)
	w, err := artifact.NewWriter(context.Background(), s, prefix, layout.ManifestsName, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(layout.Artifact{Kind: layout.KindManifests, Encoding: layout.EncodingTarZstd}); err != nil {
		t.Fatal(err)
	}

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})

	if err == nil || !strings.Contains(err.Error(), `"manifests"`) || res.OK {
		t.Errorf("Restore = %+v, %v; want a failure that names the kind of the artifact", res, err)
	}
}

func TestRestoreIntoAMissingDirectoryFails(t *testing.T) {
	s, _ := newStore(t)
	storeArchive(t, s, fileEntry("file", "data"))

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: filepath.Join(t.TempDir(), "missing")})

	if !errors.Is(err, os.ErrNotExist) || res.OK {
		t.Errorf("Restore = %+v, %v; want a failure that says the directory does not exist", res, err)
	}
}
