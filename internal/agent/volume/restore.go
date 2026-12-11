package volume

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/incremental"
	"github.com/Shavell/kbo/internal/layout"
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
	// Paths restores only these paths of the volume, each with what is
	// below it (layout.CleanSelectedPath); empty restores the whole
	// volume. Entries of the target that exist are replaced only with
	// Overwrite, and otherwise left as they are and counted.
	Paths []string
	// TargetPath is the directory below Target the volume is restored
	// into, made when it is missing; empty restores into Target itself.
	TargetPath string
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
//
// With Paths, only the selected entries are restored (each selected hard
// link with its first name), and the directories on the way to them that
// the target lacks; directories the target has are left as they are. A
// selected path the tree does not hold fails the restore: before anything
// is written when the copy has a file index, else after the other paths
// were restored. Nothing is ever written outside TargetPath.
func Restore(ctx context.Context, s store.Store, prefix string, opts RestoreOptions) (agent.Result, error) {
	log := logger(opts.Log)
	root, err := openDir(opts.Target)
	if err != nil {
		return failed(fmt.Errorf("open the volume: %w", err))
	}
	defer root.Close()
	if opts.TargetPath != "" {
		if _, err := layout.CleanSelectedPath(opts.TargetPath); err != nil {
			return failed(fmt.Errorf("target directory: %w", err))
		}
	}
	var sel *selection
	if len(opts.Paths) > 0 {
		if sel, err = newSelection(opts.Paths); err != nil {
			return failed(err)
		}
	}

	layers := slices.Concat(opts.Parents, []incremental.Layer{{Backup: opts.Backup, Store: s, Prefix: prefix}})
	ch, err := incremental.ReadChain(ctx, layers)
	if err != nil {
		return failed(err)
	}
	indexed := false
	if sel != nil {
		if indexed, err = sel.prepare(ctx, ch); err != nil {
			return failed(err)
		}
		if missing := sel.missing(); indexed && missing != "" {
			return failed(fmt.Errorf("the backup holds nothing at %s: nothing was restored", missing))
		}
	}
	// The target directory is made only now, when the restore will write.
	target, base, err := targetDir(root, opts.TargetPath)
	if err != nil {
		return failed(err)
	}
	defer base.reset()
	if sel == nil && !opts.Overwrite {
		found, err := firstEntry(target)
		if err != nil {
			return failed(fmt.Errorf("list the volume: %w", err))
		}
		if found != "" {
			where := "the volume"
			if opts.TargetPath != "" {
				where = fmt.Sprintf("the directory %q of the volume", opts.TargetPath)
			}
			return agent.Skip(fmt.Sprintf("%s is not empty (it holds %q) and overwrite is not set", where, found)), nil
		}
	}

	log.Info("restoring the volume", "target", opts.Target, "targetPath", opts.TargetPath, "prefix", prefix,
		"overwrite", opts.Overwrite, "paths", len(opts.Paths))
	r := &restorer{
		ctx:       ctx,
		warn:      &warnings{log: log},
		top:       target,
		overwrite: opts.Overwrite,
		sel:       sel,
		xattrs:    target.procUsable(),
		dest:      chain{top: target},
		sources:   chain{top: target},
		buf:       make([]byte, copyBufferSize),
		zeros:     make([]byte, copyBufferSize),
	}
	defer r.close()

	err = r.extractAll(ctx, ch)
	if err == nil && sel != nil && !indexed {
		if missing := sel.missing(); missing != "" {
			err = fmt.Errorf("the backup holds nothing at %s", missing)
		}
	}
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
		if r.entries > 0 || r.dest.created || base.created {
			err = fmt.Errorf("the volume holds a partial restore of %d entries: %w", r.entries, err)
		}
		return failed(err)
	}
	log.Info("restored the volume", "entries", r.entries, "bytes", r.bytes, "skipped", r.skipped, "warnings", r.warn.count)
	return agent.Result{OK: true, Files: r.entries, Bytes: r.bytes, SkippedFiles: r.skipped, Warnings: r.warn.total()}, nil
}

// targetDir returns the directory a restore writes into: the volume, or
// the directory path below it, made when it is missing. Every element is
// entered through its parent and never through a symbolic link. The
// returned chain holds the directories on the way open; the caller resets
// it when done.
func targetDir(root *dir, path string) (*dir, *chain, error) {
	base := &chain{top: root}
	if path == "" {
		return root, base, nil
	}
	clean, err := layout.CleanSelectedPath(path)
	if err != nil {
		return nil, base, fmt.Errorf("target directory: %w", err)
	}
	d, err := base.enter(strings.Split(clean, "/"), true)
	if err != nil {
		base.reset()
		return nil, base, fmt.Errorf("target directory %q: %w", clean, err)
	}
	return d, base, nil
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
	var keep func(string, bool) bool
	if r.sel != nil {
		keep = r.sel.wanted
	}
	go func() {
		err := ch.WriteTarSelected(ctx, pw, keep)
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
