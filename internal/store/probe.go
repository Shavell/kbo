package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// ProbeDir is the directory probe objects are written to.
const ProbeDir = "kbo-probe"

// Probe checks that a storage can be used the way kbo uses it: it writes a
// small object, reads it back, compares it and deletes it. With readOnly it
// only lists the root. The error says which step failed.
func Probe(ctx context.Context, s Store, readOnly bool) error {
	if readOnly {
		if _, err := s.List(ctx, ""); err != nil {
			return fmt.Errorf("list: %w", err)
		}
		return nil
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	key := Join(ProbeDir, hex.EncodeToString(nonce[:]))
	payload := []byte("kbo storage probe " + hex.EncodeToString(nonce[:]) + "\n")

	if _, err := s.Put(ctx, key, bytes.NewReader(payload)); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	// From here on the probe object exists: remove it whatever happens,
	// also when ctx is already cancelled.
	defer func() { _ = s.Delete(context.WithoutCancel(ctx), key) }()

	r, _, err := s.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	got, err := io.ReadAll(io.LimitReader(r, int64(len(payload))+1))
	r.Close()
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if !bytes.Equal(got, payload) {
		return errors.New("read: the storage returned other data than was written")
	}
	if err := s.Delete(ctx, key); err != nil {
		return fmt.Errorf("delete: %w", err)
	}
	return nil
}
