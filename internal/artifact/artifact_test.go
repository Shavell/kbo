package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/fs"
)

const prefix = "backups/b1/volumes/shop/data"

func newStore(t *testing.T) (*fs.Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := fs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

// incompressible returns n pseudo-random bytes, so that the stored size is
// about the written size and chunk boundaries fall where the test expects.
func incompressible(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, 7))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

func write(t *testing.T, s store.Store, data []byte, opts Options) layout.Artifact {
	t.Helper()
	w, err := NewWriter(context.Background(), s, prefix, layout.VolumeName, opts)
	if err != nil {
		t.Fatal(err)
	}
	// Feed the writer in uneven pieces, as a tar writer does.
	for rest := data; len(rest) > 0; {
		n := min(len(rest), 37_123)
		if _, err := w.Write(rest[:n]); err != nil {
			t.Fatal(err)
		}
		rest = rest[n:]
	}
	a, err := w.Commit(layout.Artifact{
		Kind: layout.KindVolume, Encoding: layout.EncodingTarZstd,
		Volume: &layout.VolumeDetails{Namespace: "shop", Claim: "data"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func readAll(t *testing.T, s store.Store) ([]byte, error) {
	t.Helper()
	_, r, err := Open(context.Background(), s, prefix)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func TestWriteThenOpenReturnsTheSameData(t *testing.T) {
	s, _ := newStore(t)
	data := incompressible(700<<10, 1)
	a := write(t, s, data, Options{ChunkSize: 128 << 10})

	if len(a.Chunks) < 5 {
		t.Fatalf("700 KiB of incompressible data in 128 KiB chunks made %d chunks, want at least 5", len(a.Chunks))
	}
	var stored int64
	for i, c := range a.Chunks {
		if want := layout.ChunkName(layout.VolumeName, i); c.Name != want {
			t.Errorf("chunk %d is called %q, want %q", i, c.Name, want)
		}
		if i < len(a.Chunks)-1 && c.Size != 128<<10 {
			t.Errorf("chunk %d has %d bytes, want a full chunk of %d", i, c.Size, 128<<10)
		}
		stored += c.Size
	}
	sum := sha256.Sum256(data)
	if a.Bytes != int64(len(data)) || a.SHA256 != hex.EncodeToString(sum[:]) || a.StoredBytes != stored {
		t.Fatalf("descriptor = %d bytes, sha256 %s, %d stored; want %d, %x, %d", a.Bytes, a.SHA256, a.StoredBytes, len(data), sum, stored)
	}
	if a.FormatVersion != layout.BaseFormatVersion || a.Kind != layout.KindVolume || a.Volume.Claim != "data" {
		t.Fatalf("descriptor lost what the caller set or the format version: %+v", a)
	}
	if a.CompletionTime.Before(a.StartTime) {
		t.Fatalf("descriptor times are out of order: %v, %v", a.StartTime, a.CompletionTime)
	}

	got, err := readAll(t, s)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("read %d bytes that differ from the %d written", len(got), len(data))
	}
}

func TestTheStoredChunksAreOnePlainZstdStream(t *testing.T) {
	s, dir := newStore(t)
	data := bytes.Repeat([]byte("kind: ConfigMap\nmetadata:\n  name: settings\n"), 20_000)
	a := write(t, s, data, Options{ChunkSize: MinChunkSize})

	// What "cat data.tar.zst.* | zstd -d" does, without kbo.
	var joined bytes.Buffer
	for _, c := range a.Chunks {
		chunk, err := os.ReadFile(filepath.Join(dir, prefix, c.Name))
		if err != nil {
			t.Fatal(err)
		}
		joined.Write(chunk)
	}
	zr, err := zstd.NewReader(&joined)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("the concatenated chunks do not decompress to the data that was written")
	}
	if a.StoredBytes >= a.Bytes/10 {
		t.Errorf("repetitive data was stored in %d bytes for %d: it does not look compressed", a.StoredBytes, a.Bytes)
	}
}

func TestAnEmptyArtifact(t *testing.T) {
	s, _ := newStore(t)
	a := write(t, s, nil, Options{})
	if a.Bytes != 0 {
		t.Fatalf("Bytes = %d, want 0", a.Bytes)
	}
	got, err := readAll(t, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("read %d bytes from an empty artifact", len(got))
	}
}

func TestDataThatFillsTheLastChunkExactlyMakesNoEmptyChunk(t *testing.T) {
	s, _ := newStore(t)
	a := write(t, s, incompressible(300<<10, 2), Options{ChunkSize: MinChunkSize})
	for _, c := range a.Chunks {
		if c.Size == 0 {
			t.Fatalf("the artifact has an empty chunk: %+v", a.Chunks)
		}
	}
}

func TestANewAttemptRemovesWhatTheFirstLeftBehind(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	// The first attempt's pod was killed after it had stored six chunks.
	const left = 6
	for i := range left {
		if _, err := s.Put(ctx, store.Join(prefix, layout.ChunkName(layout.VolumeName, i)), bytes.NewReader(incompressible(1<<10, uint64(i)))); err != nil {
			t.Fatal(err)
		}
	}
	second := write(t, s, incompressible(100<<10, 4), Options{ChunkSize: MinChunkSize})
	if len(second.Chunks) >= left {
		t.Fatalf("test setup: the second attempt must have fewer chunks than %d, it has %d", left, len(second.Chunks))
	}
	listing, err := s.List(ctx, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if want := len(second.Chunks) + 1; len(listing.Objects) != want {
		t.Fatalf("the directory holds %d objects, want %d: the chunks of the second attempt and its descriptor", len(listing.Objects), want)
	}
}

// A pod of a part that finished long ago can run again: the Job's pod
// that the kubelet finds again after the cluster's datastore was restored
// from a snapshot taken while the part ran. Its data must not replace
// what the finished backup stored, not even for a moment.
func TestAFinishedArtifactIsNeverReplaced(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	data := incompressible(300<<10, 9)
	first := write(t, s, data, Options{ChunkSize: MinChunkSize})
	before, err := s.List(ctx, prefix)
	if err != nil {
		t.Fatal(err)
	}

	// Whatever the writer's settings: a part that runs again with another
	// compression level (spec.compression) is refused as well.
	for _, opts := range []Options{{ChunkSize: MinChunkSize}, {Level: zstd.SpeedBestCompression}} {
		_, err = NewWriter(ctx, s, prefix, layout.VolumeName, opts)
		if !errors.Is(err, ErrCommitted) || !strings.Contains(err.Error(), prefix) {
			t.Fatalf("NewWriter(%+v) over a finished artifact = %v, want ErrCommitted naming the directory", opts, err)
		}
	}
	after, err := s.List(ctx, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Objects) != len(before.Objects) || len(after.Objects) != len(first.Chunks)+1 {
		t.Fatalf("the directory held %d objects and holds %d, want %d", len(before.Objects), len(after.Objects), len(first.Chunks)+1)
	}
	got, err := readAll(t, s)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the finished artifact changed: %d bytes read, err %v", len(got), err)
	}

	// Whether the directory holds a finished artifact must be known: a
	// storage that cannot answer stops the writer before it deletes anything.
	_, err = NewWriter(ctx, unknownStat{s}, prefix, layout.VolumeName, Options{})
	if !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("NewWriter with a storage that cannot answer = %v, want its error", err)
	}
	if got, err := readAll(t, s); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the finished artifact changed: %d bytes read, err %v", len(got), err)
	}
}

// unknownStat cannot say whether an object exists.
type unknownStat struct{ store.Store }

func (unknownStat) Stat(context.Context, string) (store.Object, error) {
	return store.Object{}, store.ErrUnavailable
}

func TestAnAbortedArtifactHasNoDescriptor(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w, err := NewWriter(ctx, s, prefix, layout.VolumeName, Options{ChunkSize: MinChunkSize})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(incompressible(200<<10, 5)); err != nil {
		t.Fatal(err)
	}
	w.Abort()
	if _, err := s.Stat(ctx, layout.DescriptorKey(prefix)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an aborted artifact has a descriptor (%v)", err)
	}
	if _, _, err := Open(ctx, s, prefix); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Open of an aborted artifact = %v, want ErrNotFound", err)
	}
	if _, err := w.Write([]byte("more")); err == nil {
		t.Fatal("Write after Abort succeeded")
	}
	if _, err := w.Commit(layout.Artifact{}); err == nil {
		t.Fatal("Commit after Abort succeeded")
	}
}

