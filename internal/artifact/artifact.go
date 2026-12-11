// Package artifact stores and reads the data of one part of a backup: a
// stream that is compressed with zstd, cut into numbered chunk objects and
// described by a JSON descriptor (layout.Artifact) written after the last
// chunk. Every chunk and the stream as a whole carry a SHA-256, which the
// reader verifies.
//
// The stored form has no framing of its own: the chunks of an artifact,
// concatenated in order, are one plain zstd stream.
package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

const (
	// DefaultChunkSize is the size of a chunk object. It bounds what a
	// storage must take in one upload and what a failed upload loses.
	DefaultChunkSize = 1 << 30
	// MinChunkSize is the smallest chunk size accepted.
	MinChunkSize = 64 << 10
	// MaxChunks keeps chunk names sortable: they carry five digits.
	MaxChunks = 100000
	// maxDescriptorSize bounds a descriptor read from a storage.
	maxDescriptorSize = 64 << 20
	// MaxWindow bounds the zstd window a reader accepts. The writer's
	// frames use 8 MiB at most; the decoder allocates a frame's whole
	// window up front, so a frame from the storage that asks for the
	// format's maximum (512 MiB) would cost that much memory for a few
	// stored bytes.
	MaxWindow = 64 << 20
)

// ErrCorrupt reports stored data that does not match its descriptor: a
// chunk with another size or checksum, or a stream that decompresses to
// something else than what was written.
var ErrCorrupt = errors.New("stored data is corrupt")

// ErrCommitted reports a directory that already holds a finished artifact
// (its descriptor exists). A writer never replaces one: the agent that
// meets it is a pod of a part that finished long ago, run again, for
// example after the cluster's datastore was restored from a snapshot
// taken while that part ran, and its data would replace the stored data
// of a finished backup.
var ErrCommitted = errors.New("the directory already holds a finished artifact, which is never replaced")

// Options tune a Writer.
type Options struct {
	// ChunkSize is the size of a chunk object; DefaultChunkSize when 0.
	ChunkSize int64
	// Concurrency is the number of goroutines that compress; 2 when 0.
	Concurrency int
	// Level is the zstd encoder level; zstd.SpeedDefault when 0. Every
	// level writes frames with a window of at most 8 MiB, which every
	// reader accepts (MaxWindow): the level changes the size and the CPU
	// time, not the format.
	Level zstd.EncoderLevel
}

// LevelOf returns the encoder level of a compression setting of the API:
// Fastest, Default, Better or Best; empty means Default.
func LevelOf(name string) (zstd.EncoderLevel, error) {
	if name == "" {
		return zstd.SpeedDefault, nil
	}
	ok, level := zstd.EncoderLevelFromString(name)
	if !ok {
		return 0, fmt.Errorf("compression %q: want Fastest, Default, Better or Best", name)
	}
	return level, nil
}

// Writer stores one artifact. The data written to it (a snapshot file, a
// tar archive) is hashed, compressed and uploaded chunk by chunk while it
// is written; nothing is spooled to disk. Commit writes the descriptor, and
// only then does the artifact exist for readers.
type Writer struct {
	ctx    context.Context
	store  store.Store
	prefix string
	name   string
	start  time.Time

	plain  hash.Hash // of the data before compression
	bytes  int64
	zw     *zstd.Encoder
	chunks *chunkWriter
	done   bool
}

// NewWriter starts an artifact in the directory prefix; its chunks are
// called name.00000, name.00001 and so on. Whatever an earlier attempt left
// in the directory is removed first, so that the directory never holds
// chunks the descriptor does not list. A directory with a descriptor holds
// a finished artifact: NewWriter refuses it with ErrCommitted and changes
// nothing.
func NewWriter(ctx context.Context, s store.Store, prefix, name string, opts Options) (*Writer, error) {
	return newWriter(ctx, s, prefix, name, opts, true)
}

