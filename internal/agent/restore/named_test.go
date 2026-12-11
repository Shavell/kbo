package restore

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
)

// namedBackup holds objects of two namespaces, a custom resource, a claim
// with its statically provisioned volume and cluster-scoped objects.
func namedBackup() []map[string]any {
	const rbac = "rbac.authorization.k8s.io/v1"
	return []map[string]any{
		object("v1", "Namespace", "", "shop"),
		object("v1", "Namespace", "", "bank"),
		object("v1", "Namespace", "", "kube-system"),
		definitionOf("example.com", "widgets"),
		volumeOf("archive", "shop", "data"),
		object(rbac, "ClusterRole", "", "reader"),
		object(rbac, "ClusterRole", "", "writer"),
		object("v1", "PersistentVolumeClaim", "shop", "data"),
		labelled(object("v1", "ConfigMap", "shop", "settings"), map[string]any{"tier": "web"}),
		object("v1", "ConfigMap", "shop", "other"),
		object("v1", "Secret", "shop", "credentials"),
		object("apps/v1", "Deployment", "shop", "web"),
		object("example.com/v1", "Widget", "shop", "first"),
		object("v1", "ConfigMap", "bank", "settings"),
		object("v1", "ConfigMap", "kube-system", "settings"),
	}
}

// named returns a spec that names objects, as "<Kind>[.<group>] [<namespace>/]<name>".
func named(refs ...string) kbov1.RestoreSpec {
	var s kbov1.RestoreSpec
	for _, ref := range refs {
		kind, name, _ := strings.Cut(ref, " ")
		kind, group, _ := strings.Cut(kind, ".")
		namespace, objName, found := strings.Cut(name, "/")
		if !found {
			namespace, objName = "", name
		}
		s.Manifests.IncludedObjects = append(s.Manifests.IncludedObjects, kbov1.ObjectReference{Group: group, Kind: kind, Namespace: namespace, Name: objName})
	}
	return s
}

// outcomes lists the objects of a report as "<action> <resource> <name>: <message>".
func outcomesOf(report layout.Report) []string {
	var out []string
	for _, o := range report.Objects {
		name := o.Name
		if o.Namespace != "" {
			name = o.Namespace + "/" + name
		}
		line := o.Action + " " + o.Resource + " " + name
		if o.Message != "" {
			line += ": " + o.Message
		}
		out = append(out, line)
	}
	slices.Sort(out)
	return out
}

func TestNamedObjectsAreRestoredWithWhatTheyNeed(t *testing.T) {
	c := newCluster(t, nil, namedBackup()...)
	c.establishDefinitions()
	s := named("ConfigMap shop/settings", "widget.example.com shop/first", "PersistentVolumeClaim.core shop/data",
		"ClusterRole reader", "deployment.apps shop/web")
	result, err := c.run(Options{Spec: s})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"namespaces shop",
		"customresourcedefinitions widgets.example.com",
		"persistentvolumes archive",
		"persistentvolumeclaims shop/data",
		"configmaps shop/settings",
		"clusterroles reader",
		"widgets shop/first",
		"deployments shop/web",
	}
	if got := c.created(); !slices.Equal(got, want) {
		t.Fatalf("the run created%s\nwant%s", joined(got), joined(want))
	}
	if result.Failed != 0 || result.SkippedObjects != 0 {
		t.Errorf("result = %+v", result)
	}
}

func TestANamedObjectTheBackupLacksFailsOnce(t *testing.T) {
	c := newCluster(t, nil, namedBackup()...)
	s := named("ConfigMap shop/settings", "ConfigMap shop/missing", "Deployment.extensions shop/web", "ClusterRole nobody")
	s.NamespaceMapping = map[string]string{"shop": "shop-copy"}
	for _, stage := range []Stage{StagePreVolumes, StagePostVolumes} {
		result, err := c.run(Options{Spec: s, Stage: stage})
		if err != nil {
			t.Fatal(err)
		}
		report := c.report(stage)
		got := outcomesOf(report)
		if stage == StagePostVolumes {
			if result.Failed != 0 || !slices.Equal(got, []string{"created configmaps shop-copy/settings"}) {
				t.Errorf("post-volumes: result %+v, report%s", result, joined(got))
			}
			continue
		}
		want := []string{
			"created namespaces shop-copy",
			"failed ClusterRole nobody: the backup holds no such object",
			"failed ConfigMap shop-copy/missing: the backup holds no such object",
			"failed Deployment.extensions shop-copy/web: the backup holds no such object",
		}
		if result.Failed != 3 || !slices.Equal(got, want) {
			t.Errorf("pre-volumes: result %+v, report%s\nwant%s", result, joined(got), joined(want))
		}
		if !strings.Contains(result.Message, "3 of 4 objects failed") || !strings.Contains(result.Message, "the backup holds no such object") {
			t.Errorf("the message %q does not say what failed", result.Message)
		}
	}
}

