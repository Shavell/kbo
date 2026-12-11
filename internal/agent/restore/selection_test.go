package restore

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
)

func TestOnlyTheSelectedNamespacesAreRestored(t *testing.T) {
	c := newCluster(t, nil,
		object("v1", "Namespace", "", "shop"),
		object("v1", "Namespace", "", "shop-test"),
		object("v1", "Namespace", "", "bank"),
		object("v1", "ConfigMap", "shop", "settings"),
		object("v1", "ConfigMap", "shop-test", "settings"),
		object("v1", "ConfigMap", "bank", "settings"))

	s := spec("shop*")
	s.ExcludedNamespaces = []string{"shop-test"}
	if _, err := c.run(Options{Spec: s}); err != nil {
		t.Fatal(err)
	}
	want := []string{"namespaces shop", "configmaps shop/settings"}
	if got := c.created(); !slices.Equal(got, want) {
		t.Fatalf("the run created%s\nwant%s", joined(got), joined(want))
	}
}

func TestSystemNamespacesAreRestoredOnlyWhenTheyAreNamed(t *testing.T) {
	objs := func() []map[string]any {
		return []map[string]any{
			object("v1", "Namespace", "", "kube-node-lease"),
			object("v1", "Namespace", "", "kube-public"),
			object("v1", "Namespace", "", "kube-system"),
			object("v1", "Namespace", "", "kbo-system"),
			object("v1", "Namespace", "", "shop"),
			object("v1", "ConfigMap", "kube-node-lease", "settings"),
			object("v1", "ConfigMap", "kube-public", "settings"),
			object("v1", "ConfigMap", "kube-system", "settings"),
			object("v1", "ConfigMap", "kbo-system", "settings"),
			object("v1", "ConfigMap", "shop", "settings"),
		}
	}
	tests := []struct {
		name     string
		included []string
		want     []string
	}{
		{"no inclusion", nil,
			[]string{"namespaces shop", "configmaps shop/settings"}},
		{"a pattern that matches them", []string{"*"},
			[]string{"namespaces shop", "configmaps shop/settings"}},
		{"a pattern for the system namespaces", []string{"kube-*"},
			nil},
		{"one of them named", []string{"kube-system", "shop"},
			[]string{"namespaces kube-system", "namespaces shop", "configmaps kube-system/settings", "configmaps shop/settings"}},
		{"the operator namespace named", []string{"kbo-system"},
			[]string{"namespaces kbo-system", "configmaps kbo-system/settings"}},
		{"all of them named", []string{"kube-node-lease", "kube-public", "kube-system", "kbo-system"},
			[]string{"namespaces kbo-system", "namespaces kube-node-lease", "namespaces kube-public", "namespaces kube-system",
				"configmaps kbo-system/settings", "configmaps kube-node-lease/settings", "configmaps kube-public/settings", "configmaps kube-system/settings"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(t, nil, objs()...)
			if _, err := c.run(Options{Spec: spec(tt.included...), OperatorNamespace: "kbo-system"}); err != nil {
				t.Fatal(err)
			}
			if got := c.created(); !slices.Equal(got, tt.want) {
				t.Fatalf("the run created%s\nwant%s", joined(got), joined(tt.want))
			}
		})
	}
}

