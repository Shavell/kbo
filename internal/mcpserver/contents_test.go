package mcpserver

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/fs"
)

// entry is one entry of a test archive.
type entry struct {
	name     string
	typeflag byte
	mode     int64
	uid, gid int
	body     string
	link     string
}

func tarOf(t testing.TB, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: e.mode, Uid: e.uid, Gid: e.gid, Linkname: e.link,
			ModTime: time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC), Format: tar.FormatPAX}
		if e.typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// manifestArchive returns a manifest archive with the objects and its index.
func manifestArchive(t testing.TB, objects ...layout.ManifestEntry) []byte {
	t.Helper()
	var entries []entry
	for i := range objects {
		o := &objects[i]
		o.Path = layout.ManifestPath(o.Group, o.Resource, o.Namespace, o.Name)
		entries = append(entries, entry{name: o.Path, typeflag: tar.TypeReg, mode: 0o644,
			body: fmt.Sprintf("kind: %s\nmetadata:\n  name: %s\n", o.Kind, o.Name)})
	}
	index, err := json.Marshal(layout.ManifestIndex{FormatVersion: layout.FormatVersion, Cleaned: true, Objects: objects})
	if err != nil {
		t.Fatal(err)
	}
	entries = append(entries, entry{name: layout.ManifestIndexFile, typeflag: tar.TypeReg, mode: 0o644, body: string(index)})
	return tarOf(t, entries...)
}

// storeArtifact writes data as an artifact into prefix.
func storeArtifact(t *testing.T, s store.Store, prefix, name, kind string, data []byte) {
	t.Helper()
	w, err := artifact.NewWriter(context.Background(), s, prefix, name, artifact.Options{ChunkSize: artifact.MinChunkSize})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(layout.Artifact{Kind: kind, Encoding: layout.EncodingTarZstd}); err != nil {
		t.Fatal(err)
	}
}

var shopObjects = []layout.ManifestEntry{
	{Version: "v1", Kind: "Namespace", Resource: "namespaces", Name: "shop"},
	{Group: "apps", Version: "v1", Kind: "Deployment", Resource: "deployments", Namespace: "shop", Name: "web"},
	{Group: "apps", Version: "v1", Kind: "Deployment", Resource: "deployments", Namespace: "shop", Name: "worker"},
	{Version: "v1", Kind: "ConfigMap", Resource: "configmaps", Namespace: "shop", Name: "settings"},
	{Group: "apps", Version: "v1", Kind: "Deployment", Resource: "deployments", Namespace: "blog", Name: "web"},
}

var shopFiles = []entry{
	{name: "./", typeflag: tar.TypeDir, mode: 0o755, uid: 1000, gid: 1000},
	{name: "db/", typeflag: tar.TypeDir, mode: 0o700, uid: 999, gid: 999},
	{name: "db/data.sql", typeflag: tar.TypeReg, mode: 0o600, uid: 999, gid: 999, body: "insert into t values (1);\n"},
	{name: "db/latest", typeflag: tar.TypeSymlink, mode: 0o777, uid: 999, gid: 999, link: "data.sql"},
	{name: "uploads/", typeflag: tar.TypeDir, mode: 0o755, uid: 1000, gid: 1000},
	{name: "uploads/a.png", typeflag: tar.TypeReg, mode: 0o644, uid: 1000, gid: 1000, body: "png"},
	{name: "uploads/b.png", typeflag: tar.TypeReg, mode: 0o644, uid: 1000, gid: 1000, body: "png!"},
}

