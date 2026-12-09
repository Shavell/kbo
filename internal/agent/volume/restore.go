package volume

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"golang.org/x/sys/unix"

	"github.com/Shavell/kbo/internal/incremental"

	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/store"
)

// RestoreOptions configure Restore.
type RestoreOptions struct {
	// Target is the directory the volume is mounted at.
	Target string
	// Overwrite allows a restore into a volume that holds files: files of
	// the archive replace files with the same path, other files stay.
	Overwrite bool
	// Parents are the copies an incremental copy is based on, the full copy
	// first; empty for a full copy.
	Parents []incremental.Layer
	// Backup is the name of the backup restored from, for messages.
	Backup string
	// Log receives progress and every warning; nil discards them.
	Log *slog.Logger
}

// Restore extracts the volume artifact in the directory prefix of s into
// Target. A target that holds files, with Overwrite false, yields
// agent.Skip with the reason and no error. The Result carries the number
// of restored entries (Files), the size of the file contents (Bytes) and
// the number of warnings: attributes the process was not allowed to set.
//
// An incremental copy is restored from its chain (Parents): the tree it
// stands for is extracted in one pass, each entry taken from the copy that
// holds it, and the archives of every copy are verified. A chain that is
// broken fails before anything is extracted when a descriptor shows it,
// else as soon as the reading finds it.
//
// An error after the first entry leaves what was extracted until then in
// the volume, and says so.
func Restore(ctx context.Context, s store.Store, prefix string, opts RestoreOptions) (agent.Result, error) {
	log := logger(opts.Log)
	target, err := openDir(opts.Target)
	if err != nil {
		return failed(fmt.Errorf("open the volume: %w", err))
	}
	defer target.Close()

	layers := append(opts.Parents[:len(opts.Parents):len(opts.Parents)], incremental.Layer{Backup: opts.Backup, Store: s, Prefix: prefix})
	ch, err := incremental.ReadChain(ctx, layers)
	if err != nil {
		return failed(err)
	}
	if !opts.Overwrite {
		found, err := firstEntry(target)
		if err != nil {
			return failed(fmt.Errorf("list the volume: %w", err))
		}
		if found != "" {
			return agent.Skip(fmt.Sprintf("the volume is not empty (it holds %q) and overwrite is not set", found)), nil
		}
	}

	log.Info("restoring the volume", "target", opts.Target, "prefix", prefix, "overwrite", opts.Overwrite)
	r := &restorer{
		ctx:       ctx,
		warn:      &warnings{log: log},
		top:       target,
		overwrite: opts.Overwrite,
		xattrs:    target.procUsable(),
		dest:      chain{top: target},
		sources:   chain{top: target},
		buf:       make([]byte, copyBufferSize),
		zeros:     make([]byte, copyBufferSize),
	}
	defer r.close()

	err = r.extractAll(ctx, ch)
	// Directories get their final mode and time also after a failure, so
	// that what was extracted is as the archive says. A cancelled restore
	// has no time left for it.
	if ctx.Err() == nil {
		r.finishDirs()
	}
	if err == nil {
		// The restore is reported as done; make sure it is on the disk.
		if err = retry(func() error { return unix.Syncfs(target.fd()) }); err != nil {
			err = fmt.Errorf("flush the volume to its disk: %w", err)
		}
	}
	if err != nil {
		if r.entries > 0 || r.dest.created {
			err = fmt.Errorf("the volume holds a partial restore of %d entries: %w", r.entries, err)
		}
		return failed(err)
	}
	log.Info("restored the volume", "entries", r.entries, "bytes", r.bytes, "warnings", r.warn.count)
	return agent.Result{OK: true, Files: r.entries, Bytes: r.bytes, Warnings: r.warn.total()}, nil
}

// firstEntry returns the name of something the volume holds, or "" for an
// empty volume. A directory lost+found at the top does not count.
func firstEntry(d *dir) (string, error) {
	for {
		names, err := d.file.Readdirnames(16)
		for _, name := range names {
			if name == lostAndFound {
				if info, err := d.root.Lstat(name); err == nil && info.IsDir() {
					continue
				}
			}
			return name, nil
		}
		if err == io.EOF {
			return "", nil
		}
		if err != nil {
			return "", err
		}
	}
}

// extractAll extracts the tree of the chain.
func (r *restorer) extractAll(ctx context.Context, ch *incremental.Chain) error {
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := ch.WriteTar(ctx, pw)
		pw.CloseWithError(err)
		done <- err
	}()
	err := r.extract1(pr)
	pr.CloseWithError(errors.Join(err, errStopped))
	if werr := <-done; err == nil && werr != nil {
		err = werr
	}
	return err
}

// errStopped stops the reading of a chain whose extraction ended.
var errStopped = errors.New("the extraction stopped")

// extract1 extracts every entry of the archive read from data.
func (r *restorer) extract1(data io.Reader) error {
	tr := tar.NewReader(data)
	for {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read the archive: %w", err)
		}
		if err := r.extract(hdr, tr); err != nil {
			return fmt.Errorf("entry %q: %w", hdr.Name, err)
		}
	}
	// The tar reader stops at the end marker of the archive. The checksum
	// of the artifact is verified where its data ends, which is later.
	if _, err := io.Copy(io.Discard, data); err != nil {
		return fmt.Errorf("read the archive: %w", err)
	}
	return nil
}
