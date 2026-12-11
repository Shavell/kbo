// Package sftp implements store.Store on a directory of an SFTP server.
// Objects are files; a key is the file's path below the directory. A file
// is written under a temporary name and renamed into place when it is
// complete, so readers never see a partial object. The server's host key
// is always checked against the pinned known hosts.
package sftp

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"net"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sftpclient "github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/Shavell/kbo/internal/store"
)

const (
	// DefaultPort is the port of the SSH service.
	DefaultPort = 22

	dirMode  = 0o750
	fileMode = 0o640

	// tempMarker is part of the name of a file that is still being written.
	// "~" is not allowed in keys, so a temporary file can never collide
	// with an object and is never listed.
	tempMarker = "~"
	tempSuffix = ".tmp"

	// copyBufferSize is the size of the writes of an upload; the client
	// sends them as concurrent requests.
	copyBufferSize = 1 << 20
	// readBufferSize is the size of the reads of a download.
	readBufferSize = 256 << 10

	dialTimeout      = 15 * time.Second
	handshakeTimeout = 30 * time.Second
	// keepAliveInterval and keepAliveTimeout: a connection whose server
	// stops answering is closed, so that no call waits on it forever.
	keepAliveInterval = 20 * time.Second
	keepAliveTimeout  = 15 * time.Second

	// Extensions of OpenSSH's SFTP server.
	extPosixRename = "posix-rename@openssh.com"
	extFsync       = "fsync@openssh.com"
)

// Config describes the server, the directory and the login.
type Config struct {
	// Host and Port of the server; Port is DefaultPort when 0.
	Host string
	Port int
	// Path is the directory that holds the backups, absolute or relative
	// to the login directory. It must exist.
	Path string
	// Prefix is a path below Path under which every key is stored.
	Prefix string
	// User to log in as, with a password, a private key or both.
	User       string
	Password   string
	PrivateKey []byte
	// KnownHosts pins the server's host key (see ParseKnownHosts).
	KnownHosts string
}

// Store stores objects as files below a directory of an SFTP server. It
// keeps one connection, opens it on first use and opens a new one when
// it broke.
type Store struct {
	addr   string
	config *ssh.ClientConfig
	root   string // the configured directory
	base   string // root and prefix: the directory of the keys

	mu   sync.Mutex
	conn *conn
}

var _ store.Store = (*Store)(nil)

// New returns a store for the directory. It does not contact the server;
// use store.Probe to find out whether the directory can be used.
func New(cfg Config) (*Store, error) {
	if cfg.Host == "" {
		return nil, errors.New("SFTP host is not set")
	}
	if cfg.Port == 0 {
		cfg.Port = DefaultPort
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("SFTP port %d is out of range", cfg.Port)
	}
	if cfg.Path == "" {
		return nil, errors.New("SFTP path is not set")
	}
	if cfg.User == "" {
		return nil, errors.New("SFTP user is not set")
	}
	if err := store.ValidatePrefix(cfg.Prefix); err != nil {
		return nil, fmt.Errorf("SFTP prefix: %w", err)
	}
	addr := Address(cfg.Host, cfg.Port)
	known, err := ParseKnownHosts(cfg.KnownHosts)
	if err != nil {
		return nil, fmt.Errorf("SFTP: %w", err)
	}
	algorithms, err := known.HostKeyAlgorithms(addr)
	if err != nil {
		return nil, fmt.Errorf("SFTP: %w", err)
	}
	auth, err := authMethods(cfg.Password, cfg.PrivateKey)
	if err != nil {
		return nil, err
	}
	return &Store{
		addr: addr,
		config: &ssh.ClientConfig{
			User:              cfg.User,
			Auth:              auth,
			HostKeyCallback:   known.HostKeyCallback(),
			HostKeyAlgorithms: algorithms,
			Timeout:           dialTimeout,
		},
		root: path.Clean(cfg.Path),
		base: path.Join(cfg.Path, cfg.Prefix),
	}, nil
}

// authMethods returns the login methods: the key first, then the password.
func authMethods(password string, privateKey []byte) ([]ssh.AuthMethod, error) {
	var methods []ssh.AuthMethod
	if len(privateKey) > 0 {
		signer, err := ParsePrivateKey(privateKey)
		if err != nil {
			return nil, err
		}
		methods = append(methods, ssh.PublicKeys(signer))
	}
	if password != "" {
		methods = append(methods, ssh.Password(password))
	}
	if len(methods) == 0 {
		return nil, errors.New("SFTP credentials are not set: a password or a private key")
	}
	return methods, nil
}

