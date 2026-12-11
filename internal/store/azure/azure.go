// Package azure implements store.Store on a container of Azure Blob
// Storage. Objects are block blobs. A stream is uploaded in blocks that
// become the blob only when the list of blocks is committed, so a failed or
// cancelled upload leaves no blob behind and an existing blob unchanged.
package azure

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"

	"github.com/Shavell/kbo/internal/store"
)

const (
	// DefaultBlockSize is the size of the blocks of an upload. A stream
	// that ends within the first block is sent as one request.
	DefaultBlockSize = 8 << 20
	// minBlockSize is the smallest block size accepted here; the service
	// takes smaller blocks, but 50,000 blocks of it must hold a chunk.
	minBlockSize = 1 << 20
	// uploadConcurrency is how many blocks of one upload are sent at the
	// same time. An upload holds that many blocks in memory.
	uploadConcurrency = 2
	// deleteConcurrency is how many blobs DeletePrefix removes at a time.
	deleteConcurrency = 8
	// readRetries is how often a broken download is resumed.
	readRetries = 3
	// defaultTryTimeout bounds one request. The body of a download is read
	// within it too: a download that takes longer, such as one that a
	// bandwidth limit slows down, breaks off and is resumed where it broke
	// off (readRetries).
	defaultTryTimeout = 5 * time.Minute
)

// Config describes the container and how to reach it.
type Config struct {
	// Account is the name of the storage account.
	Account string
	// Container must exist.
	Container string
	// Endpoint is the URL of the account's Blob service,
	// "https://<account>.blob.core.windows.net" when empty.
	Endpoint string
	// Prefix is prepended to every key, for example "clusters/production".
	Prefix string
	// AccountKey is a shared key of the account (base64), SASToken a
	// shared access signature ("sv=…&sig=…"). Exactly one is set.
	AccountKey string
	SASToken   string
	// BlockSize of uploads; DefaultBlockSize when 0.
	BlockSize int64

	// tryTimeout bounds one request, the reading of its body included;
	// defaultTryTimeout when 0. Tests shorten it.
	tryTimeout time.Duration
}

// Store stores objects in a container.
type Store struct {
	client    *container.Client
	container string
	prefix    string
	blockSize int64
}

var _ store.Store = (*Store)(nil)

// New returns a store for the container. It does not contact the service;
// use store.Probe to find out whether the container can be used.
func New(cfg Config) (*Store, error) {
	if cfg.Account == "" {
		return nil, errors.New("the Azure storage account is not set")
	}
	if cfg.Container == "" {
		return nil, errors.New("the Azure container is not set")
	}
	if err := store.ValidatePrefix(cfg.Prefix); err != nil {
		return nil, fmt.Errorf("the Azure prefix: %w", err)
	}
	if cfg.BlockSize == 0 {
		cfg.BlockSize = DefaultBlockSize
	}
	if cfg.BlockSize < minBlockSize {
		return nil, fmt.Errorf("the Azure block size %d is below the minimum of %d bytes", cfg.BlockSize, minBlockSize)
	}
	containerURL, err := ContainerURL(cfg.Endpoint, cfg.Account, cfg.Container)
	if err != nil {
		return nil, err
	}
	opts := &container.ClientOptions{ClientOptions: azcore.ClientOptions{
		// Three retries take about 15 s: well within the gateway's probe.
		Retry: policy.RetryOptions{
			MaxRetries:    3,
			TryTimeout:    cmp.Or(cfg.tryTimeout, defaultTryTimeout),
			RetryDelay:    time.Second,
			MaxRetryDelay: 15 * time.Second,
		},
		Transport: &http.Client{Transport: newTransport()},
	}}
	var client *container.Client
	switch {
	case cfg.AccountKey != "" && cfg.SASToken != "":
		return nil, errors.New("give either a shared key or a SAS token for Azure, not both")
	case cfg.AccountKey != "":
		if _, err := base64.StdEncoding.DecodeString(cfg.AccountKey); err != nil {
			return nil, errors.New("the Azure shared key is not base64") // never the key itself
		}
		cred, err := container.NewSharedKeyCredential(cfg.Account, cfg.AccountKey)
		if err != nil {
			return nil, errors.New("the Azure shared key is not usable")
		}
		if client, err = container.NewClientWithSharedKeyCredential(containerURL, cred, opts); err != nil {
			return nil, fmt.Errorf("the Azure client: %w", err)
		}
	case cfg.SASToken != "":
		sas, err := ParseSASToken(cfg.SASToken)
		if err != nil {
			return nil, err
		}
		if client, err = container.NewClientWithNoCredential(containerURL+"?"+sas, opts); err != nil {
			return nil, fmt.Errorf("the Azure client: %w", redact(err))
		}
	default:
		return nil, errors.New("no Azure credentials: give a shared key or a SAS token")
	}
	return &Store{client: client, container: cfg.Container, prefix: cfg.Prefix, blockSize: cfg.BlockSize}, nil
}

