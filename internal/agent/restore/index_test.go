package restore

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/fs"
)

func TestABackupWithoutManifestsFailsTheStage(t *testing.T) {
	s, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := newCluster(t, nil)

	result, err := Run(context.Background(), c.disco, c.dyn, s, srcPrefix, s,
		Options{Restore: restoreName, Backup: backupName, Stage: StageAll})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Run returned %v, want the missing descriptor", err)
	}
	if result.OK || result.Message == "" {
		t.Fatalf("result = %+v, want a failure with a message", result)
	}
}

func TestACorruptArchiveFailsTheStageBeforeAnythingIsApplied(t *testing.T) {
	dir := t.TempDir()
	s, err := fs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	writeArtifact(t, s, archiveFiles(t, object("v1", "Namespace", "", "shop"), object("v1", "ConfigMap", "shop", "settings")))
	chunk := filepath.Join(dir, filepath.FromSlash(srcPrefix), layout.ChunkName(layout.ManifestsName, 0))
	data, err := os.ReadFile(chunk)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 0xff
	if err := os.WriteFile(chunk, data, 0o640); err != nil {
		t.Fatal(err)
	}
	c := newCluster(t, nil)

	result, err := Run(context.Background(), c.disco, c.dyn, s, srcPrefix, s,
		Options{Restore: restoreName, Backup: backupName, Spec: spec("shop"), Stage: StageAll})
	if !errors.Is(err, artifact.ErrCorrupt) {
		t.Fatalf("Run returned %v, want the corruption", err)
	}
	if result.OK || len(c.dyn.Actions()) != 0 {
		t.Fatalf("result = %+v after %d requests, want a failure before anything was applied", result, len(c.dyn.Actions()))
	}
}

func TestAnArchiveWithoutAUsableIndexFailsTheStage(t *testing.T) {
	entry := entryOf(t, object("v1", "ConfigMap", "shop", "settings"))
	manifest := file{entry.Path, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: shop\n")}
	index := func(change func(*layout.ManifestIndex)) file {
		idx := layout.ManifestIndex{FormatVersion: layout.FormatVersion, Objects: []layout.ManifestEntry{entry}}
		change(&idx)
		return indexFile(t, idx)
	}
	tests := []struct {
		name  string
		files []file
		want  string
	}{
		{"no index", []file{manifest}, "the archive has no index.json"},
		{"an index that is not JSON", []file{manifest, {layout.ManifestIndexFile, []byte("{")}}, "index.json:"},
		{"an index followed by more data", []file{manifest, {layout.ManifestIndexFile, []byte(`{"formatVersion":1}{}`)}}, "data after the document"},
		{"an index without a format version", []file{manifest, index(func(i *layout.ManifestIndex) { i.FormatVersion = 0 })}, "no format version"},
		{"an index of a newer format", []file{manifest, index(func(i *layout.ManifestIndex) { i.FormatVersion = layout.FormatVersion + 1 })}, "reads up to format 2"},
		{"a record without a name", []file{manifest, index(func(i *layout.ManifestIndex) { i.Objects[0].Name = "" })}, "record 0 is incomplete"},
		{"a record without a path", []file{manifest, index(func(i *layout.ManifestIndex) { i.Objects[0].Path = "" })}, "record 0 is incomplete"},
		{"a record for the index", []file{manifest, index(func(i *layout.ManifestIndex) { i.Objects[0].Path = layout.ManifestIndexFile })}, "names the index itself"},
		{"two records for one file", []file{manifest, index(func(i *layout.ManifestIndex) { i.Objects = append(i.Objects, i.Objects[0]) })}, "more than one record"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newClusterFromFiles(t, nil, tt.files)
			result, err := c.run(Options{Spec: spec("shop")})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Run returned %v, want an error that says %q", err, tt.want)
			}
			if result.OK || len(c.dyn.Actions()) != 0 {
				t.Fatalf("result = %+v after %d requests, want a failure before anything was applied", result, len(c.dyn.Actions()))
			}
		})
	}
}

func TestTheIndexIsFoundInAnArchiveRepackedWithDotPaths(t *testing.T) {
	files := archiveFiles(t, object("v1", "ConfigMap", "shop", "settings"))
	for i := range files {
		files[i].name = "./" + files[i].name
	}
	c := newClusterFromFiles(t, nil, files)

	result, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 1 {
		t.Fatalf("result = %+v, want the object of the repacked archive created", result)
	}
}

