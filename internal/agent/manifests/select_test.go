package manifests

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// everything is a cluster with objects in three namespaces and outside
// of them.
var everything = []string{
	namespaceShop, namespaceShopEU, namespaceTools,
	configMapApp, deploymentWeb, serviceWeb, widgetEU, widgetTools, clusterRoleReader,
}

func TestExportAppliesTheNamespaceFilter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filter kbov1.NamespaceFilter
		want   []string
	}{
		{
			name:   "an included name",
			filter: kbov1.NamespaceFilter{IncludedNamespaces: []string{"tools"}},
			want: []string{
				"cluster/core/namespaces/tools.yaml",
				"cluster/rbac.authorization.k8s.io/clusterroles/reader.yaml",
				"namespaces/tools/example.com/widgets/w2.yaml",
				"index.json",
			},
		},
		{
			name:   "an included pattern",
			filter: kbov1.NamespaceFilter{IncludedNamespaces: []string{"shop-*"}},
			want: []string{
				"cluster/core/namespaces/shop-eu.yaml",
				"cluster/rbac.authorization.k8s.io/clusterroles/reader.yaml",
				"namespaces/shop-eu/example.com/widgets/w1.yaml",
				"index.json",
			},
		},
		{
			name:   "an exclusion wins over an inclusion",
			filter: kbov1.NamespaceFilter{IncludedNamespaces: []string{"shop*", "tools"}, ExcludedNamespaces: []string{"shop"}},
			want: []string{
				"cluster/core/namespaces/shop-eu.yaml",
				"cluster/core/namespaces/tools.yaml",
				"cluster/rbac.authorization.k8s.io/clusterroles/reader.yaml",
				"namespaces/shop-eu/example.com/widgets/w1.yaml",
				"namespaces/tools/example.com/widgets/w2.yaml",
				"index.json",
			},
		},
		{
			name:   "no namespace matches",
			filter: kbov1.NamespaceFilter{IncludedNamespaces: []string{"nowhere"}},
			want: []string{
				"cluster/rbac.authorization.k8s.io/clusterroles/reader.yaml",
				"index.json",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, everything...)
			s := newStore(t)
			spec := kbov1.ManifestsBackupSpec{NamespaceFilter: tc.filter}

			if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: spec}); err != nil {
				t.Fatal(err)
			}
			if got := readArchive(t, s).paths(); !slices.Equal(got, tc.want) {
				t.Fatalf("the archive holds\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestExportAppliesTheResourceFilter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filter kbov1.ResourceFilter
		want   []string
	}{
		{
			name:   "an included resource with its group",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"deployments.apps"}},
			want:   []string{"namespaces/shop/apps/deployments/web.yaml", "index.json"},
		},
		{
			name:   "included resources by name",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"configmaps", "clusterroles"}},
			want: []string{
				"cluster/rbac.authorization.k8s.io/clusterroles/reader.yaml",
				"namespaces/shop/core/configmaps/app.yaml",
				"index.json",
			},
		},
		{
			name:   "every resource of an included group",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"*.example.com"}},
			want: []string{
				"namespaces/shop-eu/example.com/widgets/w1.yaml",
				"namespaces/tools/example.com/widgets/w2.yaml",
				"index.json",
			},
		},
		{
			name:   "excluded resources",
			filter: kbov1.ResourceFilter{ExcludedResources: []string{"namespaces", "*.example.com", "services", "deployments.apps"}},
			want: []string{
				"cluster/rbac.authorization.k8s.io/clusterroles/reader.yaml",
				"namespaces/shop/core/configmaps/app.yaml",
				"index.json",
			},
		},
		{
			name:   "an exclusion wins over an inclusion",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"*.example.com", "configmaps"}, ExcludedResources: []string{"widgets"}},
			want:   []string{"namespaces/shop/core/configmaps/app.yaml", "index.json"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, everything...)
			s := newStore(t)
			spec := kbov1.ManifestsBackupSpec{ResourceFilter: tc.filter}

			if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: spec}); err != nil {
				t.Fatal(err)
			}
			if got := readArchive(t, s).paths(); !slices.Equal(got, tc.want) {
				t.Fatalf("the archive holds\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestExportAppliesTheLabelSelector(t *testing.T) {
	for _, tc := range []struct {
		name     string
		selector *metav1.LabelSelector
		want     []string
	}{
		{
			name:     "matchLabels selects namespaced and cluster-scoped objects",
			selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "shop"}},
			want: []string{
				"cluster/rbac.authorization.k8s.io/clusterroles/reader.yaml",
				"namespaces/shop-eu/example.com/widgets/w1.yaml",
				"namespaces/shop/apps/deployments/web.yaml",
				"namespaces/shop/core/configmaps/app.yaml",
				"index.json",
			},
		},
		{
			name: "matchExpressions",
			selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "region", Operator: metav1.LabelSelectorOpIn, Values: []string{"eu", "us"}},
			}},
			want: []string{"cluster/core/namespaces/shop-eu.yaml", "index.json"},
		},
		{
			name:     "an empty selector selects everything",
			selector: &metav1.LabelSelector{},
			want: []string{
				"cluster/core/namespaces/shop-eu.yaml",
				"cluster/core/namespaces/shop.yaml",
				"cluster/core/namespaces/tools.yaml",
				"cluster/rbac.authorization.k8s.io/clusterroles/reader.yaml",
				"namespaces/shop-eu/example.com/widgets/w1.yaml",
				"namespaces/shop/apps/deployments/web.yaml",
				"namespaces/shop/core/configmaps/app.yaml",
				"namespaces/shop/core/services/web.yaml",
				"namespaces/tools/example.com/widgets/w2.yaml",
				"index.json",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, everything...)
			s := newStore(t)
			spec := kbov1.ManifestsBackupSpec{LabelSelector: tc.selector}

			if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: spec}); err != nil {
				t.Fatal(err)
			}
			if got := readArchive(t, s).paths(); !slices.Equal(got, tc.want) {
				t.Fatalf("the archive holds\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestExportRefusesALabelSelectorThatIsNotValid(t *testing.T) {
	c := newCluster(t, everything...)
	s := newStore(t)
	spec := kbov1.ManifestsBackupSpec{LabelSelector: &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Near", Values: []string{"shop"}}},
	}}

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: spec})

	if err == nil {
		t.Fatalf("Export = %+v with the selector operator \"Near\", want an error", result)
	}
	if result.OK || result.Message == "" {
		t.Errorf("Export returns the result %+v with its error, want a failure with a message", result)
	}
}

