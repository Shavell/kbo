package manifests

import (
	"context"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// The objects of an application "web" in "shop", and objects next to it
// that are not part of it.
const (
	appDeployment = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: shop
  annotations: {meta.helm.sh/release-name: web, meta.helm.sh/release-namespace: shop}
spec:
  template:
    metadata: {labels: {app: web}}
    spec:
      containers:
        - name: web
          image: nginx
          envFrom: [{configMapRef: {name: web-config}}, {secretRef: {name: web-secret}}]
`
	appConfig      = `{apiVersion: v1, kind: ConfigMap, metadata: {name: web-config, namespace: shop, labels: {tier: app}}}`
	appSecret      = `{apiVersion: v1, kind: Secret, metadata: {name: web-secret, namespace: shop, annotations: {meta.helm.sh/release-name: web, meta.helm.sh/release-namespace: shop}}}`
	appService     = `{apiVersion: v1, kind: Service, metadata: {name: web, namespace: shop}, spec: {selector: {app: web}}}`
	appRelease     = `{apiVersion: v1, kind: Secret, type: helm.sh/release.v1, metadata: {name: sh.helm.release.v1.web.v1, namespace: shop, labels: {owner: helm, name: web}}}`
	appClusterRole = `{apiVersion: rbac.authorization.k8s.io/v1, kind: ClusterRole, metadata: {name: web, annotations: {meta.helm.sh/release-name: web, meta.helm.sh/release-namespace: shop}}}`
	otherService   = `{apiVersion: v1, kind: Service, metadata: {name: api, namespace: shop}, spec: {selector: {app: api}}}`
	otherConfig    = `{apiVersion: v1, kind: ConfigMap, metadata: {name: api, namespace: shop}}`
	otherWidget    = `{apiVersion: example.com/v1, kind: Widget, metadata: {name: w2, namespace: tools}}`
)

var appCluster = []string{
	namespaceShop, namespaceTools, appDeployment, appConfig, appSecret, appService, appRelease, appClusterRole,
	otherService, otherConfig, otherWidget, clusterRoleReader,
}

var (
	webDeploymentApp = kbov1.Application{Kind: kbov1.WorkloadDeployment, Namespace: "shop", Name: "web"}
	webReleaseApp    = kbov1.Application{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "shop", Name: "web"}}
)

func TestExportOfApplications(t *testing.T) {
	workload := []string{
		"namespaces/shop/apps/deployments/web.yaml",
		"namespaces/shop/core/configmaps/web-config.yaml",
		"namespaces/shop/core/secrets/web-secret.yaml",
		"namespaces/shop/core/services/web.yaml",
		"index.json",
	}
	for _, tc := range []struct {
		name   string
		apps   []kbov1.Application
		spec   kbov1.ManifestsBackupSpec
		want   []string
		counts []string
	}{
		{
			name:   "a workload",
			apps:   []kbov1.Application{webDeploymentApp},
			want:   append([]string{"cluster/core/namespaces/shop.yaml"}, workload...),
			counts: []string{"ConfigMap=1, Deployment=1, Namespace=1, Secret=1, Service=1"},
		},
		{
			name:   "a workload without cluster resources",
			apps:   []kbov1.Application{webDeploymentApp},
			spec:   kbov1.ManifestsBackupSpec{IncludeClusterResources: new(false)},
			want:   workload,
			counts: []string{"ConfigMap=1, Deployment=1, Secret=1, Service=1"},
		},
		{
			name: "a Helm release",
			apps: []kbov1.Application{webReleaseApp},
			want: []string{
				"cluster/core/namespaces/shop.yaml",
				"cluster/rbac.authorization.k8s.io/clusterroles/web.yaml",
				"namespaces/shop/apps/deployments/web.yaml",
				"namespaces/shop/core/configmaps/web-config.yaml",
				"namespaces/shop/core/secrets/sh.helm.release.v1.web.v1.yaml",
				"namespaces/shop/core/secrets/web-secret.yaml",
				"namespaces/shop/core/services/web.yaml",
				"index.json",
			},
			counts: []string{"ClusterRole=1, ConfigMap=1, Deployment=1, Namespace=1, Secret=2, Service=1"},
		},
		{
			name: "a Helm release without cluster resources",
			apps: []kbov1.Application{webReleaseApp},
			spec: kbov1.ManifestsBackupSpec{IncludeClusterResources: new(false)},
			want: []string{
				"namespaces/shop/apps/deployments/web.yaml",
				"namespaces/shop/core/configmaps/web-config.yaml",
				"namespaces/shop/core/secrets/sh.helm.release.v1.web.v1.yaml",
				"namespaces/shop/core/secrets/web-secret.yaml",
				"namespaces/shop/core/services/web.yaml",
				"index.json",
			},
			counts: []string{"ConfigMap=1, Deployment=1, Secret=2, Service=1"},
		},
		{
			name:   "two applications share objects",
			apps:   []kbov1.Application{webDeploymentApp, webReleaseApp},
			spec:   kbov1.ManifestsBackupSpec{IncludeClusterResources: new(false)},
			want:   []string{workload[0], workload[1], "namespaces/shop/core/secrets/sh.helm.release.v1.web.v1.yaml", workload[2], workload[3], workload[4]},
			counts: []string{"ConfigMap=1, Deployment=1, Secret=1, Service=1", "ConfigMap=1, Deployment=1, Secret=2, Service=1"},
		},
		{
			name: "the resource filter still applies",
			apps: []kbov1.Application{webDeploymentApp},
			spec: kbov1.ManifestsBackupSpec{ResourceFilter: kbov1.ResourceFilter{ExcludedResources: []string{"secrets", "deployments.apps"}}},
			want: []string{
				"cluster/core/namespaces/shop.yaml",
				"namespaces/shop/core/configmaps/web-config.yaml",
				"namespaces/shop/core/services/web.yaml",
				"index.json",
			},
			counts: []string{"ConfigMap=1, Namespace=1, Service=1"},
		},
		{
			name:   "the label selector still applies",
			apps:   []kbov1.Application{webDeploymentApp},
			spec:   kbov1.ManifestsBackupSpec{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "app"}}},
			want:   []string{"namespaces/shop/core/configmaps/web-config.yaml", "index.json"},
			counts: []string{"ConfigMap=1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, appCluster...)
			s := newStore(t)
			result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: tc.spec, Applications: tc.apps})
			if err != nil {
				t.Fatal(err)
			}
			if got := readArchive(t, s).paths(); !slices.Equal(got, tc.want) {
				t.Fatalf("the archive holds\n%q\nwant\n%q", got, tc.want)
			}
			if !slices.Equal(result.Applications, tc.counts) {
				t.Fatalf("counts %q, want %q", result.Applications, tc.counts)
			}
		})
	}
}

func TestExportOfApplicationsFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		apps []kbov1.Application
		spec kbov1.ManifestsBackupSpec
		want string
	}{
		{
			name: "a missing workload",
			apps: []kbov1.Application{webDeploymentApp, {Kind: kbov1.WorkloadStatefulSet, Namespace: "shop", Name: "db"}},
			want: "StatefulSet shop/db: the cluster does not serve statefulsets.apps",
		},
		{
			name: "a missing Deployment",
			apps: []kbov1.Application{{Kind: kbov1.WorkloadDeployment, Namespace: "shop", Name: "gone"}},
			want: "Deployment shop/gone does not exist",
		},
		{
			name: "a missing release",
			apps: []kbov1.Application{{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "shop", Name: "gone"}}},
			want: "HelmRelease shop/gone does not exist",
		},
		{
			name: "filters that leave nothing",
			apps: []kbov1.Application{webDeploymentApp},
			spec: kbov1.ManifestsBackupSpec{NamespaceFilter: kbov1.NamespaceFilter{ExcludedNamespaces: []string{"shop"}}},
			want: "the filters of spec.manifests select none of them",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, appCluster...)
			s := newStore(t)
			result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: tc.spec, Applications: tc.apps})
			if err == nil || !strings.Contains(err.Error(), tc.want) || result.OK || !strings.Contains(result.Message, tc.want) {
				t.Fatalf("Export = %+v, %v; want a failure with %q", result, err, tc.want)
			}
		})
	}
}