// tarOf returns a tar archive of files.
func tarOf(t testing.TB, files ...file) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func FuzzScanIndex(f *testing.F) {
	entry := entryOf(f, object("v1", "ConfigMap", "shop", "settings"))
	index, err := json.Marshal(layout.ManifestIndex{FormatVersion: layout.FormatVersion, Objects: []layout.ManifestEntry{entry}})
	if err != nil {
		f.Fatal(err)
	}
	manifest := file{entry.Path, []byte("apiVersion: v1\nkind: ConfigMap\n")}
	whole := tarOf(f, manifest, file{layout.ManifestIndexFile, index})
	f.Add(whole)
	f.Add(whole[:len(whole)/2])
	f.Add(whole[:600])
	f.Add(tarOf(f, manifest))
	f.Add(tarOf(f, file{layout.ManifestIndexFile, []byte("{")}, file{"./" + layout.ManifestIndexFile, index}))
	f.Add(tarOf(f))
	f.Add([]byte{})
	f.Add([]byte("not a tar archive"))

	f.Fuzz(func(t *testing.T, data []byte) {
		index, err := scanIndex(bytes.NewReader(data))
		if err != nil {
			return
		}
		if index.FormatVersion < 1 || index.FormatVersion > layout.FormatVersion {
			t.Fatalf("an index of format %d was accepted", index.FormatVersion)
		}
	})
}

func FuzzPlan(f *testing.F) {
	var index layout.ManifestIndex
	index.FormatVersion = layout.FormatVersion
	for _, obj := range everyKind() {
		index.Objects = append(index.Objects, entryOf(f, obj))
	}
	whole, err := json.Marshal(index)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(whole)
	f.Add(whole[:len(whole)/2])
	for _, seed := range []string{
		"", "null", "[]", "{}", `{"formatVersion":1}`, `{"formatVersion":2}`, `{"formatVersion":1,"objects":null}`,
		`{"formatVersion":1,"objects":[{}]}`,
		`{"formatVersion":1,"objects":[{"version":"v1","kind":"Namespace","resource":"namespaces","name":"shop","path":"index.json"}]}`,
		`{"formatVersion":1,"objects":[{"version":"v1","kind":"Namespace","resource":"namespaces","namespace":"shop","name":"shop","path":"a"},` +
			`{"group":"apiextensions.k8s.io","version":"v1","kind":"CustomResourceDefinition","resource":"customresourcedefinitions","name":"widgets.example.com","path":"b"},` +
			`{"group":"example.com","version":"v1","kind":"Widget","resource":"widgets","namespace":"shop","name":"w","path":"c"},` +
			`{"version":"v1","kind":"PersistentVolume","resource":"persistentvolumes","name":"pv","path":"d"},` +
			`{"version":"v1","kind":"ConfigMap","resource":"configmaps","namespace":"kube-system","name":"x","path":"e"}]}`,
		`{"formatVersion":1,"objects":[{"version":"v1","kind":"K","resource":"r","name":"n","path":"p"},{"version":"v1","kind":"K","resource":"r","name":"n","path":"p"}]}`,
		`{"formatVersion":1,"objects":"many"}`, `{"formatVersion":1} trailing`,
	} {
		f.Add([]byte(seed))
	}

	var selections []selection
	for _, stage := range []Stage{StagePreVolumes, StagePostVolumes, StageAll} {
		s := restoreEverything()
		r, err := newRunner(nil, nil, nil, "", nil, Options{Restore: restoreName, Stage: stage, Spec: s, OperatorNamespace: "kbo-system"})
		if err != nil {
			f.Fatal(err)
		}
		selections = append(selections, r.sel)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		index, err := decodeIndex(bytes.NewReader(data))
		if err != nil {
			return
		}
		for _, sel := range selections {
			p := newPlan(index, sel)
			planned := 0
			for _, n := range p.pending {
				planned += n
			}
			if planned != len(p.items) || planned > len(index.Objects) {
				t.Fatalf("the plan counts %d objects for %d items of an index with %d records", planned, len(p.items), len(index.Objects))
			}
			for path, it := range p.items {
				if it.entry.Path != path || !sel.includes(it.bucket) {
					t.Fatalf("the plan holds %+v under %q for the stage %s", it, path, sel.stage)
				}
			}
		}
	})
}
