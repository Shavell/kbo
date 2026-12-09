// Package storetest holds the conformance tests every store.Store
// implementation must pass: the file store, the S3 store and the gateway
// client run the same suite, so that the three behave alike.
package storetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/store"
)

// Options adapt the suite to an implementation.
type Options struct {
	// LargeSize is the size of the "large object" test. It should cross the
	// implementation's internal buffer or part size at least twice.
	// Defaults to 3 MiB.
	LargeSize int
	// ListSizesStored says that List reports the sizes of the stored form
	// of the objects (an encrypting store), so the suite does not compare
	// them with what was written.
	ListSizesStored bool
}

// Run runs the suite. open returns a store with nothing in it; it is called
// once per test, and the test may leave objects behind.
func Run(t *testing.T, open func(t *testing.T) store.Store, opts Options) {
	if opts.LargeSize == 0 {
		opts.LargeSize = 3 << 20
	}
	tests := []struct {
		name string
		run  func(t *testing.T, s store.Store)
	}{
		{"PutThenGetReturnsTheSameBytes", testRoundTrip},
		{"PutOfALargeStream", func(t *testing.T, s store.Store) { testLarge(t, s, opts.LargeSize) }},
		{"PutOfAnEmptyStream", testEmpty},
		{"PutReplacesAnExistingObject", testReplace},
		{"FailedPutLeavesNoObject", testFailedPut},
		{"CancelledPutLeavesNoObject", testCancelledPut},
		{"FailedPutKeepsThePreviousObject", testFailedPutKeepsPrevious},
		{"GetAndStatOfAMissingObject", testMissing},
		{"StatDescribesTheObject", testStat},
		{"DeleteRemovesTheObject", testDelete},
		{"DeleteOfAMissingObjectIsNotAnError", testDeleteMissing},
		{"DeletePrefixRemovesOnlyWhatIsBelow", testDeletePrefix},
		{"DeletePrefixRefusesTheRoot", testDeletePrefixRoot},
		{"ListReturnsOneLevel", func(t *testing.T, s store.Store) { testList(t, s, opts.ListSizesStored) }},
		{"ListOfAMissingPrefixIsEmpty", testListMissing},
		{"InvalidKeysAreRefused", testInvalidKeys},
		{"ProbeLeavesNothingBehind", testProbe},
		{"ConcurrentPuts", testConcurrent},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, open(t)) })
	}
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return c
}

// random returns n deterministic pseudo-random bytes.
func random(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) //nolint:gosec // reproducible test data
	b := make([]byte, n)
	for i := 0; i+8 <= n; i += 8 {
		v := r.Uint64()
		for j := range 8 {
			b[i+j] = byte(v >> (8 * j))
		}
	}
	return b
}

func put(t *testing.T, s store.Store, key string, data []byte) {
	t.Helper()
	obj, err := s.Put(ctx(t), key, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
	if obj.Size != int64(len(data)) {
		t.Fatalf("Put(%q) reported size %d, want %d", key, obj.Size, len(data))
	}
}

func get(t *testing.T, s store.Store, key string) []byte {
	t.Helper()
	r, obj, err := s.Get(ctx(t), key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read %q: %v", key, err)
	}
	if obj.Size != int64(len(data)) {
		t.Fatalf("Get(%q) reported size %d, the stream has %d bytes", key, obj.Size, len(data))
	}
	return data
}

func wantMissing(t *testing.T, s store.Store, key string) {
	t.Helper()
	if _, err := s.Stat(ctx(t), key); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Stat(%q) = %v, want ErrNotFound", key, err)
	}
}

func testRoundTrip(t *testing.T, s store.Store) {
	data := []byte("apiVersion: v1\nkind: ConfigMap\n")
	put(t, s, "backups/b1/manifests/artifact.json", data)
	if got := get(t, s, "backups/b1/manifests/artifact.json"); !bytes.Equal(got, data) {
		t.Fatalf("Get returned %q, want %q", got, data)
	}
}

func testLarge(t *testing.T, s store.Store, size int) {
	data := random(size, 1)
	// Hand the stream over in odd-sized pieces, as a compressor would.
	put2, err := s.Put(ctx(t), "backups/b1/volumes/shop/data/data.tar.zst.00000", iotestChunked(data, 70_001))
	if err != nil {
		t.Fatal(err)
	}
	if put2.Size != int64(size) {
		t.Fatalf("Put reported size %d, want %d", put2.Size, size)
	}
	got := get(t, s, "backups/b1/volumes/shop/data/data.tar.zst.00000")
	if sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatalf("the stored object differs from what was written (%d bytes read, %d written)", len(got), size)
	}
}

