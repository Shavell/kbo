// Package crypt encrypts the objects of a store.Store: every object is
// stored in the age file format, encrypted to one or more recipients, and
// decrypted on reading with an identity (private key). Post-quantum hybrid
// keys ("AGE-SECRET-KEY-PQ-1…", "age1pq1…") are the default; classic
// X25519 keys are accepted too, but the two cannot be mixed. The
// wrapper reports and checks the sizes of the plaintext, so the rest of kbo
// sees the same objects as on an unencrypted store.
//
// Objects that are not encrypted (written before encryption was turned on)
// are read as they are, so a storage can switch to encryption without
// losing its older backups, unless RefusePlaintext is set. Any object
// written through the wrapper is encrypted. age authenticates what it
// decrypts, so without the recipients' public keys nobody can make an
// object that decrypts; an unencrypted object needs no key at all, which
// is why a storage that holds only encrypted backups should refuse them.
//
// A stored object can be decrypted without kbo with the age tool and the
// identity: `age --decrypt -i key.txt data.tar.zst.00000`.
package crypt

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"filippo.io/age"

	"github.com/Shavell/kbo/internal/store"
)

const (
	// magic starts every encrypted object.
	magic = "age-encryption.org/v1\n"
	// maxHeaderSize bounds the header that is parsed; one recipient
	// stanza takes about 140 bytes.
	maxHeaderSize = 64 << 10
	// Sizes of the age payload: a nonce, then chunks of at most chunkSize
	// plaintext bytes, each followed by a tag.
	nonceSize = 16
	chunkSize = 64 << 10
	tagSize   = 16
)

// ErrDecrypt reports an encrypted object that the identity cannot open, or
// one that was damaged.
var ErrDecrypt = errors.New("cannot decrypt the object")

// Keys are what the wrapper encrypts to and decrypts with.
type Keys struct {
	// Recipients the objects are encrypted to. Every recipient can decrypt
	// them.
	Recipients []age.Recipient
	// Identities objects are decrypted with. A store that only writes may
	// have none.
	Identities []age.Identity
}

// ParseKeys reads an age identity file (lines "AGE-SECRET-KEY-PQ-1…" or
// "AGE-SECRET-KEY-1…", "#" comments allowed) and optional extra recipients
// ("age1pq1…" or "age1…", one per line). Objects are encrypted to the
// recipient of every identity and to every extra recipient, such as an
// offline key kept for recovery. All keys must be of one family.
func ParseKeys(identities, recipients string) (Keys, error) {
	var k Keys
	if strings.TrimSpace(identities) != "" {
		ids, err := age.ParseIdentities(strings.NewReader(identities))
		if err != nil {
			return Keys{}, fmt.Errorf("age identities: %w", err)
		}
		for _, id := range ids {
			switch v := id.(type) {
			case *age.HybridIdentity:
				k.Recipients = append(k.Recipients, v.Recipient())
			case *age.X25519Identity:
				k.Recipients = append(k.Recipients, v.Recipient())
			default:
				return Keys{}, fmt.Errorf("age identities: unsupported identity type %T", id)
			}
			k.Identities = append(k.Identities, id)
		}
	}
	if strings.TrimSpace(recipients) != "" {
		// The classic parser reads both families; mixing is refused below.
		rs, err := age.ParseRecipients(strings.NewReader(recipients)) //nolint:staticcheck // classic X25519 keys stay supported
		if err != nil {
			return Keys{}, fmt.Errorf("age recipients: %w", err)
		}
		k.Recipients = append(k.Recipients, rs...)
	}
	if len(k.Recipients) == 0 {
		return Keys{}, errors.New("no age identity or recipient is configured")
	}
	// age refuses some combinations (post-quantum with classic keys) only
	// when it encrypts: find out now, not at the first backup.
	if _, err := age.EncryptReader(strings.NewReader(""), k.Recipients...); err != nil {
		return Keys{}, fmt.Errorf("age keys: %w", err)
	}
	return k, nil
}

// Store encrypts the objects of another store.
type Store struct {
	inner store.Store
	keys  Keys
	// RefusePlaintext makes reading an object that is not encrypted fail
	// with ErrDecrypt instead of returning it as it is stored. Set it
	// before the first use.
	RefusePlaintext bool
}

// errPlaintext reports an object that is not encrypted, read with
// RefusePlaintext.
var errPlaintext = errors.New("the object is not encrypted, and this storage reads only encrypted objects")

var _ store.Store = (*Store)(nil)

// New returns the encrypting view of inner.
func New(inner store.Store, keys Keys) (*Store, error) {
	if len(keys.Recipients) == 0 {
		return nil, errors.New("encryption needs at least one recipient")
	}
	return &Store{inner: inner, keys: keys}, nil
}

// Put encrypts the stream and stores it. The returned size is the
// plaintext's.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	counted := &countingReader{r: r}
	encrypted, err := age.EncryptReader(counted, s.keys.Recipients...)
	if err != nil {
		return store.Object{}, err
	}
	obj, err := s.inner.Put(ctx, key, encrypted)
	if err != nil {
		if counted.err != nil {
			return store.Object{}, counted.err // the source failed, not the storage
		}
		return store.Object{}, err
	}
	if obj.Size < encryptedSize(int64(len(magic)), counted.n) {
		return store.Object{}, fmt.Errorf("the storage holds %d bytes of %s, too few for %d encrypted bytes", obj.Size, key, counted.n)
	}
	obj.Size = counted.n
	return obj, nil
}

