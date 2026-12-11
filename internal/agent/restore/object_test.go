package restore

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
)

func TestEveryRestoredObjectCarriesTheRestoreLabel(t *testing.T) {
	c := newCluster(t, nil,
		object("v1", "Namespace", "", "shop"),
		labelled(object("v1", "ConfigMap", "shop", "settings"), map[string]any{"app": "web"}))

	if _, err := c.run(Options{Spec: spec("shop")}); err != nil {
		t.Fatal(err)
	}
	if got := c.get(gvrNamespaces, "", "shop").GetLabels(); got[kbov1.LabelRestore] != restoreName {
		t.Errorf("the namespace has the labels %v, want %s=%s among them", got, kbov1.LabelRestore, restoreName)
	}
	got := c.get(gvrConfigMaps, "shop", "settings").GetLabels()
	if got[kbov1.LabelRestore] != restoreName || got["app"] != "web" || len(got) != 2 {
		t.Errorf("the config map has the labels %v, want its own and %s=%s", got, kbov1.LabelRestore, restoreName)
	}
}

func TestFieldsOnlyAServerSetsAreNotSentEvenFromAnUncleanedBackup(t *testing.T) {
	stored := object("v1", "ConfigMap", "shop", "settings")
	metadata := stored["metadata"].(map[string]any)
	metadata["resourceVersion"] = "4711"
	metadata["uid"] = "0b1c5a52-9c3d-4d0a-8f43-0c7e3a1f8a55"
	metadata["creationTimestamp"] = "2026-01-02T03:04:05Z"
	metadata["managedFields"] = []any{map[string]any{"manager": "someone"}}
	metadata["ownerReferences"] = []any{map[string]any{"kind": "Deployment", "name": "web"}}
	metadata["annotations"] = map[string]any{"note": "kept"}
	stored["status"] = map[string]any{"phase": "Active"}
	stored["data"] = map[string]any{"colour": "blue"}
	c := newCluster(t, nil, stored)

	if _, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes}); err != nil {
		t.Fatal(err)
	}
	got := c.get(gvrConfigMaps, "shop", "settings").Object
	want := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":        "settings",
			"namespace":   "shop",
			"annotations": map[string]any{"note": "kept"},
			"labels":      map[string]any{kbov1.LabelRestore: restoreName},
		},
		"data": map[string]any{"colour": "blue"},
	}
	gotYAML, _ := yaml.Marshal(got)
	wantYAML, _ := yaml.Marshal(want)
	if string(gotYAML) != string(wantYAML) {
		t.Fatalf("the cluster received\n%s\nwant\n%s", gotYAML, wantYAML)
	}
}

func TestObjectsAreCleanedBeforeTheyAreApplied(t *testing.T) {
	stored := object("v1", "ConfigMap", "shop", "settings")
	stored["metadata"].(map[string]any)["annotations"] = map[string]any{"noise": "yes"}
	c := newCluster(t, nil, stored)

	var cleaned []string
	clean := func(obj map[string]any) map[string]any {
		cleaned = append(cleaned, obj["kind"].(string))
		delete(obj["metadata"].(map[string]any), "annotations")
		return obj
	}
	if _, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes, Clean: clean}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cleaned, []string{"ConfigMap"}) {
		t.Fatalf("the cleaning saw %v, want the config map once", cleaned)
	}
	if annotations := c.get(gvrConfigMaps, "shop", "settings").GetAnnotations(); len(annotations) != 0 {
		t.Fatalf("the cluster received the annotations %v, want what the cleaning left: none", annotations)
	}
}

func TestTheNamespaceMappingRewritesEveryPlaceThatNamesANamespace(t *testing.T) {
	const rbac = "rbac.authorization.k8s.io/v1"
	subjects := func() []any {
		return []any{
			map[string]any{"kind": "ServiceAccount", "name": "app", "namespace": "shop"},
			map[string]any{"kind": "ServiceAccount", "name": "teller", "namespace": "bank"},
			map[string]any{"kind": "User", "name": "jane"},
		}
	}
	roleBinding := object(rbac, "RoleBinding", "shop", "editors")
	roleBinding["subjects"] = subjects()
	clusterRoleBinding := object(rbac, "ClusterRoleBinding", "", "readers")
	clusterRoleBinding["subjects"] = subjects()
	c := newCluster(t, nil,
		object("v1", "Namespace", "", "shop"),
		volumeOf("archive", "shop", "data"),
		object("v1", "PersistentVolumeClaim", "shop", "data"),
		object("v1", "ConfigMap", "shop", "settings"),
		roleBinding,
		clusterRoleBinding)

	s := restoreEverything()
	s.NamespaceMapping = map[string]string{"shop": "shop-copy"}
	result, err := c.run(Options{Spec: s})
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 6 || result.Failed != 0 {
		t.Fatalf("result = %+v, want 6 objects created", result)
	}

	// The reads below fail the test when an object is not where the
	// mapping puts it.
	c.get(gvrNamespaces, "", "shop-copy")
	c.get(gvrConfigMaps, "shop-copy", "settings")
	c.get(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}, "shop-copy", "data")

	volume := c.get(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}, "", "archive")
	if got, _, _ := unstructured.NestedString(volume.Object, "spec", "claimRef", "namespace"); got != "shop-copy" {
		t.Errorf("the volume is bound to a claim in %q, want shop-copy", got)
	}
	wantSubjects := []string{"shop-copy", "bank", ""}
	for _, binding := range []*unstructured.Unstructured{
		c.get(schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}, "shop-copy", "editors"),
		c.get(schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}, "", "readers"),
	} {
		var got []string
		list, _, _ := unstructured.NestedSlice(binding.Object, "subjects")
		for _, subject := range list {
			namespace, _ := subject.(map[string]any)["namespace"].(string)
			got = append(got, namespace)
		}
		if !slices.Equal(got, wantSubjects) {
			t.Errorf("the subjects of the %s are in the namespaces %q, want %q", binding.GetKind(), got, wantSubjects)
		}
	}

	report := c.report(StageAll)
	if first := report.Objects[0]; first.Resource != "namespaces" || first.Name != "shop-copy" {
		t.Errorf("the report calls the namespace %+v, want its name in the cluster", first)
	}
}