func testEmpty(t *testing.T, s store.Store) {
	put(t, s, "empty", nil)
	if got := get(t, s, "empty"); len(got) != 0 {
		t.Fatalf("Get returned %d bytes, want 0", len(got))
	}
}

func testReplace(t *testing.T, s store.Store) {
	put(t, s, "backups/b1/kbo-backup.json", []byte("first version, the longer one"))
	put(t, s, "backups/b1/kbo-backup.json", []byte("second"))
	if got := get(t, s, "backups/b1/kbo-backup.json"); string(got) != "second" {
		t.Fatalf("Get returned %q, want %q", got, "second")
	}
}

var errBroken = errors.New("the source broke")

func testFailedPut(t *testing.T, s store.Store) {
	src := io.MultiReader(bytes.NewReader(random(256<<10, 2)), errReader{errBroken})
	if _, err := s.Put(ctx(t), "backups/b1/etcd/snapshot.db.zst.00000", src); err == nil {
		t.Fatal("Put of a failing stream succeeded")
	}
	wantMissing(t, s, "backups/b1/etcd/snapshot.db.zst.00000")
	listing, err := s.List(ctx(t), "backups/b1/etcd")
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Objects) != 0 || len(listing.Prefixes) != 0 {
		t.Fatalf("a failed Put left something behind: %+v", listing)
	}
}

func testCancelledPut(t *testing.T, s store.Store) {
	c, cancel := context.WithCancel(ctx(t))
	src := &cancellingReader{data: random(1<<20, 3), cancelAt: 300 << 10, cancel: cancel, ctx: c}
	if _, err := s.Put(c, "backups/b1/cancelled", src); err == nil {
		t.Fatal("Put with a cancelled context succeeded")
	}
	wantMissing(t, s, "backups/b1/cancelled")
}

func testFailedPutKeepsPrevious(t *testing.T, s store.Store) {
	put(t, s, "backups/b1/kbo-backup.json", []byte("good"))
	src := io.MultiReader(bytes.NewReader([]byte("half of the new ver")), errReader{errBroken})
	if _, err := s.Put(ctx(t), "backups/b1/kbo-backup.json", src); err == nil {
		t.Fatal("Put of a failing stream succeeded")
	}
	if got := get(t, s, "backups/b1/kbo-backup.json"); string(got) != "good" {
		t.Fatalf("after a failed replace Get returned %q, want the previous object %q", got, "good")
	}
}

func testMissing(t *testing.T, s store.Store) {
	if _, _, err := s.Get(ctx(t), "backups/none/kbo-backup.json"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get of a missing object = %v, want ErrNotFound", err)
	}
	wantMissing(t, s, "backups/none/kbo-backup.json")
	// A "directory" is not an object.
	put(t, s, "backups/b1/kbo-backup.json", []byte("x"))
	wantMissing(t, s, "backups/b1")
	if _, _, err := s.Get(ctx(t), "backups/b1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get of a prefix = %v, want ErrNotFound", err)
	}
}

func testStat(t *testing.T, s store.Store) {
	before := time.Now().Add(-2 * time.Minute)
	put(t, s, "a/b", []byte("12345"))
	obj, err := s.Stat(ctx(t), "a/b")
	if err != nil {
		t.Fatal(err)
	}
	if obj.Key != "a/b" || obj.Size != 5 {
		t.Fatalf("Stat = %+v, want key a/b and size 5", obj)
	}
	if obj.Modified.Before(before) || obj.Modified.After(time.Now().Add(2*time.Minute)) {
		t.Fatalf("Stat reported modification time %v, want about now", obj.Modified)
	}
}

func testDelete(t *testing.T, s store.Store) {
	put(t, s, "a/b/c", []byte("x"))
	put(t, s, "a/b/d", []byte("y"))
	if err := s.Delete(ctx(t), "a/b/c"); err != nil {
		t.Fatal(err)
	}
	wantMissing(t, s, "a/b/c")
	if got := get(t, s, "a/b/d"); string(got) != "y" {
		t.Fatalf("Delete of a/b/c changed a/b/d: %q", got)
	}
}