func TestTheClusterResourcesPolicySelectsTheClusterScopedObjects(t *testing.T) {
	objs := func() []map[string]any {
		return []map[string]any{
			object("v1", "Namespace", "", "shop"),
			object("v1", "Namespace", "", "bank"),
			definitionOf("example.com", "widgets"),
			definitionOf("example.org", "gadgets"),
			object("storage.k8s.io/v1", "StorageClass", "", "fast"),
			object("rbac.authorization.k8s.io/v1", "ClusterRole", "", "reader"),
			// Exported by kbo 0.5.0 and older; read-only in every cluster.
			object("v1", "ComponentStatus", "", "scheduler"),
			object("v1", "ConfigMap", "shop", "settings"),
			object("v1", "ConfigMap", "bank", "settings"),
			object("example.com/v1", "Widget", "shop", "first"),
		}
	}
	tests := []struct {
		policy kbov1.ClusterResourcesPolicy
		want   []string
	}{
		{"", []string{
			"namespaces shop",
			"customresourcedefinitions widgets.example.com",
			"configmaps shop/settings",
			"widgets shop/first",
		}},
		{kbov1.ClusterResourcesAuto, []string{
			"namespaces shop",
			"customresourcedefinitions widgets.example.com",
			"configmaps shop/settings",
			"widgets shop/first",
		}},
		{kbov1.ClusterResourcesAll, []string{
			"namespaces shop",
			"customresourcedefinitions gadgets.example.org",
			"customresourcedefinitions widgets.example.com",
			"storageclasses fast",
			"configmaps shop/settings",
			"clusterroles reader",
			"widgets shop/first",
		}},
		{kbov1.ClusterResourcesNone, []string{
			"namespaces shop",
			"configmaps shop/settings",
			"widgets shop/first",
		}},
	}
	for _, tt := range tests {
		t.Run("policy "+string(tt.policy), func(t *testing.T) {
			c := newCluster(t, nil, objs()...)
			c.establishDefinitions()
			s := spec("shop")
			s.Manifests.ClusterResources = tt.policy
			if _, err := c.run(Options{Spec: s}); err != nil {
				t.Fatal(err)
			}
			if got := c.created(); !slices.Equal(got, tt.want) {
				t.Fatalf("the run created%s\nwant%s", joined(got), joined(tt.want))
			}
		})
	}
}

// kbo's own objects (its kinds, and their definitions) belong to the
// operator that runs the restore: a full restore must not bring back old
// storages and schedules, which then fail against what the cluster is
// now. They come back only when includedResources names them.
func TestKbosOwnObjectsAreRestoredOnlyWhenTheyAreNamed(t *testing.T) {
	objs := func() []map[string]any {
		return []map[string]any{
			object("v1", "Namespace", "", "shop"),
			definitionOf("kbo.kubebench.io", "backupstorages"),
			definitionOf("kbo.kubebench.io", "backupschedules"),
			definitionOf("example.com", "widgets"),
			object("kbo.kubebench.io/v1alpha1", "BackupStorage", "", "s3"),
			object("kbo.kubebench.io/v1alpha1", "BackupSchedule", "", "nightly"),
			object("rbac.authorization.k8s.io/v1", "ClusterRole", "", "reader"),
			object("v1", "ConfigMap", "shop", "settings"),
		}
	}
	tests := []struct {
		name     string
		included []string
		want     []string
	}{
		{"no inclusion", nil, []string{
			"namespaces shop",
			"customresourcedefinitions widgets.example.com",
			"configmaps shop/settings",
			"clusterroles reader",
		}},
		{"a wildcard of the group does not name them", []string{"*.kbo.kubebench.io", "configmaps"}, []string{
			"namespaces shop",
			"configmaps shop/settings",
		}},
		{"the schedules named", []string{"backupschedules.kbo.kubebench.io"}, []string{
			"namespaces shop",
			"backupschedules nightly",
		}},
		{"both named, one without its group", []string{"backupstorages", "backupschedules.kbo.kubebench.io"}, []string{
			"namespaces shop",
			"backupschedules nightly",
			"backupstorages s3",
		}},
		{"the definitions named", []string{"customresourcedefinitions"}, []string{
			"namespaces shop",
			"customresourcedefinitions backupschedules.kbo.kubebench.io",
			"customresourcedefinitions backupstorages.kbo.kubebench.io",
			"customresourcedefinitions widgets.example.com",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(t, nil, objs()...)
			c.serve("kbo.kubebench.io/v1alpha1", "backupstorages", "backupschedules")
			c.establishDefinitions()
			s := spec("shop")
			s.Manifests.ClusterResources = kbov1.ClusterResourcesAll
			s.Manifests.IncludedResources = tt.included
			if _, err := c.run(Options{Spec: s}); err != nil {
				t.Fatal(err)
			}
			if got := c.created(); !slices.Equal(got, tt.want) {
				t.Fatalf("the run created%s\nwant%s", joined(got), joined(tt.want))
			}
		})
	}
}

