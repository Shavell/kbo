package restore

import (
	"archive/tar"
	"context"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/fs"
)

const (
	srcPrefix   = "backups/nightly/manifests"
	restoreName = "r1"
	backupName  = "nightly"
)

// plurals maps the kinds the tests use to their resource names.
var plurals = map[string]string{
	"Namespace":                      "namespaces",
	"CustomResourceDefinition":       "customresourcedefinitions",
	"StorageClass":                   "storageclasses",
	"PersistentVolume":               "persistentvolumes",
	"PersistentVolumeClaim":          "persistentvolumeclaims",
	"ServiceAccount":                 "serviceaccounts",
	"Secret":                         "secrets",
	"ConfigMap":                      "configmaps",
	"LimitRange":                     "limitranges",
	"ResourceQuota":                  "resourcequotas",
	"PriorityClass":                  "priorityclasses",
	"ClusterRole":                    "clusterroles",
	"ClusterRoleBinding":             "clusterrolebindings",
	"Role":                           "roles",
	"RoleBinding":                    "rolebindings",
	"Service":                        "services",
	"Ingress":                        "ingresses",
	"Deployment":                     "deployments",
	"StatefulSet":                    "statefulsets",
	"DaemonSet":                      "daemonsets",
	"Job":                            "jobs",
	"CronJob":                        "cronjobs",
	"ValidatingWebhookConfiguration": "validatingwebhookconfigurations",
	"APIService":                     "apiservices",
	"IngressClass":                   "ingressclasses",
	"ComponentStatus":                "componentstatuses",
	"Widget":                         "widgets",
	"BackupStorage":                  "backupstorages",
	"BackupSchedule":                 "backupschedules",
}

// defaultResources is what the fake cluster serves unless a test says
// otherwise: every kind of plurals in the version the tests store.
var defaultResources = map[string][]string{
	"v1": {"namespaces", "persistentvolumes", "persistentvolumeclaims", "serviceaccounts", "secrets",
		"configmaps", "limitranges", "resourcequotas", "services", "componentstatuses"},
	"apiextensions.k8s.io/v1":         {"customresourcedefinitions"},
	"storage.k8s.io/v1":               {"storageclasses"},
	"scheduling.k8s.io/v1":            {"priorityclasses"},
	"rbac.authorization.k8s.io/v1":    {"clusterroles", "clusterrolebindings", "roles", "rolebindings"},
	"networking.k8s.io/v1":            {"ingresses", "ingressclasses"},
	"apps/v1":                         {"deployments", "statefulsets", "daemonsets"},
	"batch/v1":                        {"jobs", "cronjobs"},
	"admissionregistration.k8s.io/v1": {"validatingwebhookconfigurations"},
	"apiregistration.k8s.io/v1":       {"apiservices"},
	"example.com/v1":                  {"widgets"},
	"example.org/v1":                  {"gadgets"},
}

// object returns a minimal object. Tests add what they need to the map.
func object(apiVersion, kind, namespace, name string) map[string]any {
	metadata := map[string]any{"name": name}
	if namespace != "" {
		metadata["namespace"] = namespace
	}
	return map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": metadata}
}

// labelled sets the labels of obj and returns it.
func labelled(obj map[string]any, labels map[string]any) map[string]any {
	obj["metadata"].(map[string]any)["labels"] = labels
	return obj
}

// entryOf returns the index record of obj.
func entryOf(t testing.TB, obj map[string]any) layout.ManifestEntry {
	t.Helper()
	u := unstructured.Unstructured{Object: obj}
	gvk := u.GroupVersionKind()
	resource, ok := plurals[gvk.Kind]
	if !ok {
		t.Fatalf("the test fixture does not know the resource name of kind %s", gvk.Kind)
	}
	return layout.ManifestEntry{
		Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, Resource: resource,
		Namespace: u.GetNamespace(), Name: u.GetName(),
		Path: layout.ManifestPath(gvk.Group, resource, u.GetNamespace(), u.GetName()),
	}
}

// file is one entry of a manifest archive.
type file struct {
	name string
	data []byte
}

