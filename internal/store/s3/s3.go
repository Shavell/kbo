// Package s3 implements store.Store on a bucket of an S3-compatible object
// storage.
package s3

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/Shavell/kbo/internal/store"
)

const (
	// DefaultRegion is used when no region is configured; most
	// S3-compatible servers accept any value.
	DefaultRegion = "us-east-1"
	// DefaultPartSize is the size of the parts of a multipart upload. An
	// upload holds about two parts in memory.
	DefaultPartSize = 16 << 20
	// minPartSize is the smallest part the S3 API accepts.
	minPartSize = 5 << 20
	// singlePutSize is the largest object sent as one request. An object
	// is sniffed up to this size: when it ends before, it needs no
	// multipart upload.
	singlePutSize = 5 << 20
)

// Addressing styles of a bucket.
const (
	AddressingAuto          = "Auto"
	AddressingPath          = "Path"
	AddressingVirtualHosted = "VirtualHosted"
)

// Config describes the bucket and how to reach it.
type Config struct {
	// Endpoint is the URL of the S3 API, "http(s)://host[:port]".
	Endpoint string
	// Bucket must exist.
	Bucket string
	// Region of the bucket; DefaultRegion when empty.
	Region string
	// Prefix is prepended to every key, for example "clusters/production".
	Prefix string
	// AccessKeyID, SecretAccessKey and the optional SessionToken.
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	// AddressingStyle is one of the Addressing constants; Auto when empty.
	AddressingStyle string
	// CABundle holds PEM certificates to trust in addition to the system's.
	CABundle []byte
	// InsecureSkipTLSVerify turns off certificate verification.
	InsecureSkipTLSVerify bool
	// PartSize of multipart uploads; DefaultPartSize when 0.
	PartSize uint64
}

// Store stores objects in a bucket.
type Store struct {
	client   *minio.Client
	bucket   string
	prefix   string
	partSize uint64
	sniff    sync.Pool
}

var _ store.Store = (*Store)(nil)

// New returns a store for the bucket. It does not contact the server; use
// store.Probe to find out whether the bucket can be used.
func New(cfg Config) (*Store, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("S3 endpoint: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return nil, fmt.Errorf("S3 endpoint %q: want http(s)://host[:port]", cfg.Endpoint)
	}
	if cfg.Bucket == "" {
		return nil, errors.New("S3 bucket is not set")
	}
	if cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		return nil, errors.New("S3 credentials are not set")
	}
	if err := store.ValidatePrefix(cfg.Prefix); err != nil {
		return nil, fmt.Errorf("S3 prefix: %w", err)
	}
	if cfg.Region == "" {
		cfg.Region = DefaultRegion
	}
	if cfg.PartSize == 0 {
		cfg.PartSize = DefaultPartSize
	}
	if cfg.PartSize < minPartSize {
		return nil, fmt.Errorf("S3 part size %d is below the minimum of %d bytes", cfg.PartSize, minPartSize)
	}
	lookup := minio.BucketLookupAuto
	switch cfg.AddressingStyle {
	case "", AddressingAuto:
	case AddressingPath:
		lookup = minio.BucketLookupPath
	case AddressingVirtualHosted:
		lookup = minio.BucketLookupDNS
	default:
		return nil, fmt.Errorf("S3 addressing style %q: want Auto, Path or VirtualHosted", cfg.AddressingStyle)
	}
	transport, err := newTransport(cfg)
	if err != nil {
		return nil, err
	}
	client, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, cfg.SessionToken),
		Secure:       u.Scheme == "https",
		Region:       cfg.Region,
		BucketLookup: lookup,
		Transport:    transport,
	})
	if err != nil {
		return nil, fmt.Errorf("S3 client: %w", err)
	}
	return &Store{
		client:   client,
		bucket:   cfg.Bucket,
		prefix:   cfg.Prefix,
		partSize: cfg.PartSize,
		sniff:    sync.Pool{New: func() any { b := make([]byte, singlePutSize+1); return &b }},
	}, nil
}

func newTransport(cfg Config) (*http.Transport, error) {
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if len(cfg.CABundle) > 0 && !roots.AppendCertsFromPEM(cfg.CABundle) {
		return nil, errors.New("S3 CA bundle: no PEM certificate found")
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		ExpectContinueTimeout: 10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   16,
		TLSClientConfig: &tls.Config{
			RootCAs:            roots,
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: cfg.InsecureSkipTLSVerify, //nolint:gosec // an explicit setting of the BackupStorage, for tests
		},
	}, nil
}

// object returns the key of an object in the bucket.
func (s *Store) object(key string) string { return store.Join(s.prefix, key) }