func TestTheFiltersNarrowTheNamedObjects(t *testing.T) {
	c := newCluster(t, nil, namedBackup()...)
	s := named("ConfigMap shop/settings", "ConfigMap shop/other", "Secret shop/credentials", "ConfigMap bank/settings", "ClusterRole writer")
	s.IncludedNamespaces = []string{"shop"}
	s.Manifests.ExcludedResources = []string{"secrets"}
	s.Manifests.LabelSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "web"}}
	s.Manifests.ClusterResources = kbov1.ClusterResourcesNone
	result, err := c.run(Options{Spec: s})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"namespaces shop", "configmaps shop/settings"}; !slices.Equal(c.created(), want) {
		t.Fatalf("the run created%s\nwant%s", joined(c.created()), joined(want))
	}
	want := []string{
		"created configmaps shop/settings",
		"created namespaces shop",
		"skipped clusterroles.rbac.authorization.k8s.io writer: left out by clusterResources: None",
		"skipped configmaps bank/settings: left out by the namespace filter",
		"skipped configmaps shop/other: left out by the label selector",
		"skipped secrets shop/credentials: left out by the resource filter",
	}
	if got := outcomesOf(c.report(StageAll)); !slices.Equal(got, want) {
		t.Errorf("the report lists%s\nwant%s", joined(got), joined(want))
	}
	if result.SkippedObjects != 4 || result.Failed != 0 {
		t.Errorf("result = %+v", result)
	}
}

func TestNamingAnObjectOfASystemNamespaceRestoresIt(t *testing.T) {
	c := newCluster(t, nil, namedBackup()...)
	if _, err := c.run(Options{Spec: named("ConfigMap kube-system/settings"), OperatorNamespace: "kbo-system"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"namespaces kube-system", "configmaps kube-system/settings"}; !slices.Equal(c.created(), want) {
		t.Fatalf("the run created%s\nwant%s", joined(c.created()), joined(want))
	}
}

func TestANamedObjectThatExistsFollowsTheExistingResourcePolicy(t *testing.T) {
	existing := object("v1", "ConfigMap", "shop", "settings")
	existing["data"] = map[string]any{"colour": "red"}
	c := newCluster(t, []map[string]any{existing, object("v1", "Namespace", "", "shop")}, namedBackup()...)
	result, err := c.run(Options{Spec: named("ConfigMap shop/settings", "ConfigMap shop/other")})
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 1 || result.SkippedObjects != 2 {
		t.Fatalf("result = %+v, want shop/other created, the namespace and shop/settings skipped", result)
	}
	colour, _, _ := unstructured.NestedString(c.get(gvrConfigMaps, "shop", "settings").Object, "data", "colour")
	if colour != "red" {
		t.Errorf("the existing config map holds %q", colour)
	}
}

func TestNamedNamespaceObject(t *testing.T) {
	c := newCluster(t, nil, namedBackup()...)
	if _, err := c.run(Options{Spec: named("Namespace bank")}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"namespaces bank"}; !slices.Equal(c.created(), want) {
		t.Fatalf("the run created%s\nwant%s", joined(c.created()), joined(want))
	}
}

// kbo's own objects come back only when they are named (since 0.6.2 by
// includedResources). Naming one in includedObjects counts as naming its
// type for that object alone, with clusterResources Auto too; the
// definitions of kbo's kinds do not come back as what it needs, only when
// they are named themselves.
func TestKbosOwnObjectsNamedInIncludedObjects(t *testing.T) {
	objs := func() []map[string]any {
		return []map[string]any{
			definitionOf("kbo.kubebench.io", "backupstorages"),
			definitionOf("kbo.kubebench.io", "backupschedules"),
			object("kbo.kubebench.io/v1alpha1", "BackupStorage", "", "s3"),
			object("kbo.kubebench.io/v1alpha1", "BackupSchedule", "", "nightly"),
			object("kbo.kubebench.io/v1alpha1", "BackupSchedule", "", "weekly"),
			object("v1", "Namespace", "", "shop"),
			object("v1", "ConfigMap", "shop", "settings"),
		}
	}
	tests := []struct {
		name   string
		spec   kbov1.RestoreSpec
		want   []string
		failed string
	}{
		{"one schedule", named("BackupSchedule.kbo.kubebench.io nightly"),
			[]string{"backupschedules nightly"}, ""},
		{"one schedule without its group, and an object of the cluster's", named("backupschedule weekly", "ConfigMap shop/settings"),
			[]string{"namespaces shop", "configmaps shop/settings", "backupschedules weekly"}, ""},
		{"the definition of the schedules named itself", named("CustomResourceDefinition backupschedules.kbo.kubebench.io", "BackupSchedule nightly"),
			[]string{"customresourcedefinitions backupschedules.kbo.kubebench.io", "backupschedules nightly"}, ""},
		{"a schedule of another group is none of kbo's", named("BackupSchedule.example.com nightly"),
			nil, "BackupSchedule.example.com nightly: the backup holds no such object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(t, nil, objs()...)
			c.serve("kbo.kubebench.io/v1alpha1", "backupstorages", "backupschedules")
			c.establishDefinitions()
			result, err := c.run(Options{Spec: tt.spec})
			if err != nil {
				t.Fatal(err)
			}
			if got := c.created(); !slices.Equal(got, tt.want) {
				t.Fatalf("the run created%s\nwant%s", joined(got), joined(tt.want))
			}
			switch {
			case tt.failed == "" && result.Failed != 0:
				t.Errorf("result %+v, want nothing failed", result)
			case tt.failed != "" && (result.Failed != 1 || !strings.Contains(result.Message, tt.failed)):
				t.Errorf("result %+v, want one failure: %s", result, tt.failed)
			}
		})
	}
}