func TestExportLeavesClusterResourcesOutWhenToldTo(t *testing.T) {
	c := newCluster(t, everything...)
	s := newStore(t)
	no := false
	spec := kbov1.ManifestsBackupSpec{IncludeClusterResources: &no}

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: spec})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"namespaces/shop-eu/example.com/widgets/w1.yaml",
		"namespaces/shop/apps/deployments/web.yaml",
		"namespaces/shop/core/configmaps/app.yaml",
		"namespaces/shop/core/services/web.yaml",
		"namespaces/tools/example.com/widgets/w2.yaml",
		"index.json",
	}
	if got := readArchive(t, s).paths(); !slices.Equal(got, want) {
		t.Fatalf("the archive holds\n%q\nwant\n%q", got, want)
	}
	if result.Namespaces != 3 || result.ResourceTypes != 4 {
		t.Errorf("Export counts %d namespaces and %d resource types, want 3 and 4", result.Namespaces, result.ResourceTypes)
	}
}

// runtimeObjects are objects of resource types that are never exported
// unless they are named, next to two that only share a name with one.
var runtimeObjects = []string{
	namespaceShop,
	`{apiVersion: v1, kind: Node, metadata: {name: node-1}}`,
	`{apiVersion: v1, kind: ComponentStatus, metadata: {name: scheduler}}`,
	`{apiVersion: v1, kind: Event, metadata: {name: started, namespace: shop}}`,
	`{apiVersion: v1, kind: Endpoints, metadata: {name: web, namespace: shop}}`,
	`{apiVersion: events.k8s.io/v1, kind: Event, metadata: {name: pulled, namespace: shop}}`,
	`{apiVersion: coordination.k8s.io/v1, kind: Lease, metadata: {name: leader, namespace: shop}}`,
	`{apiVersion: metrics.k8s.io/v1beta1, kind: NodeMetrics, metadata: {name: node-1}}`,
	`{apiVersion: metrics.k8s.io/v1beta1, kind: PodMetrics, metadata: {name: web, namespace: shop}}`,
	`{apiVersion: kbo.kubebench.io/v1alpha1, kind: Backup, metadata: {name: nightly-1}}`,
	`{apiVersion: kbo.kubebench.io/v1alpha1, kind: Restore, metadata: {name: r1}}`,
	`{apiVersion: kbo.kubebench.io/v1alpha1, kind: BackupStorage, metadata: {name: offsite}}`,
	`{apiVersion: example.com/v1, kind: Backup, metadata: {name: db, namespace: shop}}`,
}

