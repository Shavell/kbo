// Package gcs implements store.Store on a bucket of Google Cloud Storage
// through its JSON API. A stream is uploaded as a resumable upload in
// chunks; the object appears only when the last chunk is committed, so a
// failed or cancelled upload leaves no object behind and an existing
// object unchanged.
package gcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/storage"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/Shavell/kbo/internal/store"
)

const (
	// DefaultChunkSize is the size of the chunks of a resumable upload. An
	// upload holds one chunk in memory; a stream that ends within the
	// first chunk is sent as one request.
	DefaultChunkSize = 16 << 20
	// deleteConcurrency is how many objects DeletePrefix removes at a time.
	deleteConcurrency = 8
	// apiPath is the path of the JSON API below a server's URL.
	apiPath = "/storage/v1/"
)

// Config describes the bucket and how to reach it.
type Config struct {
	// Bucket must exist.
	Bucket string
	// Endpoint is the URL of the JSON API, Google's when empty. A URL
	// without a path gets "/storage/v1/".
	Endpoint string
	// Prefix is prepended to every key, for example "clusters/production".
	Prefix string
	// CredentialsJSON is the JSON key of a service account. Without it,
	// requests are not authenticated: only for an emulator in tests.
	CredentialsJSON []byte
	// ChunkSize of uploads; DefaultChunkSize when 0.
	ChunkSize int
}

// Store stores objects in a bucket.
type Store struct {
	client    *storage.Client
	bucket    *storage.BucketHandle
	name      string
	prefix    string
	chunkSize int
}

var _ store.Store = (*Store)(nil)

// New returns a store for the bucket. It does not contact the service; use
// store.Probe to find out whether the bucket can be used.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("GCS bucket is not set")
	}
	if err := store.ValidatePrefix(cfg.Prefix); err != nil {
		return nil, fmt.Errorf("GCS prefix: %w", err)
	}
	if cfg.ChunkSize == 0 {
		cfg.ChunkSize = DefaultChunkSize
	}
	opts := []option.ClientOption{
		storage.WithJSONReads(),
		storage.WithDisabledClientMetrics(),
		option.WithTelemetryDisabled(),
	}
	if cfg.Endpoint != "" {
		endpoint, err := APIEndpoint(cfg.Endpoint)
		if err != nil {
			return nil, err
		}
		opts = append(opts, option.WithEndpoint(endpoint))
	}
	if len(cfg.CredentialsJSON) > 0 {
		if _, err := ParseServiceAccountKey(cfg.CredentialsJSON); err != nil {
			return nil, err
		}
		// Only a service account key: a credential configuration of
		// another type could make the client run a program or fetch a URL.
		opts = append(opts, option.WithAuthCredentialsJSON(option.ServiceAccount, cfg.CredentialsJSON))
	} else {
		opts = append(opts, option.WithoutAuthentication())
	}
	client, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("GCS client: %w", err)
	}
	// Four attempts take about 15 s: a storage that is gone is reported
	// well within the gateway's probe rather than retried until it ends.
	client.SetRetry(
		storage.WithMaxAttempts(4),
		storage.WithBackoff(gax.Backoff{Initial: time.Second, Max: 8 * time.Second, Multiplier: 2}),
	)
	return &Store{
		client:    client,
		bucket:    client.Bucket(cfg.Bucket),
		name:      cfg.Bucket,
		prefix:    cfg.Prefix,
		chunkSize: cfg.ChunkSize,
	}, nil
}

// Close releases the client's connections.
func (s *Store) Close() error { return s.client.Close() }

// APIEndpoint returns the URL of the JSON API for an endpoint setting: a
// URL without a path gets "/storage/v1/".
func APIEndpoint(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("GCS endpoint: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("GCS endpoint %q: want http(s)://host[:port][/path]", endpoint)
	}
	if strings.Trim(u.Path, "/") == "" {
		u.Path = apiPath
	} else if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return u.String(), nil
}