// NewStream starts a side stream of the artifact in the directory prefix
// (layout.Stream), such as the file index of a volume. It does not clear
// the directory: start it after the artifact's Writer, and Finish it
// before that Writer's Commit, which lists it in the descriptor.
func NewStream(ctx context.Context, s store.Store, prefix, name string, opts Options) (*Writer, error) {
	return newWriter(ctx, s, prefix, name, opts, false)
}

func newWriter(ctx context.Context, s store.Store, prefix, name string, opts Options, clearDir bool) (*Writer, error) {
	if err := store.ValidateKey(store.Join(prefix, layout.ChunkName(name, 0))); err != nil {
		return nil, err
	}
	if opts.ChunkSize == 0 {
		opts.ChunkSize = DefaultChunkSize
	}
	if opts.ChunkSize < MinChunkSize {
		return nil, fmt.Errorf("chunk size %d is below the minimum of %d bytes", opts.ChunkSize, MinChunkSize)
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 2
	}
	if opts.Level == 0 {
		opts.Level = zstd.SpeedDefault
	}
	if clearDir {
		switch _, err := s.Stat(ctx, layout.DescriptorKey(prefix)); {
		case err == nil:
			return nil, fmt.Errorf("%s: %w", prefix, ErrCommitted)
		case !errors.Is(err, store.ErrNotFound):
			return nil, fmt.Errorf("look for a finished artifact in %s: %w", prefix, err)
		}
		if _, err := s.DeletePrefix(ctx, prefix); err != nil {
			return nil, fmt.Errorf("clear %s: %w", prefix, err)
		}
	}
	cw := &chunkWriter{ctx: ctx, store: s, prefix: prefix, name: name, size: opts.ChunkSize}
	zw, err := zstd.NewWriter(cw,
		zstd.WithEncoderLevel(opts.Level),
		zstd.WithEncoderConcurrency(opts.Concurrency),
		zstd.WithEncoderCRC(true))
	if err != nil {
		return nil, err
	}
	return &Writer{ctx: ctx, store: s, prefix: prefix, name: name, start: time.Now().UTC(), plain: sha256.New(), zw: zw, chunks: cw}, nil
}

// Write adds data to the artifact.
func (w *Writer) Write(p []byte) (int, error) {
	if w.done {
		return 0, errors.New("write to a finished artifact")
	}
	n, err := w.zw.Write(p)
	w.plain.Write(p[:n])
	w.bytes += int64(n)
	return n, err
}

// Bytes returns the number of bytes written so far, before compression.
func (w *Writer) Bytes() int64 { return w.bytes }

// Finish ends a side stream started with NewStream and returns its
// description for the descriptor.
func (w *Writer) Finish() (layout.Stream, error) {
	if err := w.end(); err != nil {
		return layout.Stream{}, err
	}
	return layout.Stream{
		Name:        w.name,
		Chunks:      w.chunks.chunks,
		StoredBytes: w.chunks.total,
		Bytes:       w.bytes,
		SHA256:      hex.EncodeToString(w.plain.Sum(nil)),
	}, nil
}

// end finishes the compressed stream and its last chunk.
func (w *Writer) end() error {
	if w.done {
		return errors.New("artifact is already finished")
	}
	w.done = true
	if err := w.zw.Close(); err != nil {
		w.chunks.abort()
		return err
	}
	return w.chunks.finish()
}