// ParsePrivateKey parses a private key without a passphrase. The error
// never contains the key.
func ParsePrivateKey(data []byte) (ssh.Signer, error) {
	signer, err := ssh.ParsePrivateKey(data)
	if err == nil {
		return signer, nil
	}
	if _, encrypted := errors.AsType[*ssh.PassphraseMissingError](err); encrypted {
		return nil, errors.New("SFTP private key: it is protected by a passphrase; store it without one")
	}
	return nil, errors.New("SFTP private key: not a private key in OpenSSH or PEM format")
}

// conn is a connection to the server.
type conn struct {
	ssh     *ssh.Client
	sftp    *sftpclient.Client
	done    chan struct{} // closed when the connection ended
	closing atomic.Bool   // set by close, before done is closed
}

func (c *conn) closed() bool {
	if c.closing.Load() {
		return true
	}
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// broken reports whether err comes from a connection that is gone.
func (c *conn) broken(err error) bool {
	if err == nil {
		return false
	}
	if c.closed() || errors.Is(err, sftpclient.ErrSSHFxConnectionLost) {
		return true
	}
	_, isNetErr := errors.AsType[net.Error](err)
	return isNetErr
}

// lost reports whether a request failed because the connection is gone.
// A request on a connection the server just dropped fails with the
// transport's EOF before the connection's end is noticed, so an EOF
// counts as lost once the connection ends, which is soon after.
func (c *conn) lost(err error) bool {
	if c.broken(err) {
		return true
	}
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	select {
	case <-c.done:
		return true
	case <-time.After(lostWait):
		return false
	}
}

// lostWait is how long lost waits for the connection's end after an EOF;
// a variable for the tests.
var lostWait = 2 * time.Second

func (c *conn) close() {
	c.closing.Store(true)
	_ = c.ssh.Close()
}

// keepAlive asks the server for an answer now and then and closes the
// connection when none comes.
func (c *conn) keepAlive() {
	ticker := time.NewTicker(keepAliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
		}
		reply := make(chan error, 1)
		go func() {
			_, _, err := c.ssh.SendRequest("keepalive@openssh.com", true, nil)
			reply <- err
		}()
		timer := time.NewTimer(keepAliveTimeout)
		select {
		case err := <-reply:
			timer.Stop()
			if err != nil {
				c.close()
				return
			}
		case <-timer.C:
			c.close()
			return
		case <-c.done:
			timer.Stop()
			return
		}
	}
}

// client returns the open connection or opens one.
func (s *Store) client(ctx context.Context) (*conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil && !s.conn.closed() {
		return s.conn, nil
	}
	s.conn = nil
	c, err := s.dial(ctx)
	if err != nil {
		return nil, err
	}
	s.conn = c
	return c, nil
}

// dial connects, logs in, starts the SFTP session and checks the
// configured directory.
func (s *Store) dial(ctx context.Context) (*conn, error) {
	dialer := net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	nc, err := dialer.DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return nil, wrap(err)
	}
	// Neither the handshake nor the start of the session may hang.
	deadline := time.Now().Add(handshakeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = nc.SetDeadline(deadline)
	sc, chans, reqs, err := ssh.NewClientConn(nc, s.addr, s.config)
	if err != nil {
		return nil, wrapHandshake(err, s.addr)
	}
	client := ssh.NewClient(sc, chans, reqs)
	files, err := sftpclient.NewClient(client,
		sftpclient.UseConcurrentWrites(true),
		sftpclient.UseConcurrentReads(true),
	)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("%w: %s: no SFTP service: %w", store.ErrUnavailable, s.addr, err)
	}
	info, err := files.Stat(s.root)
	_ = nc.SetDeadline(time.Time{})
	switch {
	case errors.Is(err, os.ErrNotExist):
		client.Close()
		return nil, fmt.Errorf("%w: the directory %q does not exist on %s", store.ErrUnavailable, s.root, s.addr)
	case err != nil:
		client.Close()
		return nil, wrap(err)
	case !info.IsDir():
		client.Close()
		return nil, fmt.Errorf("%w: %q on %s is not a directory", store.ErrUnavailable, s.root, s.addr)
	}
	c := &conn{ssh: client, sftp: files, done: make(chan struct{})}
	go func() {
		_ = client.Wait()
		close(c.done)
	}()
	go c.keepAlive()
	return c, nil
}

