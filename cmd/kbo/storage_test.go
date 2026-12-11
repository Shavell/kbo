package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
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