func TestAStorageFailureFailsTheWriter(t *testing.T) {
	back, _ := newStore(t)
	failing := &failAfter{Store: back, puts: 2}
	w, err := NewWriter(context.Background(), failing, prefix, layout.VolumeName, Options{ChunkSize: MinChunkSize})
	if err != nil {
		t.Fatal(err)
	}
	_, werr := w.Write(incompressible(1<<20, 6))
	_, cerr := w.Commit(layout.Artifact{Kind: layout.KindVolume})
	if werr == nil && cerr == nil {
		t.Fatal("neither Write nor Commit reported the storage failure")
	}
	if !errors.Is(errors.Join(werr, cerr), errStorage) {
		t.Fatalf("the writer failed with %v / %v, want the storage's error", werr, cerr)
	}
	if _, err := back.Stat(context.Background(), layout.DescriptorKey(prefix)); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a failed artifact has a descriptor")
	}
}

func TestACancelledContextFailsTheWriter(t *testing.T) {
	s, _ := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	w, err := NewWriter(ctx, s, prefix, layout.VolumeName, Options{ChunkSize: MinChunkSize})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(incompressible(100<<10, 7)); err != nil {
		t.Fatal(err)
	}
	cancel()
	_, werr := w.Write(incompressible(1<<20, 8))
	_, cerr := w.Commit(layout.Artifact{Kind: layout.KindVolume})
	if werr == nil && cerr == nil {
		t.Fatal("the writer went on after its context was cancelled")
	}
}

