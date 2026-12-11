package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/Shavell/kbo/internal/layout"
)

// The writer's zstd frames ask for a window of a few MiB. A frame from a
// storage someone else can write to may ask for far more, and the decoder
// allocates the whole window before it decodes a byte: a few KiB of stored
// data would then cost a reader (a restore agent, the MCP server, kbo
// storage) hundreds of MiB for each stream it opens. The reader refuses
// such a frame instead.
func TestOpenRefusesAFrameWithAHugeWindow(t *testing.T) {
	s, root := newStore(t)
	data := incompressible(256<<10, 3)
	a := write(t, s, data, Options{ChunkSize: MinChunkSize})

	// A consistent replacement, descriptor included, as whoever may write
	// to the storage can make it.
	var frame bytes.Buffer
	zw, err := zstd.NewWriter(&frame, zstd.WithWindowSize(zstd.MaxWindowSize), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, filepath.FromSlash(prefix))
	for _, c := range a.Chunks {
		if err := os.Remove(filepath.Join(dir, c.Name)); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256(frame.Bytes())
	name := layout.ChunkName(layout.VolumeName, 0)
	if err := os.WriteFile(filepath.Join(dir, name), frame.Bytes(), 0o640); err != nil {
		t.Fatal(err)
	}
	a.Chunks = []layout.Chunk{{Name: name, Size: int64(frame.Len()), SHA256: hex.EncodeToString(sum[:])}}
	a.StoredBytes = int64(frame.Len())
	rewrite(dir, a)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err = readAll(t, s)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("reading a frame with a %d MiB window: err = %v, want ErrCorrupt", zstd.MaxWindowSize>>20, err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 2*MaxWindow {
		t.Fatalf("reading the refused frame allocated %d MiB", allocated>>20)
	}
}

// What the writer stores stays readable under the limit, also when the
// data is much larger than the window.
func TestTheWritersWindowIsWithinTheLimit(t *testing.T) {
	s, _ := newStore(t)
	data := bytes.Repeat(incompressible(1<<20, 5), 3*MaxWindow>>20)
	write(t, s, data, Options{ChunkSize: 4 << 20})
	got, err := readAll(t, s)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("the data read back differs")
	}
}

// Every compression level of the API stores data that any reader can read
// back, in frames whose window is within the limit; Best stores
// compressible data in fewer bytes than Fastest.
func TestEveryLevelIsReadable(t *testing.T) {
	// Log lines with random numbers in them.
	var text bytes.Buffer
	for i, b := range incompressible(64<<10, 11) {
		fmt.Fprintf(&text, "2027-01-15T08:%02d:%02dZ level=info request=%d path=/v1/objects/backups/b%d status=200\n", i%60, b%60, i*int(b), b)
	}
	data := text.Bytes()
	stored := map[string]int64{}
	for _, name := range []string{"", "Fastest", "Default", "Better", "Best"} {
		level, err := LevelOf(name)
		if err != nil {
			t.Fatal(err)
		}
		s, root := newStore(t)
		a := write(t, s, data, Options{Level: level})
		got, err := readAll(t, s)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%q: read back %d bytes, err %v", name, len(got), err)
		}
		chunk, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(prefix), a.Chunks[0].Name))
		if err != nil {
			t.Fatal(err)
		}
		var header zstd.Header
		if err := header.Decode(chunk); err != nil {
			t.Fatal(err)
		}
		if header.WindowSize > 8<<20 {
			t.Fatalf("%q: a window of %d MiB", name, header.WindowSize>>20)
		}
		stored[name] = a.StoredBytes
	}
	if stored[""] != stored["Default"] {
		t.Errorf("no level stored %d bytes, Default %d", stored[""], stored["Default"])
	}
	if stored["Best"] >= stored["Fastest"] {
		t.Errorf("stored sizes %v: want Best < Fastest", stored)
	}
	if _, err := LevelOf("Turbo"); err == nil {
		t.Error("an unknown level was accepted")
	}
}
