// Package gcs implements store.Store on a bucket of Google Cloud Storage
// through its JSON API, with Google's generated client. A stream that
// ends within the first chunk is uploaded in one request; a longer one as
// a resumable upload in chunks, which becomes the object only with its
// last chunk. A failed or cancelled upload therefore leaves no object
// behind and an existing object unchanged.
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
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	raw "google.golang.org/api/storage/v1"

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
	// attempts bounds the calls of a request that fails for a reason that
	// may pass; with the backoff below they take about 15 s, well within
	// the gateway's probe.
	attempts = 4
	// chunkRetryDeadline bounds the retries of one chunk of an upload.
	chunkRetryDeadline = 30 * time.Second
	// contentType of every object.
	contentType = "application/octet-stream"
)

// backoff between attempts.
var backoff = gax.Backoff{Initial: time.Second, Max: 8 * time.Second, Multiplier: 2}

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
	// ChunkSize of uploads; DefaultChunkSize when 0. It is rounded up to a
	// multiple of 256 KiB.
	ChunkSize int
}

// Store stores objects in a bucket.
type Store struct {
	service   *raw.Service
	bucket    string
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
	if cfg.ChunkSize < googleapi.MinUploadChunkSize {
		return nil, fmt.Errorf("GCS chunk size %d is below the minimum of %d bytes", cfg.ChunkSize, googleapi.MinUploadChunkSize)
	}
	opts := []option.ClientOption{
		// No traces or metrics leave the gateway.
		option.WithTelemetryDisabled(),
		option.WithScopes(raw.DevstorageReadWriteScope),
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
	service, err := raw.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("GCS client: %w", err)
	}
	return &Store{service: service, bucket: cfg.Bucket, prefix: cfg.Prefix, chunkSize: cfg.ChunkSize}, nil
}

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

// name returns the name of an object in the bucket.
func (s *Store) name(key string) string { return store.Join(s.prefix, key) }

// Put uploads the stream. A stream that fails, or a context that ends,
// stops the upload before its last chunk, so nothing becomes visible.
// Every write replaces the object with the same bytes, so its requests
// are retried even though they are not conditional.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	counted := &countingReader{r: r}
	bo := backoff // a Backoff keeps state: one per upload
	call := s.service.Objects.Insert(s.bucket, &raw.Object{Name: s.name(key), ContentType: contentType}).
		Media(counted,
			googleapi.ChunkSize(s.chunkSize),
			googleapi.ContentType(contentType),
			googleapi.ChunkRetryDeadline(chunkRetryDeadline),
			// A CRC32C of the whole object goes with the last chunk; the
			// service refuses an upload that does not match it.
			googleapi.EnableAutoChecksum(),
		).
		WithRetry(&bo, retryable).
		Fields("size", "updated").
		Context(ctx)
	obj, err := call.Do()
	if counted.err != nil {
		return store.Object{}, counted.err // the source failed or the context ended
	}
	if err != nil {
		return store.Object{}, wrap(err, s.bucket, true)
	}
	if int64(obj.Size) != counted.n { //nolint:gosec // an object size fits in int64
		return store.Object{}, fmt.Errorf("stored %d bytes of %q, wrote %d", obj.Size, key, counted.n)
	}
	return store.Object{Key: key, Size: counted.n, Modified: modified(obj.Updated)}, nil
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

// Get opens the object as a stream: the metadata first, then the data of
// exactly that generation, so that an object replaced meanwhile is not
// read half old and half new.
func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, store.Object{}, err
	}
	var resp *http.Response
	var meta *raw.Object
	err := retry(ctx, func() error {
		var err error
		if meta, err = s.service.Objects.Get(s.bucket, s.name(key)).Fields("size", "updated", "generation").Context(ctx).Do(); err != nil {
			return err
		}
		resp, err = s.service.Objects.Get(s.bucket, s.name(key)).Generation(meta.Generation).Context(ctx).Download()
		return err
	})
	if err != nil {
		return nil, store.Object{}, wrap(err, s.bucket, false)
	}
	return &reader{body: resp.Body, bucket: s.bucket},
		store.Object{Key: key, Size: int64(meta.Size), Modified: modified(meta.Updated)}, nil //nolint:gosec // as above
}

// reader maps the errors of a download.
type reader struct {
	body   io.ReadCloser
	bucket string
}

func (r *reader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = wrap(err, r.bucket, false)
	}
	return n, err
}

func (r *reader) Close() error { return r.body.Close() }

// Stat asks for the object's size and modification time.
func (s *Store) Stat(ctx context.Context, key string) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	var meta *raw.Object
	err := retry(ctx, func() error {
		var err error
		meta, err = s.service.Objects.Get(s.bucket, s.name(key)).Fields("size", "updated").Context(ctx).Do()
		return err
	})
	if err != nil {
		return store.Object{}, wrap(err, s.bucket, false)
	}
	return store.Object{Key: key, Size: int64(meta.Size), Modified: modified(meta.Updated)}, nil //nolint:gosec // as above
}

// Delete removes the object.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := store.ValidateKey(key); err != nil {
		return err
	}
	return s.delete(ctx, s.name(key))
}