// Put uploads the stream. A stream that ends within the first few
// megabytes is sent as one request; anything longer as a multipart upload,
// which the client aborts when the stream or the context fails, so that no
// object and no pending upload stay behind.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	bufp := s.sniff.Get().(*[]byte)
	defer s.sniff.Put(bufp)
	head := *bufp
	n, err := io.ReadFull(r, head)
	switch {
	case err == nil:
		// More than a single request takes: multipart from here on.
		body := io.MultiReader(bytes.NewReader(head[:n]), r)
		info, err := s.client.PutObject(ctx, s.bucket, s.object(key), body, -1, minio.PutObjectOptions{
			PartSize:    s.partSize,
			ContentType: "application/octet-stream",
		})
		if err != nil {
			return store.Object{}, wrap(err, s.bucket)
		}
		return store.Object{Key: key, Size: info.Size, Modified: modified(info.LastModified)}, nil
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		info, err := s.client.PutObject(ctx, s.bucket, s.object(key), bytes.NewReader(head[:n]), int64(n), minio.PutObjectOptions{
			ContentType: "application/octet-stream",
		})
		if err != nil {
			return store.Object{}, wrap(err, s.bucket)
		}
		return store.Object{Key: key, Size: info.Size, Modified: modified(info.LastModified)}, nil
	default:
		return store.Object{}, err // the source failed
	}
}

// Get opens the object as a stream.
func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, store.Object{}, err
	}
	obj, err := s.client.GetObject(ctx, s.bucket, s.object(key), minio.GetObjectOptions{})
	if err != nil {
		return nil, store.Object{}, wrap(err, s.bucket)
	}
	// GetObject is lazy: Stat sends the request and surfaces a missing key.
	info, err := obj.Stat()
	if err != nil {
		obj.Close()
		return nil, store.Object{}, wrap(err, s.bucket)
	}
	return &reader{obj: obj, bucket: s.bucket}, store.Object{Key: key, Size: info.Size, Modified: info.LastModified.UTC()}, nil
}

// reader maps the errors of an object stream.
type reader struct {
	obj    *minio.Object
	bucket string
}

func (r *reader) Read(p []byte) (int, error) {
	n, err := r.obj.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = wrap(err, r.bucket)
	}
	return n, err
}

func (r *reader) Close() error { return r.obj.Close() }

// Stat asks for the object's size and modification time.
func (s *Store) Stat(ctx context.Context, key string) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	info, err := s.client.StatObject(ctx, s.bucket, s.object(key), minio.StatObjectOptions{})
	if err != nil {
		return store.Object{}, wrap(err, s.bucket)
	}
	return store.Object{Key: key, Size: info.Size, Modified: info.LastModified.UTC()}, nil
}

// Delete removes the object.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := store.ValidateKey(key); err != nil {
		return err
	}
	return wrap(s.client.RemoveObject(ctx, s.bucket, s.object(key), minio.RemoveObjectOptions{}), s.bucket)
}

// DeletePrefix removes every object below prefix with batched delete
// requests, and aborts the pending multipart uploads below it.
func (s *Store) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	if prefix == "" {
		return 0, fmt.Errorf("%w: refusing to delete the whole storage", store.ErrInvalidKey)
	}
	if err := store.ValidateKey(prefix); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		listed  int
		listErr error
	)
	objects := make(chan minio.ObjectInfo)
	go func() {
		defer close(objects)
		opts := minio.ListObjectsOptions{Prefix: s.object(prefix) + "/", Recursive: true}
		for obj := range s.client.ListObjects(ctx, s.bucket, opts) {
			if obj.Err != nil {
				listErr = obj.Err
				return
			}
			select {
			case objects <- obj:
				listed++
			case <-ctx.Done():
				return
			}
		}
	}()
	// The result channel is closed after the listing goroutine has closed
	// objects, so listed and listErr are safe to read once it is drained.
	failed := 0
	var removeErr error
	for result := range s.client.RemoveObjects(ctx, s.bucket, objects, minio.RemoveObjectsOptions{}) {
		if result.Err != nil {
			failed++
			if removeErr == nil {
				removeErr = fmt.Errorf("delete %s: %w", result.ObjectName, wrap(result.Err, s.bucket))
			}
		}
	}
	switch {
	case ctx.Err() != nil:
		return listed - failed, ctx.Err()
	case listErr != nil:
		return listed - failed, wrap(listErr, s.bucket)
	case removeErr != nil:
		return listed - failed, removeErr
	}
	// An upload whose writer died, or could not reach the server to abort
	// it, is invisible to listings but keeps its parts: it goes with the
	// directory it was meant for.
	_, err := s.abortUploads(ctx, s.object(prefix)+"/", time.Time{})
	return listed - failed, err
}