func TestNewWriterRefusesBadInput(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	if _, err := NewWriter(ctx, s, prefix, layout.VolumeName, Options{ChunkSize: MinChunkSize - 1}); err == nil {
		t.Error("a chunk size below the minimum was accepted")
	}
	if _, err := NewWriter(ctx, s, "backups/../x", layout.VolumeName, Options{}); !errors.Is(err, store.ErrInvalidKey) {
		t.Errorf("an unsafe prefix = %v, want ErrInvalidKey", err)
	}
	if _, err := NewWriter(ctx, s, prefix, "a/b", Options{}); err != nil {
		// A name with a slash is still a valid key; nothing to refuse.
		t.Errorf("a nested name was refused: %v", err)
	}
}

// corrupt writes an artifact and lets the test damage the stored files.
func corrupt(t *testing.T, damage func(dir string, a layout.Artifact)) error {
	t.Helper()
	s, dir := newStore(t)
	a := write(t, s, incompressible(400<<10, 9), Options{ChunkSize: MinChunkSize})
	damage(filepath.Join(dir, prefix), a)
	_, err := readAll(t, s)
	return err
}

func TestOpenDetectsDamagedData(t *testing.T) {
	cases := map[string]func(dir string, a layout.Artifact){
		"a flipped bit in a chunk": func(dir string, a layout.Artifact) {
			p := filepath.Join(dir, a.Chunks[2].Name)
			data, _ := os.ReadFile(p)
			data[len(data)/2] ^= 0x01
			os.WriteFile(p, data, 0o640)
		},
		"a truncated chunk": func(dir string, a layout.Artifact) {
			p := filepath.Join(dir, a.Chunks[1].Name)
			data, _ := os.ReadFile(p)
			os.WriteFile(p, data[:len(data)-10], 0o640)
		},
		"a chunk that grew": func(dir string, a layout.Artifact) {
			p := filepath.Join(dir, a.Chunks[1].Name)
			data, _ := os.ReadFile(p)
			os.WriteFile(p, append(data, 0), 0o640)
		},
		"a missing chunk": func(dir string, a layout.Artifact) {
			os.Remove(filepath.Join(dir, a.Chunks[len(a.Chunks)-1].Name))
		},
		"two chunks swapped": func(dir string, a layout.Artifact) {
			p0, p1 := filepath.Join(dir, a.Chunks[0].Name), filepath.Join(dir, a.Chunks[1].Name)
			d0, _ := os.ReadFile(p0)
			d1, _ := os.ReadFile(p1)
			os.WriteFile(p0, d1, 0o640)
			os.WriteFile(p1, d0, 0o640)
		},
		"a descriptor that drops the last chunk": func(dir string, a layout.Artifact) {
			a.Chunks = a.Chunks[:len(a.Chunks)-1]
			rewrite(dir, a)
		},
		"a descriptor with another checksum of the data": func(dir string, a layout.Artifact) {
			a.SHA256 = strings.Repeat("0", 64)
			rewrite(dir, a)
		},
		"a descriptor with another size of the data": func(dir string, a layout.Artifact) {
			a.Bytes++
			rewrite(dir, a)
		},
		"a descriptor that is not JSON": func(dir string, a layout.Artifact) {
			os.WriteFile(filepath.Join(dir, layout.DescriptorFile), []byte("not json"), 0o640)
		},
		"a descriptor without a format version": func(dir string, a layout.Artifact) {
			a.FormatVersion = 0
			rewrite(dir, a)
		},
		"a descriptor whose chunk name leaves the directory": func(dir string, a layout.Artifact) {
			a.Chunks[0].Name = "../../../other/" + a.Chunks[0].Name
			rewrite(dir, a)
		},
		"a descriptor whose chunk name is nested": func(dir string, a layout.Artifact) {
			a.Chunks[0].Name = "sub/" + a.Chunks[0].Name
			rewrite(dir, a)
		},
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			if err := corrupt(t, damage); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("reading = %v, want ErrCorrupt", err)
			}
		})
	}
}