// ServiceAccountKey is the part of a service account's JSON key that kbo
// checks.
type ServiceAccountKey struct {
	Type        string `json:"type"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
}

// ParseServiceAccountKey checks that data is the JSON key of a service
// account and returns its account. The error never contains the key.
func ParseServiceAccountKey(data []byte) (ServiceAccountKey, error) {
	var key ServiceAccountKey
	if err := json.Unmarshal(data, &key); err != nil {
		return ServiceAccountKey{}, errors.New("GCS service account key: not JSON")
	}
	switch {
	case key.Type != "service_account":
		return ServiceAccountKey{}, fmt.Errorf("GCS service account key: type %q, want \"service_account\"", truncate(key.Type, 40))
	case key.ClientEmail == "":
		return ServiceAccountKey{}, errors.New(`GCS service account key: no "client_email"`)
	case !strings.Contains(key.PrivateKey, "PRIVATE KEY"):
		return ServiceAccountKey{}, errors.New(`GCS service account key: no "private_key"`)
	}
	return key, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// object returns the handle of an object.
func (s *Store) object(key string) *storage.ObjectHandle {
	return s.bucket.Object(store.Join(s.prefix, key))
}

// Put uploads the stream. A stream that fails or a cancelled context stop
// the upload before its last chunk, so nothing becomes visible.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Every write replaces the object with the same bytes: retrying one
	// whose answer was lost is safe.
	w := s.object(key).Retryer(storage.WithPolicy(storage.RetryAlways)).NewWriter(ctx)
	w.ChunkSize = s.chunkSize
	w.ContentType = "application/octet-stream"
	counted := &countingReader{r: r}
	if _, err := io.Copy(w, counted); err != nil {
		cancel() // abandons the upload
		_ = w.Close()
		if counted.err != nil {
			return store.Object{}, counted.err // the source failed
		}
		return store.Object{}, s.wrap(err, true)
	}
	if err := ctx.Err(); err != nil {
		_ = w.Close()
		return store.Object{}, err
	}
	if err := w.Close(); err != nil {
		return store.Object{}, s.wrap(err, true)
	}
	attrs := w.Attrs()
	if attrs == nil {
		return store.Object{Key: key, Size: counted.n, Modified: time.Now().UTC()}, nil
	}
	if attrs.Size != counted.n {
		return store.Object{}, fmt.Errorf("stored %d bytes of %q, wrote %d", attrs.Size, key, counted.n)
	}
	return store.Object{Key: key, Size: attrs.Size, Modified: modified(attrs.Updated)}, nil
}

// countingReader counts what was read and remembers the source's error.
type countingReader struct {
	r   io.Reader
	n   int64
	err error
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		c.err = err
	}
	return n, err
}

// Get opens the object as a stream.
func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, store.Object{}, err
	}
	r, err := s.object(key).NewReader(ctx)
	if err != nil {
		return nil, store.Object{}, s.wrap(err, false)
	}
	return &reader{r: r, store: s}, store.Object{Key: key, Size: r.Attrs.Size, Modified: modified(r.Attrs.LastModified)}, nil
}

// reader maps the errors of a download.
type reader struct {
	r     *storage.Reader
	store *Store
}

func (r *reader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = r.store.wrap(err, false)
	}
	return n, err
}

func (r *reader) Close() error { return r.r.Close() }

// Stat asks for the object's size and modification time.
func (s *Store) Stat(ctx context.Context, key string) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	attrs, err := s.object(key).Attrs(ctx)
	if err != nil {
		return store.Object{}, s.wrap(err, false)
	}
	return store.Object{Key: key, Size: attrs.Size, Modified: modified(attrs.Updated)}, nil
}

// Delete removes the object.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := store.ValidateKey(key); err != nil {
		return err
	}
	return s.delete(ctx, s.object(key))
}

func (s *Store) delete(ctx context.Context, obj *storage.ObjectHandle) error {
	err := obj.Delete(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil
	}
	return s.wrap(err, false)
}

// DeletePrefix lists the objects below prefix and removes them, several at
// a time.
func (s *Store) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	if prefix == "" {
		return 0, fmt.Errorf("%w: refusing to delete the whole storage", store.ErrInvalidKey)
	}
	if err := store.ValidateKey(prefix); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	names := make(chan string)
	var (
		mu       sync.Mutex
		deleted  int
		firstErr error
		wg       sync.WaitGroup
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	for range deleteConcurrency {
		wg.Go(func() {
			for name := range names {
				if err := s.delete(ctx, s.bucket.Object(name)); err != nil {
					fail(fmt.Errorf("delete %s: %w", strings.TrimPrefix(name, s.prefix+"/"), err))
					continue
				}
				mu.Lock()
				deleted++
				mu.Unlock()
			}
		})
	}
	query := &storage.Query{Prefix: store.Join(s.prefix, prefix) + "/"}
	if err := query.SetAttrSelection([]string{"Name"}); err != nil {
		return 0, err
	}
	it := s.bucket.Objects(ctx, query)
list:
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			fail(s.wrap(err, true))
			break
		}
		select {
		case names <- attrs.Name:
		case <-ctx.Done():
			break list
		}
	}
	close(names)
	wg.Wait()
	if firstErr == nil && ctx.Err() != nil {
		firstErr = ctx.Err()
	}
	return deleted, firstErr
}

// List returns one level below prefix.
func (s *Store) List(ctx context.Context, prefix string) (store.Listing, error) {
	if err := store.ValidatePrefix(prefix); err != nil {
		return store.Listing{}, err
	}
	full := store.Join(s.prefix, prefix)
	if full != "" {
		full += "/"
	}
	strip := ""
	if s.prefix != "" {
		strip = s.prefix + "/"
	}
	query := &storage.Query{Prefix: full, Delimiter: "/"}
	if err := query.SetAttrSelection([]string{"Name", "Size", "Updated"}); err != nil {
		return store.Listing{}, err
	}
	var out store.Listing
	it := s.bucket.Objects(ctx, query)
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return store.Listing{}, s.wrap(err, true)
		}
		if attrs.Prefix != "" {
			if dir, ok := strings.CutSuffix(strings.TrimPrefix(attrs.Prefix, strip), "/"); ok && store.ValidateKey(dir) == nil {
				out.Prefixes = append(out.Prefixes, dir)
			}
			continue
		}
		key := strings.TrimPrefix(attrs.Name, strip)
		if store.ValidateKey(key) != nil {
			continue // not an object of kbo
		}
		out.Objects = append(out.Objects, store.Object{Key: key, Size: attrs.Size, Modified: modified(attrs.Updated)})
	}
	slices.Sort(out.Prefixes)
	out.Prefixes = slices.Compact(out.Prefixes)
	slices.SortFunc(out.Objects, func(a, b store.Object) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

func modified(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

// wrap maps the errors of the client to the store's errors. bucketWide
// says that the call was about the bucket rather than one object (a
// listing or an upload), so that "not found" means the bucket is missing.
func (s *Store) wrap(err error, bucketWide bool) error { return wrap(err, s.name, bucketWide) }

func wrap(err error, bucket string, bucketWide bool) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	missingBucket := fmt.Errorf("%w: bucket %q does not exist", store.ErrUnavailable, bucket)
	switch {
	case errors.Is(err, storage.ErrBucketNotExist):
		return missingBucket
	case errors.Is(err, storage.ErrObjectNotExist):
		return fmt.Errorf("%w: %w", store.ErrNotFound, err)
	}
	if apiErr, ok := errors.AsType[*googleapi.Error](err); ok {
		message := fmt.Sprintf("%s (HTTP %d)", strings.TrimSpace(apiErr.Message), apiErr.Code)
		switch {
		case apiErr.Code == http.StatusNotFound && bucketWide:
			return missingBucket
		case apiErr.Code == http.StatusNotFound:
			return fmt.Errorf("%w: %s", store.ErrNotFound, message)
		case apiErr.Code == http.StatusUnauthorized || apiErr.Code == http.StatusForbidden:
			return fmt.Errorf("%w: %s", store.ErrUnauthorized, message)
		case apiErr.Code == http.StatusTooManyRequests || apiErr.Code >= 500:
			return fmt.Errorf("%w: %s", store.ErrUnavailable, message)
		}
		return fmt.Errorf("GCS: %s", message)
	}
	if authErr, ok := errors.AsType[*auth.Error](err); ok && authErr.Response != nil {
		// The token endpoint answered and refused the key.
		return fmt.Errorf("%w: %w", store.ErrUnauthorized, authErr)
	}
	var netErr net.Error
	var urlErr *url.Error
	if errors.As(err, &urlErr) || errors.As(err, &netErr) {
		return fmt.Errorf("%w: %w", store.ErrUnavailable, err)
	}
	return err
}
