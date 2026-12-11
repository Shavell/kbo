package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store/crypt"
	"github.com/Shavell/kbo/internal/store/fs"
)

// --encrypted-only without keys would decrypt nothing and so refuse
// nothing: it is a usage error, not a silent no-op.
func TestStorageEncryptedOnlyNeedsAnIdentity(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runStorage(context.Background(), []string{"list", "--dir", t.TempDir(), "--encrypted-only"}, &stdout, &stderr)
	if !errors.Is(err, errUsage) || !strings.Contains(stderr.String(), "--encrypted-only needs --age-identity") {
		t.Fatalf("err = %v, stderr = %q; want a usage error about --age-identity", err, stderr.String())
	}
}

func TestStorageTakesOneDestination(t *testing.T) {
	for _, args := range [][]string{
		{"--dir", "/backups", "--sftp-host", "files.example.com"},
		{"--azure-account", "kbobackups", "--gcs-bucket", "kbo"},
		{"--s3-endpoint", "https://s3.example.com", "--azure-account", "kbobackups"},
	} {
		var stdout, stderr bytes.Buffer
		err := runStorage(context.Background(), append([]string{"list"}, args...), &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "give one of") {
			t.Errorf("%v: err = %v, want the one-destination error", args, err)
		}
	}
}

// Without known hosts the server's identity cannot be checked: there is
// no way around it.
func TestStorageOfSFTPNeedsKnownHosts(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runStorage(context.Background(), []string{"list", "--sftp-host", "files.example.com", "--sftp-path", "/upload", "--sftp-user", "kbo"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "--sftp-known-hosts is required") {
		t.Fatalf("err = %v, want the known hosts error", err)
	}
}

// A storage with encrypted backups read without --age-identity says so,
// instead of a JSON error about the ciphertext.
func TestStorageEncryptedBackupsWithoutAnIdentity(t *testing.T) {
	dir := t.TempDir()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := crypt.ParseKeys(id.String(), "")
	if err != nil {
		t.Fatal(err)
	}
	files, err := fs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	encrypted, err := crypt.New(files, keys)
	if err != nil {
		t.Fatal(err)
	}
	index := `{"formatVersion":1,"backup":{"metadata":{"name":"nightly-1"},"status":{"phase":"Completed"}}}`
	if _, err := encrypted.Put(context.Background(), layout.IndexKey("nightly-1"), strings.NewReader(index)); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runStorage(context.Background(), []string{"list", "--dir", dir}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if out := stdout.String(); !strings.Contains(out, "nightly-1") || !strings.Contains(out, "encrypted: pass --age-identity") ||
		strings.Contains(out, "invalid backup index") {
		t.Fatalf("list printed\n%s\nwant a note that the backup is encrypted", out)
	}
	for _, command := range [][]string{{"show", "nightly-1"}, {"verify", "nightly-1"}, {"download", "nightly-1", "etcd", "-o", "-"}} {
		err := runStorage(context.Background(), append(command, "--dir", dir), &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "backup nightly-1 is encrypted") || !strings.Contains(err.Error(), "--age-identity") {
			t.Errorf("%s: err = %v, want one that the backup is encrypted and how to read it", command[0], err)
		}
	}
}
