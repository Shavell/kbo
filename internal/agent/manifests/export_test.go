package manifests

import (
	"archive/tar"
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/layout"
)

func TestExportStoresTheClusterAsASortedArchive(t *testing.T) {
	c := newCluster(t, namespaceShop, namespaceShopEU, configMapApp, deploymentWeb, serviceWeb, widgetEU, clusterRoleReader)
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Version: "v0.1.0"})
	if err != nil {
		t.Fatal(err)
	}
	a := readArchive(t, s)

	wantPaths := []string{
		"cluster/core/namespaces/shop-eu.yaml",
		"cluster/core/namespaces/shop.yaml",
		"cluster/rbac.authorization.k8s.io/clusterroles/reader.yaml",
		"namespaces/shop-eu/example.com/widgets/w1.yaml",
		"namespaces/shop/apps/deployments/web.yaml",
		"namespaces/shop/core/configmaps/app.yaml",
		"namespaces/shop/core/services/web.yaml",
		"index.json",
	}
	if got := a.paths(); !slices.Equal(got, wantPaths) {
		t.Fatalf("the archive holds\n%q\nwant\n%q", got, wantPaths)
	}
	if objects := wantPaths[:len(wantPaths)-1]; !slices.IsSorted(objects) {
		t.Fatalf("the test expects files that are not sorted by path: %q", objects)
	}

	wantService := `apiVersion: v1
kind: Service
metadata:
  name: web
  namespace: shop
spec:
  ports:
  - port: 80
    targetPort: 8080
  selector:
    app: shop
`
	if got := a.contents["namespaces/shop/core/services/web.yaml"]; got != wantService {
		t.Errorf("the cleaned Service is stored as\n%s\nwant\n%s", got, wantService)
	}

	wantIndex := layout.ManifestIndex{
		FormatVersion:     layout.BaseFormatVersion,
		KubernetesVersion: "v1.37.3",
		Cleaned:           true,
		Objects: []layout.ManifestEntry{
			{Version: "v1", Kind: "Namespace", Resource: "namespaces", Name: "shop-eu", Path: wantPaths[0]},
			{Version: "v1", Kind: "Namespace", Resource: "namespaces", Name: "shop", Path: wantPaths[1]},
			{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole", Resource: "clusterroles", Name: "reader", Path: wantPaths[2]},
			{Group: "example.com", Version: "v1", Kind: "Widget", Resource: "widgets", Namespace: "shop-eu", Name: "w1", Path: wantPaths[3]},
			{Group: "apps", Version: "v1", Kind: "Deployment", Resource: "deployments", Namespace: "shop", Name: "web", Path: wantPaths[4]},
			{Version: "v1", Kind: "ConfigMap", Resource: "configmaps", Namespace: "shop", Name: "app", Path: wantPaths[5]},
			{Version: "v1", Kind: "Service", Resource: "services", Namespace: "shop", Name: "web", Path: wantPaths[6]},
		},
	}
	if !reflect.DeepEqual(a.index, wantIndex) {
		t.Errorf("index.json =\n%+v\nwant\n%+v", a.index, wantIndex)
	}

	wantResult := agent.Result{
		OK:            true,
		Objects:       7,
		Namespaces:    2,
		ResourceTypes: 6,
		StoredBytes:   a.descriptor.StoredBytes,
		Bytes:         a.descriptor.Bytes,
	}
	if !reflect.DeepEqual(result, wantResult) {
		t.Errorf("Export = %+v, want %+v", result, wantResult)
	}
	if result.StoredBytes == 0 || result.Bytes == 0 {
		t.Errorf("Export reports %d stored and %d plain bytes, want both set", result.StoredBytes, result.Bytes)
	}
}

func TestExportDescribesTheArchiveInTheDescriptor(t *testing.T) {
	c := newCluster(t, namespaceShop, namespaceShopEU, configMapApp, widgetEU)
	s := newStore(t)

	if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Version: "v0.1.0"}); err != nil {
		t.Fatal(err)
	}
	d := readArchive(t, s).descriptor

	if d.Kind != layout.KindManifests || d.Encoding != layout.EncodingTarZstd || d.Version != "v0.1.0" {
		t.Errorf("descriptor is kind %q, encoding %q, version %q; want %q, %q, v0.1.0",
			d.Kind, d.Encoding, d.Version, layout.KindManifests, layout.EncodingTarZstd)
	}
	if len(d.Chunks) != 1 || d.Chunks[0].Name != layout.ChunkName(layout.ManifestsName, 0) {
		t.Errorf("descriptor lists the chunks %+v, want one called %s", d.Chunks, layout.ChunkName(layout.ManifestsName, 0))
	}
	want := layout.ManifestsDetails{Objects: 4, Namespaces: 2, ResourceTypes: 3, Cleaned: true}
	if d.Manifests == nil || *d.Manifests != want {
		t.Errorf("descriptor details = %+v, want %+v", d.Manifests, want)
	}
	if d.Etcd != nil || d.Volume != nil || d.WarningCount != 0 || len(d.Warnings) != 0 {
		t.Errorf("descriptor carries details of another kind or warnings: %+v", d)
	}
}

func TestExportWritesPlainFilesWithOneModificationTime(t *testing.T) {
	c := newCluster(t, namespaceShop, configMapApp, deploymentWeb)
	s := newStore(t)

	if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{}); err != nil {
		t.Fatal(err)
	}
	a := readArchive(t, s)

	if len(a.headers) != 4 {
		t.Fatalf("the archive holds %q, want three objects and the index", a.paths())
	}
	first := a.headers[0]
	if first.ModTime.Before(a.descriptor.StartTime.Add(-time.Second)) || first.ModTime.After(a.descriptor.CompletionTime) {
		t.Errorf("entries are dated %v, want the start of the export (%v)", first.ModTime, a.descriptor.StartTime)
	}
	for _, h := range a.headers {
		if h.Typeflag != tar.TypeReg || h.Mode != 0o644 || h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" {
			t.Errorf("%s is type %q, mode %o, owner %d:%d (%q:%q); want a regular file, 644, 0:0 without names",
				h.Name, h.Typeflag, h.Mode, h.Uid, h.Gid, h.Uname, h.Gname)
		}
		if !h.ModTime.Equal(first.ModTime) {
			t.Errorf("%s is dated %v, the first entry %v; want one time for all", h.Name, h.ModTime, first.ModTime)
		}
	}
}

func TestExportOfAnEmptyClusterIsAnArchiveWithOnlyTheIndex(t *testing.T) {
	c := newCluster(t)
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := readArchive(t, s)

	if got := a.paths(); !slices.Equal(got, []string{"index.json"}) {
		t.Fatalf("the archive holds %q, want only index.json", got)
	}
	if a.contents["index.json"] == "" || a.index.Objects == nil || len(a.index.Objects) != 0 {
		t.Errorf("index.json lists the objects as %v, want an empty list", a.index.Objects)
	}
	if !result.OK || result.Objects != 0 || result.Warnings != 0 {
		t.Errorf("Export = %+v, want ok without objects and warnings", result)
	}
}
