package layout

import (
	"context"
	"errors"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/Shavell/kbo/internal/store/crypt"
	"github.com/Shavell/kbo/internal/store/fs"
)

func TestParseIndex(t *testing.T) {
	for _, tc := range []struct {
		name      string
		data      string
		encrypted bool
		wantErr   string
	}{
		{name: "an index", data: `{"formatVersion":1,"backup":{"metadata":{"name":"b"}}}`},
		{name: "not JSON", data: "kbo", wantErr: "invalid backup index: invalid character 'k'"},
		{name: "no format version", data: `{"backup":{"metadata":{"name":"b"}}}`, wantErr: "invalid backup index: no format version"},
		{name: "a newer format", data: `{"formatVersion":3,"backup":{"metadata":{"name":"b"}}}`, wantErr: "uses storage format 3"},
		{name: "another backup", data: `{"formatVersion":1,"backup":{"metadata":{"name":"c"}}}`, wantErr: `it describes the backup "c"`},
		// An index read without the key of an encrypted storage is an age
		// file: that is said, not a JSON error.
		{name: "an encrypted index", encrypted: true,
			data:    "age-encryption.org/v1\n-> mlkem768x25519 AAAA\nBBBB\n--- CCCC\n\x00\x01binary",
			wantErr: "the backup is encrypted, and it was read without the key that encrypted it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index, err := ParseIndex([]byte(tc.data), "b")
			if tc.wantErr == "" {
				if err != nil || index.Backup.Name != "b" {
					t.Fatalf("ParseIndex = %+v, %v; want the index of b", index, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ParseIndex error = %v, want one with %q", err, tc.wantErr)
			}
			if errors.Is(err, ErrEncrypted) != tc.encrypted {
				t.Fatalf("errors.Is(%v, ErrEncrypted) = %v, want %v", err, !tc.encrypted, tc.encrypted)
			}
		})
	}
}

// An index that an encrypted storage wrote, read without the key, is
// recognized as encrypted.
func TestReadIndexOfAnEncryptedStorageWithoutTheKey(t *testing.T) {
	files, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := crypt.ParseKeys(id.String(), "")
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := crypt.New(files, keys)
	if err != nil {
		t.Fatal(err)
	}
	index := `{"formatVersion":1,"backup":{"metadata":{"name":"b"}}}`
	if _, err := encrypted.Put(context.Background(), IndexKey("b"), strings.NewReader(index)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadIndex(context.Background(), encrypted, "b"); err != nil {
		t.Fatalf("with the key: %v", err)
	}
	if _, err := ReadIndex(context.Background(), files, "b"); !errors.Is(err, ErrEncrypted) {
		t.Fatalf("without the key: %v, want ErrEncrypted", err)
	}
}

// ParseIndex reads what a storage returns: whatever it is, it yields an
// index of the backup it was asked for or an error, and never panics.
func FuzzParseIndex(f *testing.F) {
	f.Add([]byte(`{"formatVersion":1,"backup":{"metadata":{"name":"b"}}}`))
	f.Add([]byte("age-encryption.org/v1\n--- x\n"))
	f.Add([]byte(`{"formatVersion":2,"backup":{"metadata":{"name":"b"},"status":{"phase":"Completed"}}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		index, err := ParseIndex(data, "b")
		if err == nil && (index.Backup.Name != "b" || index.FormatVersion < 1 || index.FormatVersion > FormatVersion) {
			t.Fatalf("ParseIndex accepted %+v", index)
		}
	})
}