func testDeleteMissing(t *testing.T, s store.Store) {
	if err := s.Delete(ctx(t), "a/never/existed"); err != nil {
		t.Fatalf("Delete of a missing object = %v, want nil", err)
	}
}

func testDeletePrefix(t *testing.T, s store.Store) {
	for _, key := range []string{
		"backups/b1/kbo-backup.json",
		"backups/b1/etcd/artifact.json",
		"backups/b1/volumes/shop/data/data.tar.zst.00000",
		"backups/b10/kbo-backup.json", // shares leading characters with b1
		"backups/b2/kbo-backup.json",
	} {
		put(t, s, key, []byte(key))
	}
	n, err := s.DeletePrefix(ctx(t), "backups/b1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("DeletePrefix removed %d objects, want 3", n)
	}
	wantMissing(t, s, "backups/b1/kbo-backup.json")
	wantMissing(t, s, "backups/b1/etcd/artifact.json")
	wantMissing(t, s, "backups/b1/volumes/shop/data/data.tar.zst.00000")
	if got := get(t, s, "backups/b10/kbo-backup.json"); string(got) != "backups/b10/kbo-backup.json" {
		t.Fatal("DeletePrefix(backups/b1) removed backups/b10")
	}
	if got := get(t, s, "backups/b2/kbo-backup.json"); string(got) != "backups/b2/kbo-backup.json" {
		t.Fatal("DeletePrefix(backups/b1) removed backups/b2")
	}
	listing, err := s.List(ctx(t), "backups")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"backups/b10", "backups/b2"}; !slices.Equal(listing.Prefixes, want) {
		t.Fatalf("after DeletePrefix List(backups) has prefixes %v, want %v", listing.Prefixes, want)
	}
	if n, err := s.DeletePrefix(ctx(t), "backups/b1"); err != nil || n != 0 {
		t.Fatalf("DeletePrefix of a missing prefix = %d, %v, want 0, nil", n, err)
	}
}

func testDeletePrefixRoot(t *testing.T, s store.Store) {
	put(t, s, "keep", []byte("x"))
	if _, err := s.DeletePrefix(ctx(t), ""); !errors.Is(err, store.ErrInvalidKey) {
		t.Fatalf("DeletePrefix(\"\") = %v, want ErrInvalidKey", err)
	}
	if got := get(t, s, "keep"); string(got) != "x" {
		t.Fatal("DeletePrefix(\"\") removed an object")
	}
}

func testList(t *testing.T, s store.Store, storedSizes bool) {
	for _, key := range []string{
		"top.json",
		"backups/b2/kbo-backup.json",
		"backups/b1/kbo-backup.json",
		"backups/b1/etcd/artifact.json",
		"backups/b1/etcd/snapshot.db.zst.00001",
		"backups/b1/etcd/snapshot.db.zst.00000",
		"restores/r1/report.json",
	} {
		put(t, s, key, []byte("12345678"))
	}
	check := func(prefix string, wantObjects, wantPrefixes []string) {
		t.Helper()
		listing, err := s.List(ctx(t), prefix)
		if err != nil {
			t.Fatalf("List(%q): %v", prefix, err)
		}
		var objects []string
		for _, o := range listing.Objects {
			objects = append(objects, o.Key)
			if !storedSizes && o.Size != 8 {
				t.Errorf("List(%q): object %q has size %d, want 8", prefix, o.Key, o.Size)
			}
		}
		if !slices.Equal(objects, wantObjects) {
			t.Errorf("List(%q) objects = %v, want %v", prefix, objects, wantObjects)
		}
		if !slices.Equal(listing.Prefixes, wantPrefixes) {
			t.Errorf("List(%q) prefixes = %v, want %v", prefix, listing.Prefixes, wantPrefixes)
		}
	}
	check("", []string{"top.json"}, []string{"backups", "restores"})
	check("backups", nil, []string{"backups/b1", "backups/b2"})
	check("backups/b1", []string{"backups/b1/kbo-backup.json"}, []string{"backups/b1/etcd"})
	check("backups/b1/etcd", []string{
		"backups/b1/etcd/artifact.json",
		"backups/b1/etcd/snapshot.db.zst.00000",
		"backups/b1/etcd/snapshot.db.zst.00001",
	}, nil)
}