// do runs an operation that may be repeated; when the connection broke, it
// runs it once more on a new one.
func (s *Store) do(ctx context.Context, op func(*sftpclient.Client) error) error {
	for attempt := 0; ; attempt++ {
		c, err := s.client(ctx)
		if err != nil {
			return err
		}
		err = op(c.sftp)
		if !c.lost(err) {
			return wrap(err)
		}
		c.close()
		if attempt > 0 || ctx.Err() != nil {
			return fmt.Errorf("%w: %s: the connection broke: %w", store.ErrUnavailable, s.addr, err)
		}
	}
}

// Close closes the connection.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		s.conn.close()
		s.conn = nil
	}
	return nil
}

// file returns the path of an object's file.
func (s *Store) file(key string) string { return path.Join(s.base, key) }

// Put writes the stream to a temporary file next to its destination and
// renames it into place.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	name := s.file(key)
	suffix, err := randomSuffix()
	if err != nil {
		return store.Object{}, err
	}
	temp := name + tempMarker + suffix + tempSuffix
	// Until the first byte is read the upload can start over on a new
	// connection, for example after the server dropped an idle one.
	var (
		c *conn
		f *sftpclient.File
	)
	for attempt := 0; ; attempt++ {
		if c, err = s.client(ctx); err != nil {
			return store.Object{}, err
		}
		if err = s.mkdirAll(c.sftp, path.Dir(name)); err == nil {
			f, err = c.sftp.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		}
		if err == nil {
			break
		}
		if !c.lost(err) {
			return store.Object{}, wrap(err)
		}
		c.close()
		if attempt > 0 || ctx.Err() != nil {
			return store.Object{}, fmt.Errorf("%w: %s: the connection broke: %w", store.ErrUnavailable, s.addr, err)
		}
	}
	fail := func(err error) error {
		if c.broken(err) {
			c.close()
			return fmt.Errorf("%w: %s: the connection broke: %w", store.ErrUnavailable, s.addr, err)
		}
		return wrap(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = c.sftp.Remove(temp) // best effort: nothing to keep
		}
	}()
	_ = f.Chmod(fileMode) // best effort: not every server lets a user change modes

	size, srcErr, err := copyWithContext(ctx, f, r)
	if srcErr != nil {
		return store.Object{}, srcErr // the source failed or the context ended
	}
	if err != nil {
		return store.Object{}, fail(err)
	}
	if data, ok := c.sftp.HasExtension(extFsync); ok && data == "1" {
		if err := f.Sync(); err != nil {
			return store.Object{}, fail(err)
		}
	}
	if err := f.Close(); err != nil {
		return store.Object{}, fail(err)
	}
	if err := ctx.Err(); err != nil {
		return store.Object{}, err
	}
	if err := rename(c.sftp, temp, name); err != nil {
		return store.Object{}, fail(err)
	}
	committed = true

	info, err := c.sftp.Stat(name)
	if err != nil {
		return store.Object{}, fail(err)
	}
	if info.Size() != size {
		return store.Object{}, fmt.Errorf("stored %d bytes of %q, wrote %d", info.Size(), key, size)
	}
	return store.Object{Key: key, Size: size, Modified: info.ModTime().UTC()}, nil
}

// rename moves a finished file into place, replacing an older object. A
// server without the POSIX rename extension cannot replace a file in one
// step: the old object is removed first.
func rename(c *sftpclient.Client, from, to string) error {
	if _, ok := c.HasExtension(extPosixRename); ok {
		return c.PosixRename(from, to)
	}
	err := c.Rename(from, to)
	if err == nil {
		return nil
	}
	if _, statErr := c.Lstat(to); statErr != nil {
		return err // the target does not exist: the rename failed for another reason
	}
	if err := c.Remove(to); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return c.Rename(from, to)
}

// mkdirAll creates dir and its missing parents. The configured directory
// exists, so it never creates anything above it.
func (s *Store) mkdirAll(c *sftpclient.Client, dir string) error {
	info, err := c.Stat(dir)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%w: %q is a file", store.ErrInvalidKey, strings.TrimPrefix(dir, s.base+"/"))
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !under(dir, s.root) {
		return fmt.Errorf("%w: the directory %q does not exist", store.ErrUnavailable, s.root)
	}
	if err := s.mkdirAll(c, path.Dir(dir)); err != nil {
		return err
	}
	if err := c.Mkdir(dir); err != nil {
		// Another upload may have created it meanwhile.
		if info, statErr := c.Stat(dir); statErr == nil && info.IsDir() {
			return nil
		}
		return err
	}
	_ = c.Chmod(dir, dirMode) // best effort, as for files
	return nil
}