// contentsFixture is a completed backup "b1" with manifests and one volume
// in a file store, and a server that reads that store. The returned slice
// records the prefixes the server opened the storage for.
func contentsFixture(t *testing.T) (*mcp.ClientSession, *[]string) {
	t.Helper()
	s, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	storeArtifact(t, s, layout.ManifestsPrefix("b1"), layout.ManifestsName, layout.KindManifests, manifestArchive(t, slices.Clone(shopObjects)...))
	storeArtifact(t, s, layout.VolumePrefix("b1", "shop", "data"), layout.VolumeName, layout.KindVolume, tarOf(t, shopFiles...))

	b := backup("b1", "s3", kbov1.BackupPartiallyFailed, t0, nil)
	b.Status.Etcd = &kbov1.EtcdBackupStatus{Phase: kbov1.ComponentSkipped, Message: "not selected"}
	b.Status.Manifests = &kbov1.ManifestsBackupStatus{Phase: kbov1.ComponentCompleted, Objects: 5}
	b.Status.Volumes = &kbov1.VolumesBackupStatus{Phase: kbov1.ComponentPartiallyFailed, Items: []kbov1.VolumeBackupStatus{
		{Namespace: "shop", Name: "data", Phase: kbov1.ComponentCompleted, Files: 7, Bytes: 33},
		{Namespace: "shop", Name: "cache", Phase: kbov1.ComponentFailed, Message: "the pod was evicted"},
	}}
	var prefixes []string
	open := func(_ context.Context, storageName, prefix string) (store.Store, func(), error) {
		if storageName != "s3" {
			return nil, nil, fmt.Errorf("unexpected storage %q", storageName)
		}
		prefixes = append(prefixes, prefix)
		return s, func() {}, nil
	}
	session, _ := connectWith(t, Options{OpenStorage: open}, storage, b)
	return session, &prefixes
}

func TestListBackupContentsReportsThePartsWithoutReadingTheStorage(t *testing.T) {
	session, opened := contentsFixture(t)
	var out BackupContents
	if msg := call(t, session, "list_backup_contents", map[string]any{"backup": "b1"}, &out); msg != "" {
		t.Fatal(msg)
	}
	if out.Backup != "b1" || out.Storage != "s3" || out.Phase != "PartiallyFailed" || out.Objects != nil || out.Files != nil {
		t.Fatalf("contents = %+v", out)
	}
	var parts []string
	for _, p := range out.Parts {
		parts = append(parts, p.Part+":"+p.Namespace+"/"+p.Claim+":"+p.Phase)
	}
	want := []string{"datastore:/:Skipped", "manifests:/:Completed", "volume:shop/data:Completed", "volume:shop/cache:Failed"}
	if !slices.Equal(parts, want) {
		t.Fatalf("parts = %v, want %v", parts, want)
	}
	if len(*opened) != 0 {
		t.Fatalf("the storage was opened for %v", *opened)
	}
}

func TestListBackupContentsListsTheManifestObjects(t *testing.T) {
	session, opened := contentsFixture(t)
	var out BackupContents
	if msg := call(t, session, "list_backup_contents", map[string]any{"backup": "b1", "manifests": true}, &out); msg != "" {
		t.Fatal(msg)
	}
	if out.Objects == nil || out.Objects.Total != 5 || out.Objects.Matching != 5 || len(out.Objects.Objects) != 5 || out.Objects.Truncated {
		t.Fatalf("objects = %+v", out.Objects)
	}
	if got := out.Objects.Objects[1]; got != (ManifestObject{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "shop", Name: "web"}) {
		t.Fatalf("second object = %+v", got)
	}
	if !slices.Equal(*opened, []string{"backups/b1/manifests"}) {
		t.Fatalf("opened %v, want only the manifests' directory", *opened)
	}

	for _, tc := range []struct {
		args      map[string]any
		matching  int
		listed    int
		truncated bool
	}{
		{map[string]any{"namespace": "shop"}, 3, 3, false},
		{map[string]any{"kind": "deployment"}, 3, 3, false},
		{map[string]any{"kind": "deployments.apps", "namespace": "shop"}, 2, 2, false},
		{map[string]any{"kind": "configmaps"}, 1, 1, false},
		{map[string]any{"kind": "Deployment", "limit": 1}, 3, 1, true},
		{map[string]any{"namespace": "nope"}, 0, 0, false},
	} {
		args := map[string]any{"backup": "b1", "manifests": true}
		maps.Copy(args, tc.args)
		var got BackupContents
		if msg := call(t, session, "list_backup_contents", args, &got); msg != "" {
			t.Fatal(msg)
		}
		if o := got.Objects; o.Matching != tc.matching || len(o.Objects) != tc.listed || o.Truncated != tc.truncated || o.Total != 5 {
			t.Errorf("%v: objects = %+v", tc.args, o)
		}
	}
}