// Commit finishes the data and writes the descriptor. The caller fills in
// what it knows (Kind, Encoding, the details of the kind, warnings, a
// format version above the base one when the artifact needs it); Commit
// adds the chunks, sizes, checksum and times and returns the descriptor
// as stored.
func (w *Writer) Commit(a layout.Artifact) (layout.Artifact, error) {
	if err := w.end(); err != nil {
		return layout.Artifact{}, err
	}
	if a.FormatVersion == 0 {
		a.FormatVersion = layout.BaseFormatVersion
	}
	a.Chunks = w.chunks.chunks
	a.StoredBytes = w.chunks.total
	a.Bytes = w.bytes
	a.SHA256 = hex.EncodeToString(w.plain.Sum(nil))
	a.StartTime = w.start
	a.CompletionTime = time.Now().UTC()
	if len(a.Warnings) > layout.MaxWarnings {
		a.Warnings = a.Warnings[:layout.MaxWarnings]
	}
	data, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return layout.Artifact{}, err
	}
	if _, err := w.store.Put(w.ctx, layout.DescriptorKey(w.prefix), bytes.NewReader(append(data, '\n'))); err != nil {
		return layout.Artifact{}, fmt.Errorf("write descriptor: %w", err)
	}
	return a, nil
}

// Abort stops the upload. Chunks that were stored stay until the directory
// is cleared by the next attempt or removed with the backup; without a
// descriptor they are not an artifact.
func (w *Writer) Abort() {
	if w.done {
		return
	}
	w.done = true
	// Close the compressor first: it may still be writing to the chunk
	// writer from its own goroutines. After Close nothing else touches it.
	_ = w.zw.Close()
	w.chunks.abort()
}

