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