func TestListBackupContentsListsTheFilesOfAVolume(t *testing.T) {
	session, opened := contentsFixture(t)
	var out BackupContents
	if msg := call(t, session, "list_backup_contents", map[string]any{"backup": "b1", "volume": "shop/data"}, &out); msg != "" {
		t.Fatal(msg)
	}
	if out.Files == nil || out.Files.Volume != "shop/data" || len(out.Files.Files) != len(shopFiles) || out.Files.Truncated {
		t.Fatalf("files = %+v", out.Files)
	}
	want := []VolumeFile{
		{Path: ".", Type: "dir", Mode: "0755", UID: 1000, GID: 1000, Modified: "2026-12-01T02:00:00Z"},
		{Path: "db", Type: "dir", Mode: "0700", UID: 999, GID: 999, Modified: "2026-12-01T02:00:00Z"},
		{Path: "db/data.sql", Type: "file", Size: 26, Mode: "0600", UID: 999, GID: 999, Modified: "2026-12-01T02:00:00Z"},
		{Path: "db/latest", Type: "symlink", Mode: "0777", UID: 999, GID: 999, Modified: "2026-12-01T02:00:00Z", Link: "data.sql"},
	}
	if !slices.Equal(out.Files.Files[:4], want) {
		t.Fatalf("files = %+v\nwant %+v", out.Files.Files[:4], want)
	}
	if !slices.Equal(*opened, []string{"backups/b1/volumes/shop/data"}) {
		t.Fatalf("opened %v, want only the volume's directory", *opened)
	}

	call(t, session, "list_backup_contents", map[string]any{"backup": "b1", "volume": "shop/data", "pathPrefix": "/uploads/"}, &out)
	if len(out.Files.Files) != 2 || out.Files.Files[0].Path != "uploads/a.png" || out.Files.Truncated {
		t.Fatalf("files below uploads/ = %+v", out.Files)
	}
	call(t, session, "list_backup_contents", map[string]any{"backup": "b1", "volume": "shop/data", "limit": 2}, &out)
	if len(out.Files.Files) != 2 || !out.Files.Truncated {
		t.Fatalf("limited files = %+v", out.Files)
	}
}

func TestListBackupContentsRefusals(t *testing.T) {
	session, _ := contentsFixture(t)
	for args, want := range map[string]string{
		`{"backup":"nope"}`:                         `Backup "nope" does not exist`,
		`{"backup":"b1","volume":"data"}`:           "want <namespace>/<claim>",
		`{"backup":"b1","volume":"shop/other"}`:     "has no volume shop/other",
		`{"backup":"b1","volume":"shop/cache"}`:     "was not stored (Failed)",
		`{"backup":"b1","volume":"shop/data/more"}`: "has no volume",
	} {
		var m map[string]any
		if err := json.Unmarshal([]byte(args), &m); err != nil {
			t.Fatal(err)
		}
		if msg := call(t, session, "list_backup_contents", m, nil); !strings.Contains(msg, want) {
			t.Errorf("%s: error %q, want %q", args, msg, want)
		}
	}

	// Without access to storages only the parts are listed.
	plain, _ := connectWith(t, Options{}, backup("b2", "s3", kbov1.BackupCompleted, t0, nil))
	if msg := call(t, plain, "list_backup_contents", map[string]any{"backup": "b2", "manifests": true}, nil); !strings.Contains(msg, "does not read storages") {
		t.Fatalf("listing without storage access: %q", msg)
	}
}