func testListMissing(t *testing.T, s store.Store) {
	listing, err := s.List(ctx(t), "backups/none")
	if err != nil {
		t.Fatalf("List of a missing prefix = %v, want nil", err)
	}
	if len(listing.Objects) != 0 || len(listing.Prefixes) != 0 {
		t.Fatalf("List of a missing prefix = %+v, want empty", listing)
	}
}

func testInvalidKeys(t *testing.T, s store.Store) {
	for _, key := range []string{"", "/abs", "a/../b", "a//b", "a/b/", "a b", "..", "a/./b"} {
		if _, err := s.Put(ctx(t), key, bytes.NewReader([]byte("x"))); !errors.Is(err, store.ErrInvalidKey) {
			t.Errorf("Put(%q) = %v, want ErrInvalidKey", key, err)
		}
		if _, _, err := s.Get(ctx(t), key); !errors.Is(err, store.ErrInvalidKey) {
			t.Errorf("Get(%q) = %v, want ErrInvalidKey", key, err)
		}
		if _, err := s.Stat(ctx(t), key); !errors.Is(err, store.ErrInvalidKey) {
			t.Errorf("Stat(%q) = %v, want ErrInvalidKey", key, err)
		}
		if err := s.Delete(ctx(t), key); !errors.Is(err, store.ErrInvalidKey) {
			t.Errorf("Delete(%q) = %v, want ErrInvalidKey", key, err)
		}
		if _, err := s.DeletePrefix(ctx(t), key); !errors.Is(err, store.ErrInvalidKey) {
			t.Errorf("DeletePrefix(%q) = %v, want ErrInvalidKey", key, err)
		}
		if key == "" {
			continue // the empty prefix lists the root
		}
		if _, err := s.List(ctx(t), key); !errors.Is(err, store.ErrInvalidKey) {
			t.Errorf("List(%q) = %v, want ErrInvalidKey", key, err)
		}
	}
}

func testProbe(t *testing.T, s store.Store) {
	if err := store.Probe(ctx(t), s, false); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if err := store.Probe(ctx(t), s, true); err != nil {
		t.Fatalf("read-only Probe: %v", err)
	}
	listing, err := s.List(ctx(t), store.ProbeDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Objects) != 0 {
		t.Fatalf("Probe left objects behind: %+v", listing.Objects)
	}
}

func testConcurrent(t *testing.T, s store.Store) {
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Go(func() {
			key := fmt.Sprintf("backups/b1/volumes/ns/claim-%d/data.tar.zst.00000", i)
			data := random(200<<10, uint64(100+i))
			if _, err := s.Put(ctx(t), key, bytes.NewReader(data)); err != nil {
				errs <- fmt.Errorf("Put(%q): %w", key, err)
				return
			}
			r, _, err := s.Get(ctx(t), key)
			if err != nil {
				errs <- fmt.Errorf("Get(%q): %w", key, err)
				return
			}
			got, err := io.ReadAll(r)
			r.Close()
			if err != nil || !bytes.Equal(got, data) {
				errs <- fmt.Errorf("Get(%q) returned other data than was written (%w)", key, err)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	listing, err := s.List(ctx(t), "backups/b1/volumes/ns")
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Prefixes) != workers {
		t.Fatalf("List shows %d volumes, want %d", len(listing.Prefixes), workers)
	}
}

// errReader fails every Read.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// cancellingReader cancels a context after cancelAt bytes and then keeps
// delivering data until the context's error is observed, like a source that
// does not notice the cancellation itself.
type cancellingReader struct {
	data     []byte
	off      int
	cancelAt int
	cancel   context.CancelFunc
	ctx      context.Context
}

func (r *cancellingReader) Read(p []byte) (int, error) {
	if r.off >= r.cancelAt {
		r.cancel()
		return 0, r.ctx.Err()
	}
	n := copy(p, r.data[r.off:min(len(r.data), r.cancelAt)])
	r.off += n
	return n, nil
}

// iotestChunked returns a reader that delivers data in pieces of at most n bytes.
func iotestChunked(data []byte, n int) io.Reader {
	return &chunkedReader{data: data, n: n}
}

type chunkedReader struct {
	data []byte
	n    int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data[:min(len(r.data), r.n)])
	r.data = r.data[n:]
	return n, nil
}