func (s *Store) delete(ctx context.Context, name string) error {
	err := retry(ctx, func() error { return s.service.Objects.Delete(s.bucket, name).Context(ctx).Do() })
	if err = wrap(err, s.bucket, false); errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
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
				if err := s.delete(ctx, name); err != nil {
					fail(fmt.Errorf("delete %s: %w", strings.TrimPrefix(name, s.prefix+"/"), err))
					continue
				}
				mu.Lock()
				deleted++
				mu.Unlock()
			}
		})
	}
	err := s.pages(ctx, s.name(prefix)+"/", "", func(page *raw.Objects) error {
		for _, item := range page.Items {
			select {
			case names <- item.Name:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}, "items(name)", "nextPageToken")
	close(names)
	wg.Wait()
	if err != nil {
		fail(wrap(err, s.bucket, true))
	}
	if firstErr == nil && ctx.Err() != nil {
		firstErr = ctx.Err()
	}
	return deleted, firstErr
}

// pages lists the objects below an object name prefix page by page; with
// a delimiter one level only. Every page is retried on its own.
func (s *Store) pages(ctx context.Context, prefix, delimiter string, f func(*raw.Objects) error, fields ...googleapi.Field) error {
	token := ""
	for {
		var page *raw.Objects
		err := retry(ctx, func() error {
			call := s.service.Objects.List(s.bucket).Prefix(prefix).Fields(fields...).Context(ctx)
			if delimiter != "" {
				call = call.Delimiter(delimiter)
			}
			if token != "" {
				call = call.PageToken(token)
			}
			var err error
			page, err = call.Do()
			return err
		})
		if err != nil {
			return err
		}
		if err := f(page); err != nil {
			return err
		}
		if token = page.NextPageToken; token == "" {
			return nil
		}
	}
}

// List returns one level below prefix.
func (s *Store) List(ctx context.Context, prefix string) (store.Listing, error) {
	if err := store.ValidatePrefix(prefix); err != nil {
		return store.Listing{}, err
	}
	full := s.name(prefix)
	if full != "" {
		full += "/"
	}
	strip := ""
	if s.prefix != "" {
		strip = s.prefix + "/"
	}
	var out store.Listing
	err := s.pages(ctx, full, "/", func(page *raw.Objects) error {
		for _, p := range page.Prefixes {
			if dir, ok := strings.CutSuffix(strings.TrimPrefix(p, strip), "/"); ok && store.ValidateKey(dir) == nil {
				out.Prefixes = append(out.Prefixes, dir)
			}
		}
		for _, item := range page.Items {
			key := strings.TrimPrefix(item.Name, strip)
			if store.ValidateKey(key) != nil {
				continue // not an object of kbo
			}
			out.Objects = append(out.Objects, store.Object{Key: key, Size: int64(item.Size), Modified: modified(item.Updated)}) //nolint:gosec // as above
		}
		return nil
	}, "items(name,size,updated)", "prefixes", "nextPageToken")
	if err != nil {
		return store.Listing{}, wrap(err, s.bucket, true)
	}
	slices.Sort(out.Prefixes)
	out.Prefixes = slices.Compact(out.Prefixes)
	slices.SortFunc(out.Objects, func(a, b store.Object) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

// modified parses a time of the API, now when it is missing.
func modified(s string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	return time.Now().UTC()
}

// retry calls f until it succeeds, fails for a reason that does not pass,
// or has been called attempts times.
func retry(ctx context.Context, f func() error) error {
	bo := backoff // a Backoff keeps state: one per call
	for attempt := 1; ; attempt++ {
		err := f()
		if err == nil || attempt == attempts || !retryable(err) {
			return err
		}
		timer := time.NewTimer(bo.Pause())
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
}

// retryable reports whether a failed request may succeed when it is sent
// again: throttling, a server error or a network failure, but neither a
// refused key nor an ended context.
func retryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if authErr, ok := errors.AsType[*auth.Error](err); ok && authErr.Response != nil {
		return authErr.Response.StatusCode >= 500
	}
	if apiErr, ok := errors.AsType[*googleapi.Error](err); ok {
		switch apiErr.Code {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	var urlErr *url.Error
	return errors.As(err, &netErr) || errors.As(err, &urlErr)
}

// wrap maps the errors of the client to the store's errors. bucketWide
// says that the call was about the bucket rather than one object (a
// listing or an upload), so that "not found" means the bucket is missing.
func wrap(err error, bucket string, bucketWide bool) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if apiErr, ok := errors.AsType[*googleapi.Error](err); ok {
		message := fmt.Sprintf("%s (HTTP %d)", strings.TrimSpace(apiErr.Message), apiErr.Code)
		switch {
		case apiErr.Code == http.StatusNotFound && bucketWide:
			return fmt.Errorf("%w: bucket %q does not exist", store.ErrUnavailable, bucket)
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
	if errors.As(err, &netErr) || errors.As(err, &urlErr) {
		return fmt.Errorf("%w: %w", store.ErrUnavailable, err)
	}
	return err
}