func TestListManifestObjectsRefusesDamagedArchives(t *testing.T) {
	index := func(doc string) []byte {
		return tarOf(t, entry{name: "namespaces/a/core/configmaps/x.yaml", typeflag: tar.TypeReg, body: "x"},
			entry{name: layout.ManifestIndexFile, typeflag: tar.TypeReg, body: doc})
	}
	for name, archive := range map[string][]byte{
		"no index":           tarOf(t, entry{name: "namespaces/a/core/configmaps/x.yaml", typeflag: tar.TypeReg, body: "x"}),
		"no format version":  index(`{"objects":[]}`),
		"a newer format":     index(`{"formatVersion":99,"objects":[]}`),
		"an incomplete item": index(`{"formatVersion":1,"objects":[{"kind":"ConfigMap"}]}`),
		"not JSON":           index(`formatVersion`),
		"an array":           index(`[]`),
		"objects not a list": index(`{"formatVersion":1,"objects":5}`),
		"not a tar archive":  []byte("hello"),
	} {
		if _, err := listManifestObjects(bytes.NewReader(archive), objectFilter{}, 10); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, doc := range []string{
		`{"formatVersion":1,"failed":[{"resource":"x","message":"y"}],"objects":[]}`,
		// The manifests agent writes a nil slice when nothing matched.
		`{"formatVersion":1,"cleaned":true,"objects":null}`,
	} {
		got, err := listManifestObjects(bytes.NewReader(index(doc)), objectFilter{}, 10)
		if err != nil || got.Total != 0 || got.Objects == nil {
			t.Fatalf("empty index %s = %+v, %v", doc, got, err)
		}
	}
}

func TestClipKeepsCharactersWhole(t *testing.T) {
	long := strings.Repeat("ğ", maxPathLength)
	got := clip(long)
	if len(got) > maxPathLength+len("…") || !strings.HasSuffix(got, "…") || !utf8.ValidString(got) {
		t.Fatalf("clip gave %d bytes, valid=%v", len(got), utf8.ValidString(got))
	}
}

// FuzzListManifestObjects checks that no archive makes the listing panic,
// exceed its limit or report inconsistent counts.
func FuzzListManifestObjects(f *testing.F) {
	f.Add(manifestArchive(f, slices.Clone(shopObjects)...), "", "", 2)
	f.Add(manifestArchive(f, slices.Clone(shopObjects)...), "shop", "Deployment", 1)
	f.Add(tarOf(f, entry{name: layout.ManifestIndexFile, typeflag: tar.TypeReg, body: `{"formatVersion":1,"objects":[{}]}`}), "", "", 5)
	f.Add([]byte{}, "", "", 1)
	f.Fuzz(func(t *testing.T, archive []byte, namespace, kind string, limit int) {
		limit = 1 + abs(limit)%50
		got, err := listManifestObjects(bytes.NewReader(archive), objectFilter{namespace: namespace, kind: kind}, limit)
		if err != nil {
			return
		}
		if len(got.Objects) > limit || got.Matching > got.Total || len(got.Objects) > got.Matching ||
			got.Truncated != (got.Matching > len(got.Objects)) {
			t.Fatalf("inconsistent listing: %d listed, %d matching, %d total, truncated %v (limit %d)",
				len(got.Objects), got.Matching, got.Total, got.Truncated, limit)
		}
	})
}

// FuzzListVolumeFiles checks that no archive makes the listing panic or
// exceed its limit, and that every listed path has the prefix.
func FuzzListVolumeFiles(f *testing.F) {
	f.Add(tarOf(f, shopFiles...), "", 3)
	f.Add(tarOf(f, shopFiles...), "uploads", 10)
	f.Add([]byte("not a tar archive"), "", 1)
	f.Fuzz(func(t *testing.T, archive []byte, prefix string, limit int) {
		limit = 1 + abs(limit)%50
		got, err := listVolumeFiles(bytes.NewReader(archive), prefix, limit)
		if err != nil {
			return
		}
		if len(got.Files) > limit || (got.Truncated && len(got.Files) != limit) {
			t.Fatalf("%d files listed, truncated %v, limit %d", len(got.Files), got.Truncated, limit)
		}
		want := strings.TrimPrefix(strings.TrimPrefix(prefix, "./"), "/")
		for _, file := range got.Files {
			if len(file.Path) <= maxPathLength && !strings.HasPrefix(file.Path, want) {
				t.Fatalf("%q does not start with %q", file.Path, want)
			}
			if file.Size < 0 {
				t.Fatalf("%q has size %d", file.Path, file.Size)
			}
		}
	})
}

func abs(n int) int {
	if n < 0 {
		if n == -n { // the smallest int
			return 0
		}
		return -n
	}
	return n
}
