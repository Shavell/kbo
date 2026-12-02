package etcd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" database driver

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// copyName is the name of the database copy in the work directory.
const copyName = "state.db"

func backupSQLite(ctx context.Context, s store.Store, prefix string, opts Options) (agent.Result, error) {
	src := *opts.SQLite
	if _, err := os.Stat(src.Path); errors.Is(err, fs.ErrNotExist) {
		return agent.Skip("this k3s server has neither embedded etcd nor a SQLite database (" + src.Path +
			"): its datastore is external and is backed up with the database's own tools"), nil
	} else if err != nil {
		return agent.Result{}, fmt.Errorf("SQLite database: %w", err)
	}
	copyPath := filepath.Join(src.WorkDir, copyName)
	defer os.Remove(copyPath)

	version, err := copyDatabase(ctx, src.Path, copyPath)
	if err != nil {
		return agent.Result{}, err
	}
	if err := checkDatabase(ctx, copyPath); err != nil {
		return agent.Result{}, err
	}
	opts.Log.Info("copied SQLite database", "path", src.Path, "sqlite", version)

	f, err := os.Open(copyPath)
	if err != nil {
		return agent.Result{}, err
	}
	defer f.Close()
	w, err := artifact.NewWriter(ctx, s, prefix, layout.SQLiteSnapshotName, opts.Artifact)
	if err != nil {
		return agent.Result{}, err
	}
	if _, err := io.Copy(w, f); err != nil {
		w.Abort()
		return agent.Result{}, fmt.Errorf("store SQLite database: %w", err)
	}
	descriptor, err := w.Commit(layout.Artifact{
		Kind:     layout.KindEtcd,
		Encoding: layout.EncodingZstd,
		Version:  opts.Version,
		Etcd: &layout.EtcdDetails{
			Datastore:    kbov1.DatastoreSQLite,
			Version:      version,
			Node:         opts.Node,
			Distribution: opts.Distribution,
		},
	})
	if err != nil {
		return agent.Result{}, err
	}
	opts.Log.Info("stored SQLite database", "bytes", descriptor.Bytes, "storedBytes", descriptor.StoredBytes)
	return agent.Result{
		OK:          true,
		Datastore:   string(kbov1.DatastoreSQLite),
		Version:     version,
		Node:        opts.Node,
		Bytes:       descriptor.Bytes,
		StoredBytes: descriptor.StoredBytes,
	}, nil
}

// copyDatabase writes a consistent copy of the live database at src to dst
// and returns the SQLite library version. The source is opened read-only;
// "VACUUM INTO" reads one consistent state of it, write-ahead log
// included, while the server keeps writing.
func copyDatabase(ctx context.Context, src, dst string) (string, error) {
	if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err // VACUUM INTO refuses to overwrite a file
	}
	db, err := sql.Open("sqlite", dsn(src, "mode=ro", "_pragma=busy_timeout(10000)"))
	if err != nil {
		return "", fmt.Errorf("open SQLite database: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	var version string
	if err := db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
		return "", fmt.Errorf("open SQLite database %s: %w", src, err)
	}
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		return "", fmt.Errorf("copy SQLite database %s: %w", src, err)
	}
	return version, nil
}

// checkDatabase runs SQLite's integrity check on the copy.
func checkDatabase(ctx context.Context, path string) error {
	db, err := sql.Open("sqlite", dsn(path, "mode=ro", "immutable=1"))
	if err != nil {
		return fmt.Errorf("open the database copy: %w", err)
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("check the database copy: %w", err)
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return fmt.Errorf("check the database copy: %w", err)
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("check the database copy: %w", err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("the database copy failed the integrity check: %s", strings.Join(problems, "; "))
	}
	return nil
}

// dsn returns the URI of a database file with query parameters.
func dsn(path string, params ...string) string {
	u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath(), RawQuery: strings.Join(params, "&")}
	return u.String()
}