func TestPersistentVolumesAreRestoredByProvisioningAndClaim(t *testing.T) {
	objs := func() []map[string]any {
		provisioned := volumeOf("provisioned", "shop", "cache")
		provisioned["metadata"].(map[string]any)["annotations"] = map[string]any{"pv.kubernetes.io/provisioned-by": "example.com/disks"}
		return []map[string]any{
			volumeOf("static-shop", "shop", "data"),
			volumeOf("static-bank", "bank", "data"),
			object("v1", "PersistentVolume", "", "unbound"),
			provisioned,
			object("v1", "PersistentVolumeClaim", "shop", "data"),
			object("v1", "PersistentVolumeClaim", "shop", "cache"),
			object("v1", "PersistentVolumeClaim", "bank", "data"),
		}
	}
	tests := []struct {
		policy kbov1.ClusterResourcesPolicy
		want   []string
	}{
		{kbov1.ClusterResourcesAuto, []string{"static-shop"}},
		{kbov1.ClusterResourcesAll, []string{"static-bank", "static-shop", "unbound"}},
		{kbov1.ClusterResourcesNone, nil},
	}
	for _, tt := range tests {
		t.Run("policy "+string(tt.policy), func(t *testing.T) {
			c := newCluster(t, nil, objs()...)
			s := spec("shop")
			s.Manifests.ClusterResources = tt.policy
			if _, err := c.run(Options{Spec: s}); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, created := range c.created() {
				if name, ok := strings.CutPrefix(created, "persistentvolumes "); ok {
					got = append(got, name)
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("the run created the volumes %v, want %v", got, tt.want)
			}
		})
	}
}

func TestANamespaceWithoutItsObjectInTheBackupIsCreatedEmpty(t *testing.T) {
	c := newCluster(t, nil,
		object("v1", "Namespace", "", "bank"),
		object("v1", "ConfigMap", "shop", "settings"),
		object("v1", "ConfigMap", "bank", "settings"))

	s := spec("shop", "bank")
	s.NamespaceMapping = map[string]string{"shop": "shop-copy"}
	result, err := c.run(Options{Spec: s})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"namespaces shop-copy", "namespaces bank", "configmaps bank/settings", "configmaps shop-copy/settings"}
	if got := c.created(); !slices.Equal(got, want) {
		t.Fatalf("the run created%s\nwant%s", joined(got), joined(want))
	}
	if result.Created != 4 {
		t.Fatalf("result counts %d created objects, want 4 with the namespace", result.Created)
	}
	if got := c.get(gvrNamespaces, "", "shop-copy").GetLabels()[kbov1.LabelRestore]; got != restoreName {
		t.Fatalf("the namespace created for the restore carries the restore label %q, want %q", got, restoreName)
	}
}

func TestNoNamespaceIsCreatedForObjectsOfTheOtherStage(t *testing.T) {
	c := newCluster(t, nil, object("v1", "ConfigMap", "shop", "settings"))

	if _, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes}); err != nil {
		t.Fatal(err)
	}
	want := []string{"configmaps shop/settings"}
	if got := c.created(); !slices.Equal(got, want) {
		t.Fatalf("the post-volumes stage created%s\nwant%s", joined(got), joined(want))
	}
}

func TestTheResourceFilterSelectsTheResourceTypes(t *testing.T) {
	objs := func() []map[string]any {
		return []map[string]any{
			object("v1", "Namespace", "", "shop"),
			definitionOf("example.com", "widgets"),
			object("storage.k8s.io/v1", "StorageClass", "", "fast"),
			object("v1", "ConfigMap", "shop", "settings"),
			object("v1", "Secret", "shop", "credentials"),
			object("example.com/v1", "Widget", "shop", "first"),
			object("apps/v1", "Deployment", "shop", "web"),
		}
	}
	tests := []struct {
		name   string
		filter kbov1.ResourceFilter
		want   []string
	}{
		{"an inclusion brings what its objects depend on",
			kbov1.ResourceFilter{IncludedResources: []string{"widgets.example.com"}},
			[]string{"namespaces shop", "customresourcedefinitions widgets.example.com", "widgets shop/first"}},
		{"an exclusion leaves a type out",
			kbov1.ResourceFilter{ExcludedResources: []string{"secrets", "*.apps", "storageclasses"}},
			[]string{"namespaces shop", "customresourcedefinitions widgets.example.com", "configmaps shop/settings", "widgets shop/first"}},
		{"an exclusion wins over a dependency",
			kbov1.ResourceFilter{IncludedResources: []string{"widgets", "configmaps"}, ExcludedResources: []string{"namespaces", "customresourcedefinitions"}},
			[]string{"configmaps shop/settings", "widgets shop/first"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(t, nil, objs()...)
			c.establishDefinitions()
			s := restoreEverything()
			s.Manifests.ResourceFilter = tt.filter
			if _, err := c.run(Options{Spec: s}); err != nil {
				t.Fatal(err)
			}
			if got := c.created(); !slices.Equal(got, tt.want) {
				t.Fatalf("the run created%s\nwant%s", joined(got), joined(tt.want))
			}
		})
	}
}