func TestAFileThatDisagreesWithItsIndexRecordIsAFailedObject(t *testing.T) {
	other, err := yaml.Marshal(object("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", "", "admins"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		data    []byte
		message string
	}{
		{"another object", other,
			`the file holds rbac.authorization.k8s.io/v1 ClusterRoleBinding "admins", its index record says v1 ConfigMap "shop/settings"`},
		{"another name", []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: other\n  namespace: shop\n"),
			`the file holds v1 ConfigMap "shop/other", its index record says v1 ConfigMap "shop/settings"`},
		{"another namespace", []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: kube-system\n"),
			`the file holds v1 ConfigMap "kube-system/settings", its index record says v1 ConfigMap "shop/settings"`},
		{"another version", []byte("apiVersion: v2\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: shop\n"),
			`the file holds v2 ConfigMap "shop/settings", its index record says v1 ConfigMap "shop/settings"`},
		{"not YAML", []byte("kind: [unclosed\n"), "the file is not valid YAML"},
		{"a list", []byte("- a\n- b\n"), "the file does not hold an object"},
		{"nothing", nil, "the file does not hold an object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := archiveFiles(t, object("v1", "ConfigMap", "shop", "first"), object("v1", "ConfigMap", "shop", "settings"), object("v1", "ConfigMap", "shop", "third"))
			files[1].data = tt.data
			c := newClusterFromFiles(t, nil, files)

			result, err := c.run(Options{Spec: restoreEverything(), Stage: StagePostVolumes})
			if err != nil {
				t.Fatalf("a bad file failed the stage: %v", err)
			}
			if result.Failed != 1 || result.Created != 2 {
				t.Fatalf("result = %+v, want 1 failed object and the 2 others created", result)
			}
			want := []string{"configmaps shop/first", "configmaps shop/third"}
			if got := c.created(); !slices.Equal(got, want) {
				t.Fatalf("the run created%s\nwant%s", joined(got), joined(want))
			}
			failed := c.report(StagePostVolumes).Objects[0]
			if failed.Resource != "configmaps" || failed.Namespace != "shop" || failed.Name != "settings" || failed.Action != "failed" {
				t.Fatalf("the report starts with %+v, want the failed config map shop/settings", failed)
			}
			if !strings.HasPrefix(failed.Message, tt.message) {
				t.Fatalf("the failure says %q, want it to start with %q", failed.Message, tt.message)
			}
		})
	}
}

func TestAnObjectTheArchiveDoesNotHoldIsAFailedObject(t *testing.T) {
	files := archiveFiles(t, object("v1", "ConfigMap", "shop", "first"), object("v1", "ConfigMap", "shop", "settings"))
	// Drop the second file and keep the index, which still lists it.
	files = slices.Delete(files, 1, 2)
	c := newClusterFromFiles(t, nil, files)

	result, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if result.Failed != 1 || result.Created != 1 {
		t.Fatalf("result = %+v, want 1 object created and 1 failed", result)
	}
	want := layout.ReportObject{Resource: "configmaps", Namespace: "shop", Name: "settings", Action: "failed",
		Message: "the archive does not hold namespaces/shop/core/configmaps/settings.yaml"}
	if got := c.report(StagePostVolumes).Objects[0]; got != want {
		t.Fatalf("the report starts with %+v\nwant %+v", got, want)
	}
}