// writeArtifact stores files as the manifests artifact of the backup.
func writeArtifact(t *testing.T, s store.Store, files []file) {
	t.Helper()
	w, err := artifact.NewWriter(context.Background(), s, srcPrefix, layout.ManifestsName, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(w)
	for _, f := range files {
		hdr := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(layout.Artifact{Kind: layout.KindManifests, Encoding: layout.EncodingTarZstd}); err != nil {
		t.Fatal(err)
	}
}

// archiveFiles returns the files of an archive that holds objs the way the
// manifests agent writes it: one YAML file per object, sorted by path, and
// the index last.
func archiveFiles(t *testing.T, objs ...map[string]any) []file {
	t.Helper()
	index := layout.ManifestIndex{FormatVersion: layout.FormatVersion, KubernetesVersion: "v1.33.1", Cleaned: true}
	var files []file
	for _, obj := range objs {
		data, err := yaml.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		e := entryOf(t, obj)
		index.Objects = append(index.Objects, e)
		files = append(files, file{e.Path, data})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	sort.Slice(index.Objects, func(i, j int) bool { return index.Objects[i].Path < index.Objects[j].Path })
	return append(files, indexFile(t, index))
}

func indexFile(t *testing.T, index layout.ManifestIndex) file {
	t.Helper()
	data, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	return file{layout.ManifestIndexFile, data}
}

// cluster is a fake cluster and a storage with the backup.
type cluster struct {
	t     *testing.T
	store *fs.Store
	dyn   *dynamicfake.FakeDynamicClient
	disco *discoveryfake.FakeDiscovery
}

// newCluster returns a cluster that serves defaultResources and holds
// existing, and a storage whose backup holds objs.
func newCluster(t *testing.T, existing []map[string]any, objs ...map[string]any) *cluster {
	t.Helper()
	return newClusterFromFiles(t, existing, archiveFiles(t, objs...))
}

// newClusterFromFiles is newCluster for a backup whose archive holds
// exactly files.
func newClusterFromFiles(t *testing.T, existing []map[string]any, files []file) *cluster {
	t.Helper()
	s, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	writeArtifact(t, s, files)

	var have []runtime.Object
	for _, obj := range existing {
		have = append(have, &unstructured.Unstructured{Object: obj})
	}
	c := &cluster{
		t:     t,
		store: s,
		dyn:   dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), have...),
		disco: &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{}},
	}
	// Go randomizes map order; discovery reports the first version of a
	// group as the preferred one, so the lists need a fixed order.
	groupVersions := make([]string, 0, len(defaultResources))
	for gv := range defaultResources {
		groupVersions = append(groupVersions, gv)
	}
	sort.Strings(groupVersions)
	for _, gv := range groupVersions {
		c.serve(gv, defaultResources[gv]...)
	}
	return c
}

// serve makes the cluster serve resources in a group version. The first
// version served of a group is its preferred one.
func (c *cluster) serve(groupVersion string, resources ...string) {
	list := &metav1.APIResourceList{GroupVersion: groupVersion}
	for _, r := range resources {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: r})
	}
	c.disco.Resources = append(c.disco.Resources, list)
}

// stopServing removes a group version from discovery.
func (c *cluster) stopServing(groupVersion string) {
	var kept []*metav1.APIResourceList
	for _, list := range c.disco.Resources {
		if list.GroupVersion != groupVersion {
			kept = append(kept, list)
		}
	}
	c.disco.Resources = kept
}

// establishDefinitions lets every CustomResourceDefinition read from the
// cluster report the condition Established, as an API server does shortly
// after one was created.
func (c *cluster) establishDefinitions() {
	c.dyn.PrependReactor("get", "customresourcedefinitions", func(action clienttesting.Action) (bool, runtime.Object, error) {
		name := action.(clienttesting.GetAction).GetName()
		obj := object("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", name)
		obj["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Established", "status": "True"}}}
		return true, &unstructured.Unstructured{Object: obj}, nil
	})
}

// run runs a stage against the cluster.
func (c *cluster) run(opts Options) (agent.Result, error) {
	c.t.Helper()
	opts.Restore, opts.Backup = restoreName, backupName
	if opts.Stage == "" {
		opts.Stage = StageAll
	}
	return Run(context.Background(), c.disco, c.dyn, c.store, srcPrefix, c.store, opts)
}

// created lists the objects the run sent a create for, in order, each as
// "<resource> <name>" or "<resource> <namespace>/<name>".
func (c *cluster) created() []string {
	var names []string
	for _, action := range c.dyn.Actions() {
		create, ok := action.(clienttesting.CreateAction)
		if !ok || action.GetVerb() != "create" {
			continue
		}
		u := create.GetObject().(*unstructured.Unstructured)
		name := u.GetName()
		if action.GetNamespace() != "" {
			name = action.GetNamespace() + "/" + name
		}
		names = append(names, action.GetResource().Resource+" "+name)
	}
	return names
}

// get reads an object from the cluster.
func (c *cluster) get(gvr schema.GroupVersionResource, namespace, name string) *unstructured.Unstructured {
	c.t.Helper()
	obj, err := c.dyn.Resource(gvr).Namespace(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		c.t.Fatalf("get %s %s/%s: %v", gvr.Resource, namespace, name, err)
	}
	return obj
}

// report reads the report a stage wrote.
func (c *cluster) report(stage Stage) layout.Report {
	c.t.Helper()
	rc, _, err := c.store.Get(context.Background(), layout.ReportKey(restoreName, string(stage)))
	if err != nil {
		c.t.Fatal(err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		c.t.Fatal(err)
	}
	var report layout.Report
	if err := json.Unmarshal(data, &report); err != nil {
		c.t.Fatalf("the report is not JSON: %v\n%s", err, data)
	}
	return report
}

// spec returns a RestoreSpec that restores the given namespaces.
func spec(namespaces ...string) kbov1.RestoreSpec {
	return kbov1.RestoreSpec{NamespaceFilter: kbov1.NamespaceFilter{IncludedNamespaces: namespaces}}
}

// joined renders a list for a failure message.
func joined(list []string) string { return "\n  " + strings.Join(list, "\n  ") }

var (
	gvrNamespaces  = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	gvrConfigMaps  = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	gvrDeployments = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
)