func TestExportPassesOverTheResourcesThatAreNeverExported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filter kbov1.ResourceFilter
		want   []string
	}{
		{
			name: "without a filter",
			want: []string{
				"cluster/core/namespaces/shop.yaml",
				"cluster/kbo.kubebench.io/backupstorages/offsite.yaml",
				"namespaces/shop/example.com/backups/db.yaml",
				"index.json",
			},
		},
		{
			name:   "a wildcard does not name them",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"*", "*.metrics.k8s.io", "*.kbo.kubebench.io", "*.events.k8s.io"}},
			want: []string{
				"cluster/core/namespaces/shop.yaml",
				"cluster/kbo.kubebench.io/backupstorages/offsite.yaml",
				"namespaces/shop/example.com/backups/db.yaml",
				"index.json",
			},
		},
		{
			name:   "a name in any group exports the resource of every group",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"events", "nodes", "backups", "componentstatuses"}},
			want: []string{
				"cluster/core/componentstatuses/scheduler.yaml",
				"cluster/core/nodes/node-1.yaml",
				"cluster/kbo.kubebench.io/backups/nightly-1.yaml",
				"cluster/metrics.k8s.io/nodes/node-1.yaml",
				"namespaces/shop/core/events/started.yaml",
				"namespaces/shop/events.k8s.io/events/pulled.yaml",
				"namespaces/shop/example.com/backups/db.yaml",
				"index.json",
			},
		},
		{
			name: "a name with its group exports the resource of that group only",
			filter: kbov1.ResourceFilter{IncludedResources: []string{
				"events.events.k8s.io", "leases.coordination.k8s.io", "pods.metrics.k8s.io", "restores.kbo.kubebench.io", "endpoints",
			}},
			want: []string{
				"cluster/kbo.kubebench.io/restores/r1.yaml",
				"namespaces/shop/coordination.k8s.io/leases/leader.yaml",
				"namespaces/shop/core/endpoints/web.yaml",
				"namespaces/shop/events.k8s.io/events/pulled.yaml",
				"namespaces/shop/metrics.k8s.io/pods/web.yaml",
				"index.json",
			},
		},
		{
			name:   "a named resource that is excluded as well stays out",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"nodes", "namespaces"}, ExcludedResources: []string{"nodes"}},
			want:   []string{"cluster/core/namespaces/shop.yaml", "index.json"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, runtimeObjects...)
			s := newStore(t)
			spec := kbov1.ManifestsBackupSpec{ResourceFilter: tc.filter}

			if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: spec}); err != nil {
				t.Fatal(err)
			}
			if got := readArchive(t, s).paths(); !slices.Equal(got, tc.want) {
				t.Fatalf("the archive holds\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestExportListsOnlyResourcesThatCanBeListedAndRead(t *testing.T) {
	c := newCluster(t, everything...)
	s := newStore(t)

	if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{}); err != nil {
		t.Fatal(err)
	}

	// Subresources, a resource without list (streams, bindings) and one
	// without get (tickets).
	for _, action := range c.dyn.Actions() {
		switch resource := action.GetResource().Resource; resource {
		case "namespaces/status", "pods/log", "pods/status", "bindings", "streams", "tickets":
			t.Errorf("the export sent a %s request for %s", action.GetVerb(), resource)
		}
		if action.GetVerb() != "list" {
			t.Errorf("the export sent a %s request for %s, want nothing but lists", action.GetVerb(), action.GetResource().Resource)
		}
	}
}