func TestAFileLargerThanAnObjectMayBeIsAFailedObject(t *testing.T) {
	files := archiveFiles(t, object("v1", "ConfigMap", "shop", "settings"), object("v1", "ConfigMap", "shop", "small"))
	files[0].data = append(files[0].data, "data:\n  blob: "+strings.Repeat("x", maxObjectSize)+"\n"...)
	c := newClusterFromFiles(t, nil, files)

	result, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if result.Failed != 1 || result.Created != 1 {
		t.Fatalf("result = %+v, want the small object created and the large one failed", result)
	}
	if message := c.report(StagePostVolumes).Objects[0].Message; !strings.Contains(message, "more than the") {
		t.Fatalf("the failure says %q, want it to name the size limit", message)
	}
}

func TestAnObjectIsAppliedOnceEvenWhenTheArchiveHoldsItsPathTwice(t *testing.T) {
	files := archiveFiles(t, object("v1", "ConfigMap", "shop", "settings"))
	files = slices.Insert(files, 1, files[0])
	c := newClusterFromFiles(t, nil, files)

	result, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 1 || result.SkippedObjects != 0 || len(c.dyn.Actions()) != 1 {
		t.Fatalf("result = %+v after %d requests, want one create", result, len(c.dyn.Actions()))
	}
}

func TestWholeNumbersOfAnObjectStayIntegers(t *testing.T) {
	obj, err := decodeObject([]byte("spec:\n  replicas: 3\n  big: 9007199254740993\n  ratio: 0.5\n"))
	if err != nil {
		t.Fatal(err)
	}
	spec := obj["spec"].(map[string]any)
	if replicas, ok := spec["replicas"].(int64); !ok || replicas != 3 {
		t.Errorf("replicas was read as %T %v, want int64 3", spec["replicas"], spec["replicas"])
	}
	if big, ok := spec["big"].(int64); !ok || big != 9007199254740993 {
		t.Errorf("a number beyond the precision of a float was read as %T %v, want int64 9007199254740993", spec["big"], spec["big"])
	}
	if ratio, ok := spec["ratio"].(float64); !ok || ratio != 0.5 {
		t.Errorf("ratio was read as %T %v, want float64 0.5", spec["ratio"], spec["ratio"])
	}
}

func FuzzObject(f *testing.F) {
	seeds := []map[string]any{
		object("v1", "Namespace", "", "shop"),
		labelled(object("v1", "ConfigMap", "shop", "settings"), map[string]any{"app": "web"}),
		volumeOf("archive", "shop", "data"),
	}
	binding := object("rbac.authorization.k8s.io/v1", "RoleBinding", "shop", "editors")
	binding["subjects"] = []any{map[string]any{"kind": "ServiceAccount", "name": "app", "namespace": "shop"}}
	seeds = append(seeds, binding)
	for _, seed := range seeds {
		data, err := yaml.Marshal(seed)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	for _, seed := range []string{
		"", "null", "- a\n", "kind: [unclosed", "metadata: 7\n", "metadata:\n  labels: [a]\n  name: shop\nkind: Namespace\napiVersion: v1\n",
		"apiVersion: v1\nkind: PersistentVolume\nmetadata:\n  name: archive\n  annotations: 3\nspec:\n  claimRef: [x]\n",
		"apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\nmetadata: {name: editors, namespace: shop}\nsubjects: [1, {namespace: 2}, null]\n",
		"a: &a [1, 2]\nb: [*a, *a]\n", "{\"apiVersion\": \"v1\", \"spec\": 1e999}",
	} {
		f.Add([]byte(seed))
	}

	// The records the file is read for: one of each resource type the
	// namespace mapping looks into.
	var entries []layout.ManifestEntry
	for _, seed := range seeds {
		entries = append(entries, entryOf(f, seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		obj, err := decodeObject(data)
		if err != nil {
			return
		}
		s := restoreEverything()
		s.NamespaceMapping = map[string]string{"shop": "shop-copy"}
		r, err := newRunner(nil, nil, nil, "", nil, Options{Restore: restoreName, Stage: StageAll, Spec: s})
		if err != nil {
			t.Fatal(err)
		}
		r.plan = newPlan(layout.ManifestIndex{Objects: entries}, r.sel)
		for _, e := range entries {
			if checkRecord(e, obj) != nil {
				continue
			}
			if ok, _ := r.wanted(r.plan.items[e.Path], obj); !ok {
				continue
			}
			prepared, err := r.prepare(e, obj)
			if err != nil {
				continue
			}
			u := unstructured.Unstructured{Object: prepared}
			if u.GetLabels()[kbov1.LabelRestore] != restoreName {
				t.Fatalf("a prepared object does not carry the restore label: %v", prepared)
			}
			if _, has := prepared["status"]; has || u.GetResourceVersion() != "" || u.GetUID() != "" {
				t.Fatalf("a prepared object still has fields only a server sets: %v", prepared)
			}
			if u.GetNamespace() == "shop" || (e.Kind == "Namespace" && u.GetName() == "shop") {
				t.Fatalf("a prepared object is still in the namespace of the backup: %v", prepared)
			}
		}
	})
}