// SweepUploads aborts the multipart uploads below the store's prefix that
// were started before olderThan ago, and returns how many it aborted: the
// uploads of writers that died. A server that cannot list uploads, or
// credentials that may not, leave nothing to sweep.
func (s *Store) SweepUploads(ctx context.Context, olderThan time.Duration) (int, error) {
	full := s.prefix
	if full != "" {
		full += "/"
	}
	return s.abortUploads(ctx, full, time.Now().Add(-olderThan))
}

// abortUploads aborts the pending multipart uploads of the keys below
// prefix (a full object name prefix); with a non-zero cutoff only those
// initiated before it.
func (s *Store) abortUploads(ctx context.Context, prefix string, cutoff time.Time) (int, error) {
	core := minio.Core{Client: s.client}
	aborted := 0
	for upload := range s.client.ListIncompleteUploads(ctx, s.bucket, prefix, true) {
		if upload.Err != nil {
			err := wrap(upload.Err, s.bucket)
			if resp, ok := errors.AsType[minio.ErrorResponse](upload.Err); (ok && resp.Code == "NotImplemented") || errors.Is(err, store.ErrUnauthorized) {
				// A server without the call, or credentials without
				// s3:ListBucketMultipartUploads: nothing kbo can sweep.
				return aborted, nil
			}
			return aborted, fmt.Errorf("list pending uploads: %w", err)
		}
		if !strings.HasPrefix(upload.Key, prefix) || (!cutoff.IsZero() && !upload.Initiated.Before(cutoff)) {
			continue
		}
		if err := core.AbortMultipartUpload(ctx, s.bucket, upload.Key, upload.UploadID); err != nil {
			if resp, ok := errors.AsType[minio.ErrorResponse](err); ok && resp.Code == "NoSuchUpload" {
				continue // finished or aborted meanwhile
			}
			return aborted, fmt.Errorf("abort the pending upload of %s: %w", upload.Key, wrap(err, s.bucket))
		}
		aborted++
	}
	return aborted, nil
}

// List returns one level below prefix.
func (s *Store) List(ctx context.Context, prefix string) (store.Listing, error) {
	if err := store.ValidatePrefix(prefix); err != nil {
		return store.Listing{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	full := s.object(prefix)
	if full != "" {
		full += "/"
	}
	strip := ""
	if s.prefix != "" {
		strip = s.prefix + "/"
	}
	var out store.Listing
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: full}) {
		if obj.Err != nil {
			return store.Listing{}, wrap(obj.Err, s.bucket)
		}
		key := strings.TrimPrefix(obj.Key, strip)
		if dir, ok := strings.CutSuffix(key, "/"); ok {
			if store.ValidateKey(dir) == nil {
				out.Prefixes = append(out.Prefixes, dir)
			}
			continue
		}
		if store.ValidateKey(key) != nil {
			continue // not an object of kbo
		}
		out.Objects = append(out.Objects, store.Object{Key: key, Size: obj.Size, Modified: obj.LastModified.UTC()})
	}
	return out, nil
}

func modified(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

// wrap maps the errors of the S3 client to the store's errors.
func wrap(err error, bucket string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if resp, ok := errors.AsType[minio.ErrorResponse](err); ok {
		switch resp.Code {
		case minio.NoSuchKey, "NotFound":
			return fmt.Errorf("%w: %s", store.ErrNotFound, resp.Message)
		case minio.NoSuchBucket:
			return fmt.Errorf("%w: bucket %q does not exist", store.ErrUnavailable, bucket)
		case minio.AccessDenied, "InvalidAccessKeyId", "SignatureDoesNotMatch", "InvalidToken", "ExpiredToken",
			"AuthorizationHeaderMalformed", "InvalidSecurity", "Forbidden", "Unauthorized":
			return fmt.Errorf("%w: %s (%s)", store.ErrUnauthorized, resp.Message, resp.Code)
		case "SlowDown", "ServiceUnavailable", "InternalError", "RequestTimeout":
			return fmt.Errorf("%w: %s (%s)", store.ErrUnavailable, resp.Message, resp.Code)
		}
		switch resp.StatusCode {
		case http.StatusNotFound:
			return fmt.Errorf("%w: %w", store.ErrNotFound, err)
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("%w: %w", store.ErrUnauthorized, err)
		}
		return err
	}
	var netErr net.Error
	var urlErr *url.Error
	if errors.As(err, &urlErr) || errors.As(err, &netErr) {
		return fmt.Errorf("%w: %w", store.ErrUnavailable, err)
	}
	return err
}
