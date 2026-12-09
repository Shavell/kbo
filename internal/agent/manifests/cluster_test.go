package manifests

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/fs"
)

const prefix = "backups/b1/manifests"

var (
	readVerbs  = metav1.Verbs{"create", "delete", "get", "list", "patch", "update", "watch"}
	watchVerbs = metav1.Verbs{"get", "watch"}
)

// served is what the test cluster's discovery answers: the resources the
// tests export and, next to them, the ones an export must pass over.
var served = []*metav1.APIResourceList{
	{GroupVersion: "v1", APIResources: []metav1.APIResource{
		{Name: "namespaces", Kind: "Namespace", Verbs: readVerbs},
		{Name: "namespaces/status", Kind: "Namespace", Verbs: metav1.Verbs{"get", "patch", "update"}},
		{Name: "nodes", Kind: "Node", Verbs: readVerbs},
		{Name: "componentstatuses", Kind: "ComponentStatus", Verbs: metav1.Verbs{"get", "list"}},
		{Name: "persistentvolumes", Kind: "PersistentVolume", Verbs: readVerbs},
		{Name: "bindings", Kind: "Binding", Namespaced: true, Verbs: metav1.Verbs{"create"}},
		{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: readVerbs},
		{Name: "endpoints", Kind: "Endpoints", Namespaced: true, Verbs: readVerbs},
		{Name: "events", Kind: "Event", Namespaced: true, Verbs: readVerbs},
		{Name: "pods", Kind: "Pod", Namespaced: true, Verbs: readVerbs},
		{Name: "pods/log", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get"}},
		{Name: "pods/status", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get", "list", "patch", "update"}},
		{Name: "secrets", Kind: "Secret", Namespaced: true, Verbs: readVerbs},
		{Name: "services", Kind: "Service", Namespaced: true, Verbs: readVerbs},
	}},
	{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{
		{Name: "controllerrevisions", Kind: "ControllerRevision", Namespaced: true, Verbs: readVerbs},
		{Name: "deployments", Kind: "Deployment", Namespaced: true, Verbs: readVerbs},
		{Name: "replicasets", Kind: "ReplicaSet", Namespaced: true, Verbs: readVerbs},
	}},
	{GroupVersion: "batch/v1", APIResources: []metav1.APIResource{
		{Name: "jobs", Kind: "Job", Namespaced: true, Verbs: readVerbs},
	}},
	{GroupVersion: "rbac.authorization.k8s.io/v1", APIResources: []metav1.APIResource{
		{Name: "clusterroles", Kind: "ClusterRole", Verbs: readVerbs},
	}},
	{GroupVersion: "events.k8s.io/v1", APIResources: []metav1.APIResource{
		{Name: "events", Kind: "Event", Namespaced: true, Verbs: readVerbs},
	}},
	{GroupVersion: "coordination.k8s.io/v1", APIResources: []metav1.APIResource{
		{Name: "leases", Kind: "Lease", Namespaced: true, Verbs: readVerbs},
	}},
	{GroupVersion: "metrics.k8s.io/v1beta1", APIResources: []metav1.APIResource{
		{Name: "nodes", Kind: "NodeMetrics", Verbs: metav1.Verbs{"get", "list"}},
		{Name: "pods", Kind: "PodMetrics", Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
	}},
	{GroupVersion: "apiregistration.k8s.io/v1", APIResources: []metav1.APIResource{
		{Name: "apiservices", Kind: "APIService", Verbs: readVerbs},
	}},
	{GroupVersion: "flowcontrol.apiserver.k8s.io/v1", APIResources: []metav1.APIResource{
		{Name: "flowschemas", Kind: "FlowSchema", Verbs: readVerbs},
		{Name: "prioritylevelconfigurations", Kind: "PriorityLevelConfiguration", Verbs: readVerbs},
	}},
	{GroupVersion: "kbo.kubebench.io/v1alpha1", APIResources: []metav1.APIResource{
		{Name: "backups", Kind: "Backup", Verbs: readVerbs},
		{Name: "backupstorages", Kind: "BackupStorage", Verbs: readVerbs},
		{Name: "restores", Kind: "Restore", Verbs: readVerbs},
	}},
	{GroupVersion: "example.com/v1", APIResources: []metav1.APIResource{
		{Name: "backups", Kind: "Backup", Namespaced: true, Verbs: readVerbs},
		{Name: "streams", Kind: "Stream", Namespaced: true, Verbs: watchVerbs},
		{Name: "tickets", Kind: "Ticket", Namespaced: true, Verbs: metav1.Verbs{"list", "watch"}},
		{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: readVerbs},
	}},
}

// cluster is a fake cluster: discovery that answers with served, and a
// dynamic client that holds the objects.
type cluster struct {
	disco *discoveryfake.FakeDiscovery
	dyn   *dynamicfake.FakeDynamicClient
}

// newCluster returns a cluster that holds the objects, given as YAML.
func newCluster(t *testing.T, objects ...string) *cluster {
	t.Helper()
	listKinds := map[schema.GroupVersionResource]string{}
	resources := map[schema.GroupVersionKind]schema.GroupVersionResource{}
	for _, list := range served {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range list.APIResources {
			if _, known := resources[gv.WithKind(r.Kind)]; known {
				continue // a subresource
			}
			listKinds[gv.WithResource(r.Name)] = r.Kind + "List"
			resources[gv.WithKind(r.Kind)] = gv.WithResource(r.Name)
		}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds)
	for _, text := range objects {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(text), &obj.Object); err != nil {
			t.Fatal(err)
		}
		gvr, known := resources[obj.GroupVersionKind()]
		if !known {
			t.Fatalf("the test cluster does not serve %s", obj.GroupVersionKind())
		}
		if err := dyn.Tracker().Create(gvr, obj, obj.GetNamespace()); err != nil {
			t.Fatal(err)
		}
	}
	disco := &discoveryfake.FakeDiscovery{
		Fake:               &clienttesting.Fake{Resources: served},
		FakedServerVersion: &version.Info{GitVersion: "v1.37.3"},
	}
	return &cluster{disco: disco, dyn: dyn}
}

func newStore(t *testing.T) store.Store {
	t.Helper()
	s, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// archived is a manifests artifact read back from a storage.
type archived struct {
	descriptor layout.Artifact
	// headers and contents of the entries, in the order of the archive.
	headers  []*tar.Header
	contents map[string]string
	index    layout.ManifestIndex
}

// paths returns the names of the entries, in the order of the archive.
func (a archived) paths() []string {
	paths := make([]string, len(a.headers))
	for i, h := range a.headers {
		paths[i] = h.Name
	}
	return paths
}

// readArchive opens the artifact in prefix the way a restore does, which
// verifies every checksum, and reads the whole archive.
func readArchive(t *testing.T, s store.Store) archived {
	t.Helper()
	descriptor, r, err := artifact.Open(context.Background(), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	a := archived{descriptor: descriptor, contents: map[string]string{}}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		a.headers = append(a.headers, h)
		a.contents[h.Name] = string(data)
	}
	if err := json.Unmarshal([]byte(a.contents[layout.ManifestIndexFile]), &a.index); err != nil {
		t.Fatalf("index.json of the archive: %v", err)
	}
	return a
}

// Objects of the test clusters.
const (
	namespaceShop = `{apiVersion: v1, kind: Namespace, metadata: {name: shop, uid: 5e1f}, spec: {finalizers: [kubernetes]}, status: {phase: Active}}`
	// "shop-eu/" sorts before "shop/", though "shop" sorts before "shop-eu".
	namespaceShopEU = `{apiVersion: v1, kind: Namespace, metadata: {name: shop-eu, labels: {region: eu}}}`
	namespaceTools  = `{apiVersion: v1, kind: Namespace, metadata: {name: tools}}`

	configMapApp = `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app
  namespace: shop
  labels: {app: shop}
data: {mode: fast}
`
	deploymentWeb = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: shop
  labels: {app: shop}
  annotations: {deployment.kubernetes.io/revision: "3", team: payments}
spec:
  replicas: 2
status: {readyReplicas: 2}
`
	serviceWeb = `
apiVersion: v1
kind: Service
metadata:
  name: web
  namespace: shop
  uid: 0b1c
  resourceVersion: "812"
  creationTimestamp: "2026-11-01T10:00:00Z"
  managedFields:
  - manager: kubectl
spec:
  clusterIP: 10.43.0.17
  clusterIPs: [10.43.0.17]
  ipFamilies: [IPv4]
  ipFamilyPolicy: SingleStack
  ports:
  - {port: 80, targetPort: 8080}
  selector: {app: shop}
status: {loadBalancer: {}}
`
	widgetShop = `
apiVersion: example.com/v1
kind: Widget
metadata: {name: w0, namespace: shop}
spec: {size: 2}
`
	widgetEU = `
apiVersion: example.com/v1
kind: Widget
metadata: {name: w1, namespace: shop-eu, labels: {app: shop}}
spec: {size: 3}
`
	widgetTools = `
apiVersion: example.com/v1
kind: Widget
metadata: {name: w2, namespace: tools}
spec: {size: 1}
`
	clusterRoleReader = `
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: reader, labels: {app: shop}}
rules:
- {apiGroups: [""], resources: [pods], verbs: [get, list]}
`
)