// Get opens the object's file.
func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, store.Object{}, err
	}
	var (
		f    *sftpclient.File
		info os.FileInfo
	)
	err := s.do(ctx, func(c *sftpclient.Client) error {
		var err error
		if f, err = c.Open(s.file(key)); err != nil {
			return err
		}
		if info, err = f.Stat(); err != nil {
			_ = f.Close()
		}
		return err
	})
	if err != nil {
		return nil, store.Object{}, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, store.Object{}, fmt.Errorf("%w: %q", store.ErrNotFound, key)
	}
	return &reader{ctx: ctx, r: bufio.NewReaderSize(f, readBufferSize), f: f},
		store.Object{Key: key, Size: info.Size(), Modified: info.ModTime().UTC()}, nil
}

// reader reads a file, stops when the context ends and maps errors.
type reader struct {
	ctx context.Context
	r   *bufio.Reader
	f   *sftpclient.File
}

func (r *reader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = wrap(err)
	}
	return n, err
}

func (r *reader) Close() error { return r.f.Close() }

// Stat describes the object's file.
func (s *Store) Stat(ctx context.Context, key string) (store.Object, error) {
	if err := store.ValidateKey(key); err != nil {
		return store.Object{}, err
	}
	var info os.FileInfo
	err := s.do(ctx, func(c *sftpclient.Client) error {
		var err error
		info, err = c.Stat(s.file(key))
		return err
	})
	if err != nil {
		return store.Object{}, err
	}
	if !info.Mode().IsRegular() {
		return store.Object{}, fmt.Errorf("%w: %q", store.ErrNotFound, key)
	}
	return store.Object{Key: key, Size: info.Size(), Modified: info.ModTime().UTC()}, nil
}

// Delete removes the object's file and the directories it leaves empty.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := store.ValidateKey(key); err != nil {
		return err
	}
	name := s.file(key)
	return s.do(ctx, func(c *sftpclient.Client) error {
		info, err := c.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil // a directory is not an object
		}
		if err := c.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		s.removeEmptyParents(c, path.Dir(name))
		return nil
	})
}

