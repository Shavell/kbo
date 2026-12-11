package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Shavell/kbo/internal/limit"
	"github.com/Shavell/kbo/internal/store"
)

// Client talks to a storage gateway. It implements store.Store, so agents
// and the operator use a gateway exactly like a storage they reach directly.
type Client struct {
	base  string
	token string
	hc    *http.Client
	limit *limit.Limiter
}

var _ store.Store = (*Client)(nil)

// Option changes how a Client reaches its gateway.
type Option func(*clientOptions)

type clientOptions struct {
	dialAddress string
	limit       *limit.Limiter
}

// DialAddress makes the client connect to address ("host:port") instead of
// the host of its URL. The certificate is still checked against the URL's
// host name: the operator uses it to ask a gateway pod for its status at
// the pod's address while the Service has no ready endpoint.
func DialAddress(address string) Option {
	return func(o *clientOptions) { o.dialAddress = address }
}

// WithLimit lets the bodies of the client's uploads (Put) and downloads
// (Get) pass at the rate of l, which other clients may share; nil does
// not limit. Requests without an object body are not limited.
func WithLimit(l *limit.Limiter) Option {
	return func(o *clientOptions) { o.limit = l }
}

// NewClient returns a client for the gateway at baseURL (for example
// "https://kbo-gateway-s3.kbo-system.svc:8443") that authenticates with
// token. caPEM holds the certificate the gateway serves; it is the only
// certificate the client trusts. caPEM may be empty for an http:// URL.
func NewClient(baseURL, token string, caPEM []byte, opts ...Option) (*Client, error) {
	base, err := baseURLOf(baseURL)
	if err != nil {
		return nil, err
	}
	var o clientOptions
	for _, opt := range opts {
		opt(&o)
	}
	dial := (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	if o.dialAddress != "" {
		next := dial
		dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return next(ctx, network, o.dialAddress)
		}
	}
	transport := &http.Transport{
		DialContext:           dial,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 10 * time.Second,
		// A PUT is answered when the storage has committed the object,
		// which can take a while after the last byte was sent.
		ResponseHeaderTimeout: 15 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   4,
		WriteBufferSize:       256 << 10,
		ReadBufferSize:        256 << 10,
	}
	if strings.HasPrefix(base, "https://") {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("gateway certificate: no PEM certificate found")
		}
		// A custom TLS configuration keeps the transport on HTTP/1.1: every
		// transfer gets a connection of its own and the kernel's flow control.
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13}
	}
	return &Client{
		base:  base,
		token: token,
		hc:    &http.Client{Transport: transport},
		limit: o.limit,
	}, nil
}

// baseURLOf checks the URL of a gateway and returns the base that the
// protocol's paths are appended to: its scheme, host and path, without a
// trailing slash.
func baseURLOf(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("gateway URL: %w", err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("gateway URL %q: want http(s)://host[:port]", raw)
	}
	return strings.TrimSuffix(u.Scheme+"://"+u.Host+u.Path, "/"), nil
}

// Close releases the client's idle connections.
func (c *Client) Close() { c.hc.CloseIdleConnections() }

// Put streams r to the gateway. The SHA-256 of the stream travels as a
// trailer; the gateway commits the object only when it received the same
// bytes, and its answer is compared once more here. With a limit, r is
// read a piece at a time at the limit's rate, and each piece is sent as
// soon as it is read.
func (c *Client) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	req, err := c.request(ctx, http.MethodPut, PathObjects+key)
	if err != nil {
		return store.Object{}, err
	}
	body := &hashingBody{r: c.limit.Reader(ctx, r), hash: sha256.New(), req: req}
	req.Body = body
	req.ContentLength = -1
	req.Trailer = http.Header{TrailerSHA256: nil}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Expect", "100-continue")

	resp, err := c.hc.Do(req)
	if err != nil {
		if body.err != nil {
			return store.Object{}, body.err // the source failed, not the gateway
		}
		return store.Object{}, transportError(err)
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return store.Object{}, responseError(resp)
	}
	var result PutResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return store.Object{}, fmt.Errorf("gateway answer: %w", err)
	}
	if err := checkStored(result, body.n, hex.EncodeToString(body.hash.Sum(nil))); err != nil {
		return store.Object{}, err
	}
	return store.Object{Key: key, Size: result.Size, Modified: result.Modified}, nil
}

// checkStored compares what the gateway answers it stored with what was
// sent: size bytes with the hex-encoded SHA-256 sum.
func checkStored(result PutResult, size int64, sum string) error {
	if !strings.EqualFold(result.SHA256, sum) || result.Size != size {
		return fmt.Errorf("the gateway stored %d bytes with SHA-256 %s, sent %d bytes with %s",
			result.Size, result.SHA256, size, sum)
	}
	return nil
}