// ContainerURL returns the URL of a container: below endpoint, or below the
// account's default endpoint when endpoint is empty.
func ContainerURL(endpoint, account, containerName string) (string, error) {
	if endpoint == "" {
		endpoint = "https://" + account + ".blob.core.windows.net"
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("the Azure endpoint: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("the Azure endpoint %q: want http(s)://host[:port][/path]", endpoint)
	}
	return strings.TrimSuffix(u.String(), "/") + "/" + url.PathEscape(containerName), nil
}

// ParseSASToken checks a shared access signature and returns it without a
// leading "?". The error never contains the token.
func ParseSASToken(token string) (string, error) {
	token = strings.TrimPrefix(strings.TrimSpace(token), "?")
	values, err := url.ParseQuery(token)
	if err != nil || values.Get("sig") == "" || values.Get("sv") == "" {
		return "", errors.New(`the Azure SAS token: want a query string with "sv" and "sig", as the portal or the CLI print it`)
	}
	return token, nil
}

func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		ExpectContinueTimeout: 10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   16,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
}

// blob returns the name of an object's blob.
func (s *Store) blob(key string) string { return store.Join(s.prefix, key) }

// Put uploads the stream in blocks and commits them; a stream that ends
// within the first block is sent as one request. A stream or a context
// that fails before the commit leaves the blob as it was: blocks that were
// never committed are invisible and dropped by the service after a week.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	counted := &countingReader{r: r}
	resp, err := s.client.NewBlockBlobClient(s.blob(key)).UploadStream(ctx, counted, &blockblob.UploadStreamOptions{
		BlockSize:   s.blockSize,
		Concurrency: uploadConcurrency,
		HTTPHeaders: &blob.HTTPHeaders{BlobContentType: new("application/octet-stream")},
	})
	if err != nil {
		if counted.err != nil && errors.Is(err, counted.err) {
			return store.Object{}, err // the source failed
		}
		return store.Object{}, s.wrap(err)
	}
	return store.Object{Key: key, Size: counted.n, Modified: modified(resp.LastModified)}, nil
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

// Get opens the object as a stream. A broken download is resumed where it
// stopped, from the same version of the blob.
func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, store.Object{}, err
	}
	resp, err := s.client.NewBlobClient(s.blob(key)).DownloadStream(ctx, nil)
	if err != nil {
		return nil, store.Object{}, s.wrap(err)
	}
	obj := store.Object{Key: key, Modified: modified(resp.LastModified)}
	if resp.ContentLength != nil {
		obj.Size = *resp.ContentLength
	}
	body := resp.NewRetryReader(ctx, &blob.RetryReaderOptions{MaxRetries: readRetries})
	return &reader{body: body, store: s}, obj, nil
}

// reader maps the errors of a download.
type reader struct {
	body  io.ReadCloser
	store *Store
}

func (r *reader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = r.store.wrap(err)
	}
	return n, err
}

func (r *reader) Close() error { return r.body.Close() }

// Stat asks for the blob's size and modification time.
func (s *Store) Stat(ctx context.Context, key string) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	props, err := s.client.NewBlobClient(s.blob(key)).GetProperties(ctx, nil)
	if err != nil {
		return store.Object{}, s.wrap(err)
	}
	obj := store.Object{Key: key, Modified: modified(props.LastModified)}
	if props.ContentLength != nil {
		obj.Size = *props.ContentLength
	}
	return obj, nil
}

// Delete removes the blob and its snapshots.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := store.ValidateKey(key); err != nil {
		return err
	}
	return s.delete(ctx, s.blob(key))
}

func (s *Store) delete(ctx context.Context, name string) error {
	_, err := s.client.NewBlobClient(name).Delete(ctx, &blob.DeleteOptions{DeleteSnapshots: new(blob.DeleteSnapshotsOptionTypeInclude)})
	if err = s.wrap(err); errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// DeletePrefix lists the blobs below prefix and removes them, several at a
// time.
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
	full := s.blob(prefix) + "/"
	pager := s.client.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{Prefix: &full})