// DeletePrefix removes the directory prefix with everything in it.
func (s *Store) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	if prefix == "" {
		return 0, fmt.Errorf("%w: refusing to delete the whole storage", store.ErrInvalidKey)
	}
	if err := store.ValidateKey(prefix); err != nil {
		return 0, err
	}
	dir := s.file(prefix)
	count := 0
	err := s.do(ctx, func(c *sftpclient.Client) error {
		count = 0
		info, err := c.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return nil // an object, not a prefix: nothing is below it
		}
		if err := walk(ctx, c, dir, func(_ string, info os.FileInfo) error {
			if info.Mode().IsRegular() && isObjectName(info.Name()) {
				count++
			}
			return nil
		}); err != nil {
			return err
		}
		if err := c.RemoveAll(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		s.removeEmptyParents(c, path.Dir(dir))
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// List reads one directory. Files that are still being written and names
// that are not valid keys are left out.
func (s *Store) List(ctx context.Context, prefix string) (store.Listing, error) {
	if err := store.ValidatePrefix(prefix); err != nil {
		return store.Listing{}, err
	}
	dir := s.base
	if prefix != "" {
		dir = s.file(prefix)
	}
	var entries []os.FileInfo
	err := s.do(ctx, func(c *sftpclient.Client) error {
		var err error
		entries, err = c.ReadDirContext(ctx, dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			// A prefix that names a file has nothing below it.
			if info, statErr := c.Stat(dir); statErr == nil && !info.IsDir() {
				entries, err = nil, nil
			}
		}
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return store.Listing{}, nil
	}
	if err != nil {
		return store.Listing{}, err
	}
	var out store.Listing
	for _, e := range entries {
		name := e.Name()
		if !isObjectName(name) {
			continue
		}
		key := store.Join(prefix, name)
		switch {
		case e.IsDir():
			out.Prefixes = append(out.Prefixes, key)
		case e.Mode().IsRegular():
			out.Objects = append(out.Objects, store.Object{Key: key, Size: e.Size(), Modified: e.ModTime().UTC()})
		}
	}
	slices.Sort(out.Prefixes)
	slices.SortFunc(out.Objects, func(a, b store.Object) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

// SweepTemporary removes files that a Put left behind when the process or
// the connection died, when they are older than olderThan, and returns
// how many it removed.
func (s *Store) SweepTemporary(ctx context.Context, olderThan time.Duration) (int, error) {
	cutoff := time.Now().Add(-olderThan)
	removed := 0
	err := s.do(ctx, func(c *sftpclient.Client) error {
		err := walk(ctx, c, s.base, func(p string, info os.FileInfo) error {
			if info.Mode().IsRegular() && isTemporaryName(info.Name()) && info.ModTime().Before(cutoff) {
				if c.Remove(p) == nil {
					removed++
				}
			}
			return nil
		})
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
	return removed, err
}

// walk calls fn for every entry below dir, depth first, without following
// symbolic links.
func walk(ctx context.Context, c *sftpclient.Client, dir string, fn func(string, os.FileInfo) error) error {
	entries, err := c.ReadDirContext(ctx, dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		p := path.Join(dir, e.Name())
		if e.IsDir() {
			if err := walk(ctx, c, p, fn); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err := fn(p, e); err != nil {
			return err
		}
	}
	return nil
}

// removeEmptyParents removes dir and its parents up to the store's
// directory while they are empty. It is best effort: a directory that is
// not empty simply stays.
func (s *Store) removeEmptyParents(c *sftpclient.Client, dir string) {
	for under(dir, s.base) {
		if err := c.RemoveDirectory(dir); err != nil {
			return
		}
		dir = path.Dir(dir)
	}
}

// under reports whether dir lies below top (both cleaned paths).
func under(dir, top string) bool {
	switch {
	case dir == top:
		return false
	case top == ".":
		return dir != "" && dir != "/" && !strings.HasPrefix(dir, "/") && dir != ".." && !strings.HasPrefix(dir, "../")
	}
	return strings.HasPrefix(dir, strings.TrimSuffix(top, "/")+"/")
}

func isTemporaryName(name string) bool {
	return strings.Contains(name, tempMarker) && strings.HasSuffix(name, tempSuffix)
}

// isObjectName reports whether a directory entry can be part of a key.
func isObjectName(name string) bool { return store.ValidateKey(name) == nil }

func randomSuffix() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// copyWithContext copies r to w and stops when ctx ends. It returns the
// bytes written, the error of the source or the context, and the error of
// the destination.
func copyWithContext(ctx context.Context, w io.Writer, r io.Reader) (int64, error, error) {
	buf := make([]byte, copyBufferSize)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err, nil
		}
		// Fill the buffer: one large write goes out as concurrent requests.
		n := 0
		var rerr error
		for n < len(buf) && rerr == nil {
			var m int
			m, rerr = r.Read(buf[n:])
			n += m
		}
		if n > 0 {
			m, werr := w.Write(buf[:n])
			written += int64(m)
			if werr != nil {
				return written, nil, werr
			}
		}
		switch rerr {
		case nil:
		case io.EOF: // returned unwrapped by contract
			if err := ctx.Err(); err != nil {
				return written, err, nil
			}
			return written, nil, nil
		default:
			return written, rerr, nil
		}
	}
}

// wrap maps the errors of the client to the store's errors.
func wrap(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrUnauthorized),
		errors.Is(err, store.ErrUnavailable), errors.Is(err, store.ErrInvalidKey):
		return err
	case errors.Is(err, iofs.ErrNotExist):
		return fmt.Errorf("%w: %w", store.ErrNotFound, err)
	case errors.Is(err, iofs.ErrPermission):
		return fmt.Errorf("%w: %w", store.ErrUnauthorized, err)
	case errors.Is(err, sftpclient.ErrSSHFxConnectionLost):
		return fmt.Errorf("%w: %w", store.ErrUnavailable, err)
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return fmt.Errorf("%w: %w", store.ErrUnavailable, err)
	}
	return err
}

// wrapHandshake maps the errors of connecting and logging in.
func wrapHandshake(err error, addr string) error {
	if _, ok := errors.AsType[*HostKeyError](err); ok {
		return fmt.Errorf("%w: %w", store.ErrUnauthorized, err)
	}
	if strings.Contains(err.Error(), "unable to authenticate") {
		return fmt.Errorf("%w: %s refused the login: %w", store.ErrUnauthorized, addr, err)
	}
	if strings.Contains(err.Error(), "host certificate") {
		return fmt.Errorf("%w: %w", store.ErrUnauthorized, err)
	}
	return fmt.Errorf("%w: %s: %w", store.ErrUnavailable, addr, err)
}