// Get opens the object as a stream. With a limit, the stream is read a
// piece at a time at the limit's rate.
func (c *Client) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, store.Object{}, err
	}
	req, err := c.request(ctx, http.MethodGet, PathObjects+key)
	if err != nil {
		return nil, store.Object{}, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, store.Object{}, transportError(err)
	}
	if resp.StatusCode != http.StatusOK {
		defer drain(resp)
		return nil, store.Object{}, responseError(resp)
	}
	return c.limit.ReadCloser(ctx, resp.Body), objectOf(key, resp), nil
}

// Stat asks for the object's size and modification time.
func (c *Client) Stat(ctx context.Context, key string) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	req, err := c.request(ctx, http.MethodHead, PathObjects+key)
	if err != nil {
		return store.Object{}, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return store.Object{}, transportError(err)
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return store.Object{}, responseError(resp)
	}
	return objectOf(key, resp), nil
}

// Delete removes the object.
func (c *Client) Delete(ctx context.Context, key string) error {
	if err := store.ValidateKey(key); err != nil {
		return err
	}
	req, err := c.request(ctx, http.MethodDelete, PathObjects+key)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return transportError(err)
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}
	return nil
}

// DeletePrefix removes everything below prefix.
func (c *Client) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	if prefix == "" {
		return 0, fmt.Errorf("%w: refusing to delete the whole storage", store.ErrInvalidKey)
	}
	if err := store.ValidateKey(prefix); err != nil {
		return 0, err
	}
	var result DeleteResult
	if err := c.json(ctx, http.MethodDelete, PathTree+prefix, &result); err != nil {
		return 0, err
	}
	return result.Deleted, nil
}

// List returns one level below prefix.
func (c *Client) List(ctx context.Context, prefix string) (store.Listing, error) {
	if err := store.ValidatePrefix(prefix); err != nil {
		return store.Listing{}, err
	}
	var listing store.Listing
	if err := c.json(ctx, http.MethodGet, PathList+prefix, &listing); err != nil {
		return store.Listing{}, err
	}
	if len(listing.Objects) == 0 {
		listing.Objects = nil
	}
	if len(listing.Prefixes) == 0 {
		listing.Prefixes = nil
	}
	return listing, nil
}

// WaitReady waits until the gateway answers that its storage is ready,
// asking every interval, at most for timeout. A gateway restarts with every
// change of its storage and with every new version of kbo, and an agent
// that starts meanwhile would otherwise fail on its first request. The
// error after the timeout says what the last attempt got.
func (c *Client) WaitReady(ctx context.Context, timeout, interval time.Duration) error {
	return pollReady(ctx, timeout, interval, c.ready)
}

// pollReady calls ready every interval until it succeeds, at most for
// timeout, and then returns the error of its last call.
func pollReady(ctx context.Context, timeout, interval time.Duration, ready func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		err := ready(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the storage gateway is not ready after %s: %w", timeout, err)
		case <-time.After(interval):
		}
	}
}

func (c *Client) ready(ctx context.Context) error {
	req, err := c.request(ctx, http.MethodGet, PathReadyz)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return transportError(err)
	}
	drain(resp)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: gateway: %s", store.ErrUnavailable, resp.Status)
	}
	return nil
}

// Status returns the result of the gateway's last probe of its storage.
// It needs a token with admin access and no prefix.
func (c *Client) Status(ctx context.Context) (Readiness, error) {
	var r Readiness
	err := c.json(ctx, http.MethodGet, PathStatus, &r)
	return r, err
}

func (c *Client) request(ctx context.Context, method, path string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return req, nil
}

// json sends a request without a body and decodes the JSON answer into out.
func (c *Client) json(ctx context.Context, method, path string, out any) error {
	req, err := c.request(ctx, method, path)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return transportError(err)
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out); err != nil {
		return fmt.Errorf("gateway answer: %w", err)
	}
	return nil
}

// hashingBody is the body of a PUT: it hashes what it hands to the
// transport and sets the trailer when the source is exhausted.
type hashingBody struct {
	r    io.Reader
	hash hash.Hash
	req  *http.Request
	n    int64
	err  error
}

func (b *hashingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.hash.Write(p[:n])
	b.n += int64(n)
	switch {
	case err == io.EOF:
		b.req.Trailer.Set(TrailerSHA256, hex.EncodeToString(b.hash.Sum(nil)))
	case err != nil:
		b.err = err
	}
	return n, err
}

func (b *hashingBody) Close() error { return nil }

func objectOf(key string, resp *http.Response) store.Object {
	obj := store.Object{Key: key, Size: resp.ContentLength}
	if t, err := time.Parse(time.RFC3339Nano, resp.Header.Get(HeaderModified)); err == nil {
		obj.Modified = t
	}
	return obj
}

// drain reads what is left of a response so its connection can be reused.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

// transportError turns a failed round trip into ErrUnavailable, unless the
// caller's context ended.
func transportError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: gateway: %w", store.ErrUnavailable, err)
}

// responseError maps an error response to the store's errors.
func responseError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return errorOf(resp.StatusCode, resp.Status, data)
}