// Get opens and decrypts the object. The returned size is the plaintext's.
func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	rc, obj, err := s.inner.Get(ctx, key)
	if err != nil {
		return nil, obj, err
	}
	br := bufio.NewReaderSize(rc, 4096)
	header, encrypted, err := readHeader(br)
	if err != nil {
		rc.Close()
		return nil, store.Object{}, fmt.Errorf("%w %s: %w", ErrDecrypt, key, err)
	}
	if !encrypted {
		if s.RefusePlaintext {
			rc.Close()
			return nil, store.Object{}, fmt.Errorf("%w %s: %w", ErrDecrypt, key, errPlaintext)
		}
		return readCloser{Reader: br, Closer: rc}, obj, nil // written before encryption was on
	}
	size, err := plaintextSize(obj.Size - int64(len(header)))
	if err != nil {
		rc.Close()
		return nil, store.Object{}, fmt.Errorf("%w %s: %w", ErrDecrypt, key, err)
	}
	if len(s.keys.Identities) == 0 {
		rc.Close()
		return nil, store.Object{}, fmt.Errorf("%w %s: no age identity is configured", ErrDecrypt, key)
	}
	plain, err := age.Decrypt(io.MultiReader(bytes.NewReader(header), br), s.keys.Identities...)
	if err != nil {
		rc.Close()
		return nil, store.Object{}, fmt.Errorf("%w %s: %w", ErrDecrypt, key, err)
	}
	obj.Size = size
	return readCloser{Reader: &decryptReader{r: plain, key: key}, Closer: rc}, obj, nil
}

// Stat reads the object's header to report the plaintext size.
func (s *Store) Stat(ctx context.Context, key string) (store.Object, error) {
	rc, obj, err := s.inner.Get(ctx, key)
	if err != nil {
		return store.Object{}, err
	}
	defer rc.Close()
	header, encrypted, err := readHeader(bufio.NewReaderSize(rc, 4096))
	if err != nil {
		return store.Object{}, fmt.Errorf("%w %s: %w", ErrDecrypt, key, err)
	}
	switch {
	case encrypted:
		if obj.Size, err = plaintextSize(obj.Size - int64(len(header))); err != nil {
			return store.Object{}, fmt.Errorf("%w %s: %w", ErrDecrypt, key, err)
		}
	case s.RefusePlaintext:
		return store.Object{}, fmt.Errorf("%w %s: %w", ErrDecrypt, key, errPlaintext)
	}
	return obj, nil
}

// Delete removes the object.
func (s *Store) Delete(ctx context.Context, key string) error { return s.inner.Delete(ctx, key) }

// DeletePrefix removes everything below prefix.
func (s *Store) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	return s.inner.DeletePrefix(ctx, prefix)
}

// List returns one level below prefix. The sizes are those of the stored,
// encrypted objects: computing the plaintext sizes would read every one.
func (s *Store) List(ctx context.Context, prefix string) (store.Listing, error) {
	return s.inner.List(ctx, prefix)
}

// readHeader reads the age header from the start of an object. It reports
// false, and consumes nothing, when the object does not start like one.
func readHeader(br *bufio.Reader) ([]byte, bool, error) {
	start, err := br.Peek(len(magic))
	if err != nil || string(start) != magic {
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		return nil, false, nil
	}
	var header []byte
	for {
		line, err := br.ReadSlice('\n')
		header = append(header, line...)
		if err != nil {
			return nil, true, fmt.Errorf("truncated header: %w", err)
		}
		if len(header) > maxHeaderSize {
			return nil, true, errors.New("header too long")
		}
		if bytes.HasPrefix(line, []byte("--- ")) {
			return header, true, nil
		}
	}
}

// plaintextSize returns the size of the plaintext of an age payload of n
// bytes (everything after the header).
func plaintextSize(n int64) (int64, error) {
	body := n - nonceSize
	if body < tagSize {
		return 0, fmt.Errorf("payload of %d bytes is too short", n)
	}
	chunks := (body + chunkSize + tagSize - 1) / (chunkSize + tagSize)
	size := body - chunks*tagSize
	if size < 0 || (size == 0 && chunks != 1) {
		return 0, fmt.Errorf("payload of %d bytes is not a valid length", n)
	}
	return size, nil
}

// encryptedSize returns the stored size of p plaintext bytes behind a
// header of headerSize bytes.
func encryptedSize(headerSize, p int64) int64 {
	chunks := max(1, (p+chunkSize-1)/chunkSize)
	return headerSize + nonceSize + p + chunks*tagSize
}

// countingReader counts what it delivers and remembers a failure.
type countingReader struct {
	r   io.Reader
	n   int64
	err error
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if err != nil && err != io.EOF {
		c.err = err
	}
	return n, err
}

// decryptReader marks authentication failures as ErrDecrypt.
type decryptReader struct {
	r   io.Reader
	key string
}

func (d *decryptReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) && !isStoreError(err) {
		err = fmt.Errorf("%w %s: %w", ErrDecrypt, d.key, err)
	}
	return n, err
}

func isStoreError(err error) bool {
	return errors.Is(err, store.ErrUnavailable) || errors.Is(err, store.ErrUnauthorized) || errors.Is(err, store.ErrNotFound)
}

type readCloser struct {
	io.Reader
	io.Closer
}