// chunkWriter cuts the compressed stream into objects of at most size
// bytes. Each chunk is a store.Put of its own, fed through a pipe.
type chunkWriter struct {
	ctx    context.Context
	store  store.Store
	prefix string
	name   string
	size   int64

	chunks []layout.Chunk
	total  int64
	err    error

	pw      *io.PipeWriter
	result  chan error
	curSize int64
	curHash hash.Hash
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		if c.err != nil {
			return written, c.err
		}
		if c.pw == nil {
			if err := c.open(); err != nil {
				c.err = err
				return written, err
			}
		}
		n := int(min(int64(len(p)), c.size-c.curSize))
		m, err := c.pw.Write(p[:n])
		c.curHash.Write(p[:m])
		c.curSize += int64(m)
		written += m
		p = p[m:]
		if err != nil {
			// The Put ended early; its error says why.
			c.err = c.wait(err)
			c.pw, c.result = nil, nil
			return written, c.err
		}
		if c.curSize == c.size {
			if err := c.close(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

// open starts the Put of the next chunk.
func (c *chunkWriter) open() error {
	if len(c.chunks) >= MaxChunks {
		return fmt.Errorf("the data needs more than %d chunks of %d bytes; use a larger chunk size", MaxChunks, c.size)
	}
	key := store.Join(c.prefix, layout.ChunkName(c.name, len(c.chunks)))
	pr, pw := io.Pipe()
	result := make(chan error, 1)
	want := &c.curSize
	go func() {
		obj, err := c.store.Put(c.ctx, key, pr)
		if err == nil && obj.Size != *want {
			err = fmt.Errorf("the storage holds %d bytes of %s, %d were written", obj.Size, key, *want)
		}
		if err != nil {
			pr.CloseWithError(err)
		}
		result <- err
	}()
	c.pw, c.result, c.curSize, c.curHash = pw, result, 0, sha256.New()
	return nil
}

// close ends the current chunk and waits until the storage has it.
func (c *chunkWriter) close() error {
	// Closing the pipe is what lets the Put goroutine read curSize: it sees
	// the end of the stream only after this point.
	c.pw.Close()
	if err := c.wait(nil); err != nil {
		c.err = err
		c.pw, c.result = nil, nil
		return err
	}
	c.chunks = append(c.chunks, layout.Chunk{
		Name:   layout.ChunkName(c.name, len(c.chunks)),
		Size:   c.curSize,
		SHA256: hex.EncodeToString(c.curHash.Sum(nil)),
	})
	c.total += c.curSize
	c.pw, c.result = nil, nil
	return nil
}

// wait returns the result of the current Put, or fallback when the Put
// itself reports no error.
func (c *chunkWriter) wait(fallback error) error {
	if err := <-c.result; err != nil {
		return err
	}
	return fallback
}

// finish ends the last chunk.
func (c *chunkWriter) finish() error {
	if c.err != nil {
		return c.err
	}
	if c.pw != nil {
		return c.close()
	}
	return nil
}

// abort stops the Put in flight so that it stores nothing.
func (c *chunkWriter) abort() {
	if c.pw != nil {
		c.pw.CloseWithError(context.Canceled)
		<-c.result //nolint:errcheck // the aborted Put can only report that it was aborted
		c.pw, c.result = nil, nil
	}
	if c.err == nil {
		c.err = context.Canceled
	}
}

// ReadDescriptor reads and checks the descriptor of the artifact in prefix.
func ReadDescriptor(ctx context.Context, s store.Store, prefix string) (layout.Artifact, error) {
	var a layout.Artifact
	r, _, err := s.Get(ctx, layout.DescriptorKey(prefix))
	if err != nil {
		return a, fmt.Errorf("read descriptor of %s: %w", prefix, err)
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, maxDescriptorSize+1))
	if err != nil {
		return a, fmt.Errorf("read descriptor of %s: %w", prefix, err)
	}
	if len(data) > maxDescriptorSize {
		return a, fmt.Errorf("%w: descriptor of %s is larger than %d bytes", ErrCorrupt, prefix, maxDescriptorSize)
	}
	if err := json.Unmarshal(data, &a); err != nil {
		return a, fmt.Errorf("%w: descriptor of %s: %w", ErrCorrupt, prefix, err)
	}
	if a.FormatVersion < 1 {
		return a, fmt.Errorf("%w: descriptor of %s has no format version", ErrCorrupt, prefix)
	}
	if a.FormatVersion > layout.FormatVersion {
		return a, fmt.Errorf("%s uses storage format %d; this version of kbo reads up to format %d",
			prefix, a.FormatVersion, layout.FormatVersion)
	}
	chunks := a.Chunks
	if v := a.Volume; v != nil {
		if v.Files != nil {
			chunks = append(slices.Clone(chunks), v.Files.Chunks...)
		}
		if inc := v.Incremental; inc != nil {
			switch {
			case a.FormatVersion < layout.IncrementalFormatVersion:
				return a, fmt.Errorf("%w: descriptor of %s describes an incremental copy in format %d", ErrCorrupt, prefix, a.FormatVersion)
			case v.Files == nil || inc.Deletions == nil:
				return a, fmt.Errorf("%w: descriptor of %s describes an incremental copy without its file index or deletion list", ErrCorrupt, prefix)
			case inc.Depth < 1 || inc.Parent == "":
				return a, fmt.Errorf("%w: descriptor of %s describes an incremental copy without a parent", ErrCorrupt, prefix)
			}
			chunks = append(slices.Clone(chunks), inc.Deletions.Chunks...)
		}
	}
	for _, c := range chunks {
		if err := store.ValidateKey(c.Name); err != nil || bytes.ContainsRune([]byte(c.Name), '/') {
			return a, fmt.Errorf("%w: descriptor of %s lists the chunk %q", ErrCorrupt, prefix, c.Name)
		}
	}
	return a, nil
}

// Open reads the descriptor of the artifact in prefix and returns it with a
// reader of the data as it was written, before compression. The reader
// verifies the size and checksum of every chunk and of the whole stream;
// a mismatch surfaces as ErrCorrupt from Read, at the latest together with
// the end of the stream. Close the reader when done.
func Open(ctx context.Context, s store.Store, prefix string) (layout.Artifact, io.ReadCloser, error) {
	a, err := ReadDescriptor(ctx, s, prefix)
	if err != nil {
		return a, nil, err
	}
	rc, err := OpenStream(ctx, s, prefix, layout.Stream{Chunks: a.Chunks, Bytes: a.Bytes, SHA256: a.SHA256})
	if err != nil {
		return a, nil, err
	}
	return a, rc, nil
}

// OpenStream returns a reader of a stream of the artifact in prefix, its
// data or a side stream, with the same checks as Open.
func OpenStream(ctx context.Context, s store.Store, prefix string, st layout.Stream) (io.ReadCloser, error) {
	cr := &chunkReader{ctx: ctx, store: s, prefix: prefix, chunks: st.Chunks}
	zr, err := zstd.NewReader(cr, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(MaxWindow))
	if err != nil {
		return nil, err
	}
	return &reader{zr: zr, chunks: cr, plain: sha256.New(), wantBytes: st.Bytes, wantSHA256: st.SHA256}, nil
}

// reader delivers the decompressed data and checks it against the descriptor.
type reader struct {
	zr     *zstd.Decoder
	chunks *chunkReader
	plain  hash.Hash
	n      int64
	err    error

	wantBytes  int64
	wantSHA256 string
}

func (r *reader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.zr.Read(p)
	r.plain.Write(p[:n])
	r.n += int64(n)
	switch {
	case err == nil:
		return n, nil
	case !errors.Is(err, io.EOF):
		if !errors.Is(err, ErrCorrupt) && !isStoreError(err) {
			err = fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
	case r.n != r.wantBytes:
		err = fmt.Errorf("%w: the data has %d bytes, the descriptor says %d", ErrCorrupt, r.n, r.wantBytes)
	case hex.EncodeToString(r.plain.Sum(nil)) != r.wantSHA256:
		err = fmt.Errorf("%w: the data does not match the checksum of the descriptor", ErrCorrupt)
	}
	r.err = err
	return n, err
}

func (r *reader) Close() error {
	r.zr.Close()
	return r.chunks.Close()
}

// isStoreError reports whether err is a failure of the storage or of the
// caller's context rather than a sign of damaged data.
func isStoreError(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrUnavailable) ||
		errors.Is(err, store.ErrUnauthorized) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

// chunkReader concatenates the chunks of an artifact and verifies each.
type chunkReader struct {
	ctx    context.Context
	store  store.Store
	prefix string
	chunks []layout.Chunk

	next int
	cur  io.ReadCloser
	hash hash.Hash
	n    int64
}

func (c *chunkReader) Read(p []byte) (int, error) {
	for {
		if c.cur == nil {
			if c.next == len(c.chunks) {
				return 0, io.EOF
			}
			want := c.chunks[c.next]
			rc, obj, err := c.store.Get(c.ctx, store.Join(c.prefix, want.Name))
			if errors.Is(err, store.ErrNotFound) {
				return 0, fmt.Errorf("%w: chunk %s is missing", ErrCorrupt, want.Name)
			}
			if err != nil {
				return 0, fmt.Errorf("read chunk %s: %w", want.Name, err)
			}
			if obj.Size != want.Size {
				rc.Close()
				return 0, fmt.Errorf("%w: chunk %s has %d bytes, the descriptor says %d", ErrCorrupt, want.Name, obj.Size, want.Size)
			}
			c.cur, c.hash, c.n = rc, sha256.New(), 0
		}
		n, err := c.cur.Read(p)
		c.hash.Write(p[:n])
		c.n += int64(n)
		if err == io.EOF {
			want := c.chunks[c.next]
			c.cur.Close()
			c.cur = nil
			c.next++
			if c.n != want.Size {
				return n, fmt.Errorf("%w: chunk %s ended after %d of %d bytes", ErrCorrupt, want.Name, c.n, want.Size)
			}
			if hex.EncodeToString(c.hash.Sum(nil)) != want.SHA256 {
				return n, fmt.Errorf("%w: chunk %s does not match its checksum", ErrCorrupt, want.Name)
			}
			if n > 0 {
				return n, nil
			}
			continue
		}
		if err != nil {
			return n, fmt.Errorf("read chunk %s: %w", c.chunks[c.next].Name, err)
		}
		if n > 0 {
			return n, nil
		}
	}
}

func (c *chunkReader) Close() error {
	if c.cur != nil {
		err := c.cur.Close()
		c.cur = nil
		return err
	}
	return nil
}
