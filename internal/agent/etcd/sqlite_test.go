package etcd

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
)

// liveDatabase creates a database in write-ahead-log mode, as a k3s server
// keeps it, and returns its path and the connection that keeps writing.
func liveDatabase(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", dsn(path, "_pragma=journal_mode(WAL)", "_pragma=wal_autocheckpoint(0)"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	exec(t, db, "CREATE TABLE kine (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, value BLOB)")
	return path, db
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func TestSQLiteCopyHoldsWhatIsOnlyInTheWriteAheadLog(t *testing.T) {
	path, db := liveDatabase(t)
	for i := range 500 {
		exec(t, db, "INSERT INTO kine (name, value) VALUES (?, ?)", "/registry/pods/default/pod-"+strings.Repeat("x", i%7), make([]byte, 600))
	}
	// Checkpointing is off, so every row above lives in the log file only:
	// the main file still holds an empty database.
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("test setup: the write-ahead log is missing or empty (%v)", err)
	}
	s := newStore(t)
	work := t.TempDir()

	result, err := Backup(testContext(t), s, prefix, Options{
		SQLite: &SQLiteSource{Path: path, WorkDir: work}, Distribution: "K3s", Node: "server-0", Version: "0.1.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.Skipped || result.Datastore != "SQLite" || result.Version == "" || result.Bytes == 0 {
		t.Fatalf("result = %+v", result)
	}
	if entries, _ := os.ReadDir(work); len(entries) != 0 {
		t.Errorf("the work directory still holds %d files after the backup", len(entries))
	}

	descriptor, r, err := artifact.Open(testContext(t), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if descriptor.Etcd == nil || descriptor.Etcd.Datastore != kbov1.DatastoreSQLite || descriptor.Etcd.Node != "server-0" || descriptor.Etcd.Distribution != "K3s" {
		t.Fatalf("descriptor details = %+v", descriptor.Etcd)
	}
	if !strings.HasPrefix(descriptor.Chunks[0].Name, layout.SQLiteSnapshotName+".") {
		t.Fatalf("the chunks are called %q, want %s.<n>", descriptor.Chunks[0].Name, layout.SQLiteSnapshotName)
	}
	restored := filepath.Join(t.TempDir(), "restored.db")
	f, err := os.Create(restored)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(f, r); err != nil {
		t.Fatal(err)
	}
	f.Close()

	copyDB, err := sql.Open("sqlite", dsn(restored, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	var rows int
	if err := copyDB.QueryRow("SELECT count(*) FROM kine").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 500 {
		t.Fatalf("the restored copy has %d rows, want the 500 that were committed when the backup ran", rows)
	}
	if err := checkDatabase(context.Background(), restored); err != nil {
		t.Fatalf("the restored copy: %v", err)
	}
}

func TestSQLiteCopyLeavesTheLiveDatabaseUsable(t *testing.T) {
	path, db := liveDatabase(t)
	exec(t, db, "INSERT INTO kine (name) VALUES ('before')")
	s := newStore(t)
	if _, err := Backup(testContext(t), s, prefix, Options{SQLite: &SQLiteSource{Path: path, WorkDir: t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "INSERT INTO kine (name) VALUES ('after')")
	var rows int
	if err := db.QueryRow("SELECT count(*) FROM kine").Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("after the backup the live database has %d rows (%v), want 2", rows, err)
	}
}

func TestSQLiteDatabaseThatDoesNotExistIsSkipped(t *testing.T) {
	s := newStore(t)
	result, err := Backup(testContext(t), s, prefix, Options{
		SQLite: &SQLiteSource{Path: filepath.Join(t.TempDir(), "db", "state.db"), WorkDir: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || !result.Skipped || !strings.Contains(result.Message, "external") {
		t.Fatalf("result = %+v, want a skip that explains the external datastore", result)
	}
	wantNoArtifact(t, s)
}

func TestSQLiteFileThatIsNotADatabaseFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(path, []byte(strings.Repeat("this is not a database ", 200)), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newStore(t)
	if _, err := Backup(testContext(t), s, prefix, Options{SQLite: &SQLiteSource{Path: path, WorkDir: t.TempDir()}}); err == nil {
		t.Fatal("Backup of a file that is not a database succeeded")
	}
	wantNoArtifact(t, s)
}

func TestSQLitePathWithSpecialCharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data dir #1?x=y")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.db")
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec(t, db, "CREATE TABLE kine (id INTEGER PRIMARY KEY)")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the database was not created at the path with special characters: %v", err)
	}
	s := newStore(t)
	work := filepath.Join(t.TempDir(), "work 'quoted'")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(testContext(t), s, prefix, Options{SQLite: &SQLiteSource{Path: path, WorkDir: work}}); err != nil {
		t.Fatal(err)
	}
}