func TestExportLeavesOutObjectsTheClusterMakesItself(t *testing.T) {
	c := newCluster(t,
		namespaceShop,
		`{apiVersion: v1, kind: Pod, metadata: {name: web-5d4f8-x7k2p, namespace: shop, ownerReferences: [{apiVersion: apps/v1, kind: ReplicaSet, name: web-5d4f8, uid: 1a, controller: true}]}}`,
		`{apiVersion: v1, kind: Pod, metadata: {name: watched, namespace: shop, ownerReferences: [{apiVersion: example.com/v1, kind: Widget, name: w, uid: 1b}]}}`,
		`{apiVersion: v1, kind: Pod, metadata: {name: handmade, namespace: shop}}`,
		`{apiVersion: apps/v1, kind: ReplicaSet, metadata: {name: web-5d4f8, namespace: shop, ownerReferences: [{apiVersion: apps/v1, kind: Deployment, name: web, uid: 1c, controller: true}]}}`,
		`{apiVersion: apps/v1, kind: ReplicaSet, metadata: {name: handmade, namespace: shop}}`,
		`{apiVersion: apps/v1, kind: ControllerRevision, metadata: {name: db-7c9, namespace: shop, ownerReferences: [{apiVersion: apps/v1, kind: StatefulSet, name: db, uid: 1d, controller: true}]}}`,
		`{apiVersion: apps/v1, kind: ControllerRevision, metadata: {name: handmade, namespace: shop}}`,
		`{apiVersion: batch/v1, kind: Job, metadata: {name: report-29384, namespace: shop, ownerReferences: [{apiVersion: batch/v1, kind: CronJob, name: report, uid: 1e, controller: true}]}}`,
		`{apiVersion: batch/v1, kind: Job, metadata: {name: migrate, namespace: shop}}`,
		// Only those four kinds are left to their controller.
		`{apiVersion: v1, kind: ConfigMap, metadata: {name: owned, namespace: shop, ownerReferences: [{apiVersion: example.com/v1, kind: Widget, name: w, uid: 1f, controller: true}]}}`,
		`{apiVersion: v1, kind: ConfigMap, metadata: {name: kube-root-ca.crt, namespace: shop}}`,
		`{apiVersion: v1, kind: Secret, metadata: {name: kube-root-ca.crt, namespace: shop}}`,
		`{apiVersion: apiregistration.k8s.io/v1, kind: APIService, metadata: {name: v1.apps, labels: {kube-aggregator.kubernetes.io/automanaged: onstart}}}`,
		`{apiVersion: apiregistration.k8s.io/v1, kind: APIService, metadata: {name: v1beta1.metrics.k8s.io}}`,
		`{apiVersion: flowcontrol.apiserver.k8s.io/v1, kind: FlowSchema, metadata: {name: system-nodes, annotations: {apf.kubernetes.io/autoupdate-spec: "true"}}}`,
		`{apiVersion: flowcontrol.apiserver.k8s.io/v1, kind: FlowSchema, metadata: {name: tuned, annotations: {apf.kubernetes.io/autoupdate-spec: "false"}}}`,
		`{apiVersion: flowcontrol.apiserver.k8s.io/v1, kind: FlowSchema, metadata: {name: ours}}`,
		`{apiVersion: flowcontrol.apiserver.k8s.io/v1, kind: PriorityLevelConfiguration, metadata: {name: workload-low, annotations: {apf.kubernetes.io/autoupdate-spec: "true"}}}`,
		`{apiVersion: flowcontrol.apiserver.k8s.io/v1, kind: PriorityLevelConfiguration, metadata: {name: ours}}`,
		// Labelled like what a backup in progress reads a volume through
		// (VolumeSnapshots and claims; the rule is the same for every kind).
		`{apiVersion: v1, kind: ConfigMap, metadata: {name: kbo-snapshot-1, namespace: shop, labels: {app.kubernetes.io/managed-by: kbo, app.kubernetes.io/component: volume-snapshot}}}`,
		`{apiVersion: v1, kind: ConfigMap, metadata: {name: lookalike, namespace: shop, labels: {app.kubernetes.io/component: volume-snapshot}}}`,
	)
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"cluster/apiregistration.k8s.io/apiservices/v1beta1.metrics.k8s.io.yaml",
		"cluster/core/namespaces/shop.yaml",
		"cluster/flowcontrol.apiserver.k8s.io/flowschemas/ours.yaml",
		"cluster/flowcontrol.apiserver.k8s.io/flowschemas/tuned.yaml",
		"cluster/flowcontrol.apiserver.k8s.io/prioritylevelconfigurations/ours.yaml",
		"namespaces/shop/apps/controllerrevisions/handmade.yaml",
		"namespaces/shop/apps/replicasets/handmade.yaml",
		"namespaces/shop/batch/jobs/migrate.yaml",
		"namespaces/shop/core/configmaps/lookalike.yaml",
		"namespaces/shop/core/configmaps/owned.yaml",
		"namespaces/shop/core/pods/handmade.yaml",
		"namespaces/shop/core/pods/watched.yaml",
		"namespaces/shop/core/secrets/kube-root-ca.crt.yaml",
		"index.json",
	}
	if got := readArchive(t, s).paths(); !slices.Equal(got, want) {
		t.Fatalf("the archive holds\n%q\nwant\n%q", got, want)
	}
	if result.Warnings != 0 {
		t.Errorf("Export counts %d warnings for objects that are left out by design, want none", result.Warnings)
	}
}