func TestOpenRefusesANewerFormat(t *testing.T) {
	err := corrupt(t, func(dir string, a layout.Artifact) {
		a.FormatVersion = layout.FormatVersion + 1
		rewrite(dir, a)
	})
	if err == nil || errors.Is(err, ErrCorrupt) {
		t.Fatalf("reading a newer format = %v, want an error that is not ErrCorrupt", err)
	}
	if !strings.Contains(err.Error(), "format") {
		t.Fatalf("the error does not name the format: %v", err)
	}
}

func TestOpenOfAMissingArtifact(t *testing.T) {
	s, _ := newStore(t)
	if _, _, err := Open(context.Background(), s, prefix); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Open of a missing artifact = %v, want ErrNotFound", err)
	}
}

func TestReadDescriptorKeepsTheDetails(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w, err := NewWriter(ctx, s, layout.EtcdPrefix("b1"), layout.EtcdSnapshotName, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("snapshot")); err != nil {
		t.Fatal(err)
	}
	warnings := make([]string, layout.MaxWarnings+50)
	for i := range warnings {
		warnings[i] = "w"
	}
	if _, err := w.Commit(layout.Artifact{
		Kind: layout.KindEtcd, Encoding: layout.EncodingZstd, Version: "0.1.0",
		WarningCount: len(warnings), Warnings: warnings,
		Etcd: &layout.EtcdDetails{Datastore: kbov1.DatastoreEtcd, Version: "3.6.4", Node: "server-0", Revision: 4242},
	}); err != nil {
		t.Fatal(err)
	}
	a, err := ReadDescriptor(ctx, s, layout.EtcdPrefix("b1"))
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind != layout.KindEtcd || a.Etcd == nil || a.Etcd.Revision != 4242 || a.Etcd.Datastore != kbov1.DatastoreEtcd || a.Version != "0.1.0" {
		t.Fatalf("descriptor = %+v", a)
	}
	if a.WarningCount != layout.MaxWarnings+50 || len(a.Warnings) != layout.MaxWarnings {
		t.Fatalf("descriptor keeps %d warning texts of %d, want %d of %d", len(a.Warnings), a.WarningCount, layout.MaxWarnings, layout.MaxWarnings+50)
	}
}

func rewrite(dir string, a layout.Artifact) {
	data, _ := json.Marshal(a)
	os.WriteFile(filepath.Join(dir, layout.DescriptorFile), data, 0o640)
}

var errStorage = errors.New("the bucket is gone")

// failAfter lets a number of Puts through and fails the following ones.
type failAfter struct {
	store.Store
	puts int
}

func (f *failAfter) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	if f.puts == 0 {
		return store.Object{}, errStorage
	}
	f.puts--
	return f.Store.Put(ctx, key, r)
}