func TestExcludedNamespacesAreNotCreatedEmptyEither(t *testing.T) {
	c := newCluster(t, nil, object("v1", "ConfigMap", "shop", "settings"))

	s := spec("shop")
	s.Manifests.ExcludedResources = []string{"namespaces"}
	if _, err := c.run(Options{Spec: s}); err != nil {
		t.Fatal(err)
	}
	want := []string{"configmaps shop/settings"}
	if got := c.created(); !slices.Equal(got, want) {
		t.Fatalf("the run created%s\nwant%s", joined(got), joined(want))
	}
}

func TestTheLabelSelectorSelectsObjectsButNotWhatTheyDependOn(t *testing.T) {
	web := map[string]any{"app": "web"}
	c := newCluster(t, nil,
		object("v1", "Namespace", "", "shop"),
		definitionOf("example.com", "widgets"),
		volumeOf("archive", "shop", "data"),
		labelled(object("storage.k8s.io/v1", "StorageClass", "", "fast"), map[string]any{"app": "web"}),
		object("storage.k8s.io/v1", "StorageClass", "", "slow"),
		labelled(object("v1", "PersistentVolumeClaim", "shop", "data"), web),
		labelled(object("v1", "ConfigMap", "shop", "web"), web),
		labelled(object("v1", "ConfigMap", "shop", "db"), map[string]any{"app": "db"}),
		object("v1", "ConfigMap", "shop", "plain"),
		labelled(object("example.com/v1", "Widget", "shop", "first"), web))
	c.establishDefinitions()

	s := restoreEverything()
	s.Manifests.LabelSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}
	result, err := c.run(Options{Spec: s})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"namespaces shop",
		"customresourcedefinitions widgets.example.com",
		"storageclasses fast",
		"persistentvolumes archive",
		"persistentvolumeclaims shop/data",
		"configmaps shop/web",
		"widgets shop/first",
	}
	if got := c.created(); !slices.Equal(got, want) {
		t.Fatalf("the run created%s\nwant%s", joined(got), joined(want))
	}
	if report := c.report(StageAll); len(report.Objects) != len(want) || int(result.Created) != len(want) {
		t.Fatalf("the report lists %d objects and the result counts %d, want only the %d selected", len(report.Objects), result.Created, len(want))
	}
}

func TestThePlanCountsTheObjectsOfEachGroup(t *testing.T) {
	var index layout.ManifestIndex
	for _, obj := range everyKind() {
		index.Objects = append(index.Objects, entryOf(t, obj))
	}
	r, err := newRunner(nil, nil, nil, "", nil, Options{Restore: restoreName, Stage: StageAll, Spec: restoreEverything()})
	if err != nil {
		t.Fatal(err)
	}

	p := newPlan(index, r.sel)
	want := [bucketCount]int{
		bucketNamespaces: 1, bucketDefinitions: 1, bucketStorageClasses: 1, bucketVolumes: 1, bucketClaims: 1,
		bucketServiceAccounts: 1, bucketSecrets: 1, bucketConfigMaps: 1, bucketLimits: 2, bucketPriorityClasses: 1,
		bucketRBAC: 4, bucketServices: 1, bucketRest: 3, bucketWorkloads: 3, bucketExtensions: 2,
	}
	if p.pending != want {
		t.Fatalf("the plan holds per group %v\nwant %v", p.pending, want)
	}
}