list:
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			fail(s.wrap(err))
			break
		}
		for _, item := range page.Segment.BlobItems {
			if item.Name == nil {
				continue
			}
			select {
			case names <- *item.Name:
			case <-ctx.Done():
				break list
			}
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
	full := s.blob(prefix)
	if full != "" {
		full += "/"
	}
	strip := ""
	if s.prefix != "" {
		strip = s.prefix + "/"
	}
	var out store.Listing
	pager := s.client.NewListBlobsHierarchyPager("/", &container.ListBlobsHierarchyOptions{Prefix: &full})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return store.Listing{}, s.wrap(err)
		}
		for _, p := range page.Segment.BlobPrefixes {
			if p.Name == nil {
				continue
			}
			if dir, ok := strings.CutSuffix(strings.TrimPrefix(*p.Name, strip), "/"); ok && store.ValidateKey(dir) == nil {
				out.Prefixes = append(out.Prefixes, dir)
			}
		}
		for _, item := range page.Segment.BlobItems {
			if item.Name == nil {
				continue
			}
			key := strings.TrimPrefix(*item.Name, strip)
			if store.ValidateKey(key) != nil {
				continue // not an object of kbo
			}
			obj := store.Object{Key: key}
			if p := item.Properties; p != nil {
				if p.ContentLength != nil {
					obj.Size = *p.ContentLength
				}
				obj.Modified = modified(p.LastModified)
			}
			out.Objects = append(out.Objects, obj)
		}
	}
	slices.Sort(out.Prefixes)
	out.Prefixes = slices.Compact(out.Prefixes)
	slices.SortFunc(out.Objects, func(a, b store.Object) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

func modified(t *time.Time) time.Time {
	if t == nil || t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

// wrap maps the errors of the client to the store's errors. Its messages
// are short and never carry the request's query, which may hold a SAS
// token.
func (s *Store) wrap(err error) error { return wrap(err, s.container) }

func wrap(err error, containerName string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return redact(err)
	}
	if resp, ok := errors.AsType[*azcore.ResponseError](err); ok {
		code := resp.ErrorCode
		message := fmt.Sprintf("%s (HTTP %d)", code, resp.StatusCode)
		if code == "" {
			message = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		switch code {
		case "BlobNotFound":
			return fmt.Errorf("%w: %s", store.ErrNotFound, message)
		case "ContainerNotFound", "ContainerBeingDeleted", "ContainerDisabled", "ResourceNotFound", "AccountIsDisabled":
			return fmt.Errorf("%w: container %q: %s", store.ErrUnavailable, containerName, message)
		case "AuthenticationFailed", "AuthorizationFailure", "AuthorizationPermissionMismatch",
			"AuthorizationResourceTypeMismatch", "AuthorizationServiceMismatch", "AuthorizationSourceIPMismatch",
			"AuthorizationProtocolMismatch", "InsufficientAccountPermissions", "NoAuthenticationInformation", "InvalidAuthenticationInfo":
			return fmt.Errorf("%w: %s", store.ErrUnauthorized, message)
		case "ServerBusy", "InternalError", "OperationTimedOut":
			return fmt.Errorf("%w: %s", store.ErrUnavailable, message)
		}
		switch {
		case resp.StatusCode == http.StatusNotFound:
			return fmt.Errorf("%w: %s", store.ErrNotFound, message)
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return fmt.Errorf("%w: %s", store.ErrUnauthorized, message)
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			return fmt.Errorf("%w: %s", store.ErrUnavailable, message)
		}
		return fmt.Errorf("the Azure Blob service answered %s", message)
	}
	var netErr net.Error
	var urlErr *url.Error
	if errors.As(err, &urlErr) || errors.As(err, &netErr) {
		return fmt.Errorf("%w: %w", store.ErrUnavailable, redact(err))
	}
	return redact(err)
}

// sasSignature matches the signature of a SAS token in a message.
var sasSignature = regexp.MustCompile(`(?i)\bsig=[^&\s"']*`)

// redact removes the signature of a SAS token from err's message: the
// client puts request URLs into its errors, and their query holds the
// token. The error it returns instead wraps the cause of the url.Error,
// which has no URL.
func redact(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	clean := sasSignature.ReplaceAllString(msg, "sig=REDACTED")
	if clean == msg {
		return err
	}
	cause := err
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		cause = urlErr.Err
	}
	return &redactedError{msg: clean, err: cause}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }
