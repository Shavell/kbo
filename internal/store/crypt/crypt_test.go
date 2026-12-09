package crypt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/fs"
	"github.com/Shavell/kbo/internal/store/storetest"
)

func identity(t testing.TB) *age.HybridIdentity {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func classicIdentity(t testing.TB) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // classic keys stay supported
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// open returns an encrypting store on a temporary directory, and the directory.
func open(t *testing.T, keys Keys) (*Store, *fs.Store, string) {
	t.Helper()
	dir := t.TempDir()
	inner, err := fs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inner.Close() })
	s, err := New(inner, keys)
	if err != nil {
		t.Fatal(err)
	}
	return s, inner, dir
}

func keysOf(ids ...*age.HybridIdentity) Keys {
	var k Keys
	for _, id := range ids {
		k.Identities = append(k.Identities, id)
		k.Recipients = append(k.Recipients, id.Recipient())
	}
	return k
}

func TestConformance(t *testing.T) {
	keys := keysOf(identity(t))
	storetest.Run(t, func(t *testing.T) store.Store {
		s, _, _ := open(t, keys)
		return s
	}, storetest.Options{ListSizesStored: true})
}

func TestObjectsAreStoredEncrypted(t *testing.T) {
	id := identity(t)
	s, _, dir := open(t, keysOf(id))
	secret := []byte("apiVersion: v1\nkind: Secret\ndata: {password: aHVudGVyMg==}\n")
	if _, err := s.Put(context.Background(), "backups/b1/x", bytes.NewReader(secret)); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(filepath.Join(dir, "backups/b1/x"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(stored, []byte(magic)) || bytes.Contains(stored, []byte("hunter2")) || bytes.Contains(stored, []byte("aHVudGVyMg")) {
		t.Fatal("the stored object is not an age file or holds the plaintext")
	}
	// Any age implementation opens it with the identity.
	r, err := age.Decrypt(bytes.NewReader(stored), id)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	if !bytes.Equal(got, secret) {
		t.Fatal("the stored object does not decrypt to what was written")
	}
}

func TestPlaintextSizesAcrossChunkBoundaries(t *testing.T) {
	s, _, _ := open(t, keysOf(identity(t)))
	ctx := context.Background()
	for _, n := range []int{0, 1, chunkSize - 1, chunkSize, chunkSize + 1, 3 * chunkSize, 3*chunkSize + 17} {
		key := "sizes/n"
		data := bytes.Repeat([]byte{7}, n)
		obj, err := s.Put(ctx, key, bytes.NewReader(data))
		if err != nil || obj.Size != int64(n) {
			t.Fatalf("Put of %d bytes = %+v, %v", n, obj, err)
		}
		stat, err := s.Stat(ctx, key)
		if err != nil || stat.Size != int64(n) {
			t.Fatalf("Stat of %d bytes = %+v, %v", n, stat, err)
		}
		r, got, err := s.Get(ctx, key)
		if err != nil || got.Size != int64(n) {
			t.Fatalf("Get of %d bytes = %+v, %v", n, got, err)
		}
		read, err := io.ReadAll(r)
		r.Close()
		if err != nil || !bytes.Equal(read, data) {
			t.Fatalf("%d bytes: read back %d bytes, %v", n, len(read), err)
		}
	}
}

func TestPlaintextObjectsStayReadable(t *testing.T) {
	s, inner, _ := open(t, keysOf(identity(t)))
	ctx := context.Background()
	if _, err := inner.Put(ctx, "backups/old/kbo-backup.json", strings.NewReader(`{"formatVersion":1}`)); err != nil {
		t.Fatal(err)
	}
	r, obj, err := s.Get(ctx, "backups/old/kbo-backup.json")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if string(got) != `{"formatVersion":1}` || obj.Size != int64(len(got)) {
		t.Fatalf("a plaintext object read back as %q (size %d)", got, obj.Size)
	}
}

// Whoever may write to the storage but has no key cannot make an object
// that decrypts, but can replace an encrypted object with a plaintext one:
// the fallback for older backups reads it like any other. With
// RefusePlaintext the replacement is refused.
func TestRefusePlaintextRefusesAReplacedObject(t *testing.T) {
	s, inner, _ := open(t, keysOf(identity(t)))
	ctx := context.Background()
	const key = "backups/b1/manifests/artifact.json"
	if _, err := s.Put(ctx, key, strings.NewReader(`{"formatVersion":2}`)); err != nil {
		t.Fatal(err)
	}
	forged := `{"formatVersion":2,"forged":true}`
	if _, err := inner.Put(ctx, key, strings.NewReader(forged)); err != nil {
		t.Fatal(err)
	}

	r, _, err := s.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if string(got) != forged {
		t.Fatalf("without RefusePlaintext: read %q, want the replacement (the documented fallback)", got)
	}

	s.RefusePlaintext = true
	if _, _, err := s.Get(ctx, key); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("Get with RefusePlaintext: err = %v, want ErrDecrypt", err)
	}
	if _, err := s.Stat(ctx, key); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("Stat with RefusePlaintext: err = %v, want ErrDecrypt", err)
	}
	// Encrypted objects stay readable, the empty one included.
	for _, data := range []string{"", "secret"} {
		if _, err := s.Put(ctx, "backups/b2/x", strings.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		r, _, err := s.Get(ctx, "backups/b2/x")
		if err != nil {
			t.Fatalf("Get of an encrypted object with RefusePlaintext: %v", err)
		}
		got, _ := io.ReadAll(r)
		r.Close()
		if string(got) != data {
			t.Fatalf("read %q, want %q", got, data)
		}
	}
}

func TestAnotherIdentityCannotRead(t *testing.T) {
	writer, inner, _ := open(t, keysOf(identity(t)))
	ctx := context.Background()
	if _, err := writer.Put(ctx, "x", strings.NewReader("secret")); err != nil {
		t.Fatal(err)
	}
	other, err := New(inner, keysOf(identity(t)))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := other.Get(ctx, "x"); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("Get with another identity = %v, want ErrDecrypt", err)
	}
	writeOnly, err := New(inner, Keys{Recipients: []age.Recipient{identity(t).Recipient()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := writeOnly.Get(ctx, "x"); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("Get without an identity = %v, want ErrDecrypt", err)
	}
}

func TestEveryRecipientCanRead(t *testing.T) {
	operator, recovery := identity(t), identity(t)
	keys, err := ParseKeys(operator.String(), "# offline key\n"+recovery.Recipient().String()+"\n")
	if err != nil {
		t.Fatal(err)
	}
	s, inner, _ := open(t, keys)
	ctx := context.Background()
	if _, err := s.Put(ctx, "x", strings.NewReader("both may read")); err != nil {
		t.Fatal(err)
	}
	recoveryStore, err := New(inner, keysOf(recovery))
	if err != nil {
		t.Fatal(err)
	}
	r, _, err := recoveryStore.Get(ctx, "x")
	if err != nil {
		t.Fatalf("the recovery key cannot read: %v", err)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if string(got) != "both may read" {
		t.Fatalf("read %q", got)
	}
}

func TestDamagedObjectsFail(t *testing.T) {
	s, _, dir := open(t, keysOf(identity(t)))
	ctx := context.Background()
	if _, err := s.Put(ctx, "x", bytes.NewReader(bytes.Repeat([]byte("data"), 50000))); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "x")
	stored, _ := os.ReadFile(path)
	stored[len(stored)/2] ^= 1
	if err := os.WriteFile(path, stored, 0o640); err != nil {
		t.Fatal(err)
	}
	r, _, err := s.Get(ctx, "x")
	if err == nil {
		_, err = io.ReadAll(r)
		r.Close()
	}
	if !errors.Is(err, ErrDecrypt) {
		t.Fatalf("reading a damaged object = %v, want ErrDecrypt", err)
	}
}

func TestArtifactsOnAnEncryptedStore(t *testing.T) {
	s, _, _ := open(t, keysOf(identity(t)))
	ctx := context.Background()
	data := bytes.Repeat([]byte("kind: ConfigMap\n"), 40000)
	w, err := artifact.NewWriter(ctx, s, "backups/b1/manifests", layout.ManifestsName, artifact.Options{ChunkSize: artifact.MinChunkSize})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(layout.Artifact{Kind: layout.KindManifests, Encoding: layout.EncodingTarZstd}); err != nil {
		t.Fatal(err)
	}
	_, r, err := artifact.Open(ctx, s, "backups/b1/manifests")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("artifact read back %d bytes, %v", len(got), err)
	}
}

func TestClassicKeysStillWork(t *testing.T) {
	id := classicIdentity(t)
	keys, err := ParseKeys(id.String(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, _, _ := open(t, keys)
	ctx := context.Background()
	if _, err := s.Put(ctx, "x", strings.NewReader("classic")); err != nil {
		t.Fatal(err)
	}
	r, _, err := s.Get(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if string(got) != "classic" {
		t.Fatalf("read %q", got)
	}
}

func TestMixedKeyFamiliesAreRefused(t *testing.T) {
	if _, err := ParseKeys(identity(t).String(), classicIdentity(t).Recipient().String()); err == nil {
		t.Fatal("a post-quantum identity with a classic recipient was accepted")
	}
}

func TestParseKeys(t *testing.T) {
	id := identity(t)
	if _, err := ParseKeys("", ""); err == nil {
		t.Error("no keys were accepted")
	}
	if _, err := ParseKeys("not a key", ""); err == nil {
		t.Error("a bad identity was accepted")
	}
	if _, err := ParseKeys("", "age1notarecipient"); err == nil {
		t.Error("a bad recipient was accepted")
	}
	k, err := ParseKeys("# created by kbo\n"+id.String()+"\n", "")
	if err != nil || len(k.Identities) != 1 || len(k.Recipients) != 1 {
		t.Fatalf("ParseKeys = %+v, %v", k, err)
	}
}

func TestPlaintextSize(t *testing.T) {
	for _, n := range []int64{0, 1, chunkSize - 1, chunkSize, chunkSize + 1, 10 * chunkSize, 10*chunkSize + 5} {
		if got, err := plaintextSize(encryptedSize(0, n)); err != nil || got != n {
			t.Errorf("plaintextSize(encryptedSize(%d)) = %d, %v", n, got, err)
		}
	}
	for _, n := range []int64{0, 10, nonceSize + tagSize - 1} {
		if _, err := plaintextSize(n); err == nil {
			t.Errorf("plaintextSize(%d) succeeded", n)
		}
	}
}

// FuzzGet feeds arbitrary stored bytes through the decrypting reader: it
// must never panic, and either deliver data or fail.
func FuzzGet(f *testing.F) {
	id := identity(f)
	var enc bytes.Buffer
	w, _ := age.Encrypt(&enc, id.Recipient())
	_, _ = w.Write([]byte("seed"))
	_ = w.Close()
	for _, seed := range [][]byte{enc.Bytes(), []byte(magic), []byte(magic + "-> X25519 abc\n--- x\n"), []byte("plain"), nil} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, stored []byte) {
		dir := t.TempDir()
		inner, err := fs.New(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer inner.Close()
		if err := os.WriteFile(filepath.Join(dir, "x"), stored, 0o640); err != nil {
			t.Fatal(err)
		}
		s, _ := New(inner, keysOf(id))
		_, _ = s.Stat(context.Background(), "x")
		r, _, err := s.Get(context.Background(), "x")
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, r)
		r.Close()
	})
}
