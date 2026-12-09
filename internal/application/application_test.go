package application

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// served are the resource types of the test cluster.
var served = []Resource{
	{Version: "v1", Resource: "configmaps", Kind: "ConfigMap", Namespaced: true},
	{Version: "v1", Resource: "secrets", Kind: "Secret", Namespaced: true},
	{Version: "v1", Resource: "serviceaccounts", Kind: "ServiceAccount", Namespaced: true},
	{Version: "v1", Resource: "services", Kind: "Service", Namespaced: true},
	{Version: "v1", Resource: "persistentvolumeclaims", Kind: "PersistentVolumeClaim", Namespaced: true},
	{Version: "v1", Resource: "persistentvolumes", Kind: "PersistentVolume"},
	{Version: "v1", Resource: "pods", Kind: "Pod", Namespaced: true},
	{Version: "v1", Resource: "namespaces", Kind: "Namespace"},
	{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment", Namespaced: true},
	{Group: "apps", Version: "v1", Resource: "statefulsets", Kind: "StatefulSet", Namespaced: true},
	{Group: "apps", Version: "v1", Resource: "daemonsets", Kind: "DaemonSet", Namespaced: true},
	{Group: "apps", Version: "v1", Resource: "replicasets", Kind: "ReplicaSet", Namespaced: true},
	{Group: "batch", Version: "v1", Resource: "jobs", Kind: "Job", Namespaced: true},
	{Group: "batch", Version: "v1", Resource: "cronjobs", Kind: "CronJob", Namespaced: true},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles", Kind: "Role", Namespaced: true},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings", Kind: "RoleBinding", Namespaced: true},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles", Kind: "ClusterRole"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings", Kind: "ClusterRoleBinding"},
	{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses", Kind: "Ingress", Namespaced: true},
	{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies", Kind: "NetworkPolicy", Namespaced: true},
	{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes", Kind: "HTTPRoute", Namespaced: true},
	{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers", Kind: "HorizontalPodAutoscaler", Namespaced: true},
	{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets", Kind: "PodDisruptionBudget", Namespaced: true},
	{Group: "scheduling.k8s.io", Version: "v1", Resource: "priorityclasses", Kind: "PriorityClass"},
	{Group: "node.k8s.io", Version: "v1", Resource: "runtimeclasses", Kind: "RuntimeClass"},
}

func newSource(t *testing.T, resources []Resource, objects ...string) Source {
	t.Helper()
	scheme := runtime.NewScheme()
	listKinds := map[schema.GroupVersionResource]string{}
	for _, r := range resources {
		listKinds[r.GVR()] = r.Kind + "List"
	}
	var objs []runtime.Object
	for _, doc := range objects {
		u := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(doc), &u.Object); err != nil {
			t.Fatalf("%v in\n%s", err, doc)
		}
		objs = append(objs, u)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds, objs...)
	return DynamicSource(dyn, resources)
}

func refs(t *testing.T, c Closure) []string {
	t.Helper()
	if c.Missing != "" {
		t.Fatalf("missing: %s", c.Missing)
	}
	var out []string
	for _, r := range SortedRefs(c.Objects) {
		out = append(out, r.String())
	}
	return out
}

func resolveOne(t *testing.T, src Source, app kbov1.Application, cluster bool) Closure {
	t.Helper()
	res, err := Resolve(context.Background(), src, []kbov1.Application{app}, Options{ClusterResources: cluster})
	if err != nil {
		t.Fatal(err)
	}
	return res.Closures[0]
}

const webDeployment = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: shop}
spec:
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web, tier: front}}
    spec:
      serviceAccountName: web
      imagePullSecrets: [{name: pull}]
      volumes:
        - {name: a, configMap: {name: cm-volume}}
        - {name: b, secret: {secretName: secret-volume}}
        - name: c
          projected:
            sources:
              - configMap: {name: cm-projected}
              - secret: {name: secret-projected}
              - serviceAccountToken: {path: token}
        - {name: d, persistentVolumeClaim: {claimName: data}}
        - {name: e, emptyDir: {}}
      initContainers:
        - name: init
          image: busybox
          env:
            - name: X
              valueFrom: {secretKeyRef: {name: secret-init, key: x}}
      containers:
        - name: web
          image: nginx
          envFrom:
            - configMapRef: {name: cm-envfrom}
            - secretRef: {name: secret-envfrom}
          env:
            - {name: PLAIN, value: x}
            - name: WHY
              valueFrom: {configMapKeyRef: {name: cm-env, key: why}}
            - name: Z
              valueFrom: {fieldRef: {fieldPath: metadata.name}}
      ephemeralContainers:
        - name: debug
          image: busybox
          envFrom:
            - configMapRef: {name: cm-ephemeral}
`

// webCluster is a namespace with a Deployment that uses one of everything,
// and objects that look related but are not.
var webCluster = []string{
	webDeployment,
	`{apiVersion: v1, kind: ConfigMap, metadata: {name: cm-volume, namespace: shop}}`,
	`{apiVersion: v1, kind: ConfigMap, metadata: {name: unrelated, namespace: shop}}`,
	`{apiVersion: v1, kind: Secret, metadata: {name: unrelated, namespace: shop}}`,
	`{apiVersion: v1, kind: ServiceAccount, metadata: {name: web, namespace: shop}, imagePullSecrets: [{name: sa-pull}]}`,
	`{apiVersion: v1, kind: ServiceAccount, metadata: {name: other, namespace: shop}}`,
	`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data, namespace: shop}, spec: {volumeName: pv-data}}`,
	`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: other, namespace: shop}, spec: {volumeName: pv-other}}`,
	`{apiVersion: v1, kind: Pod, metadata: {name: web-1, namespace: shop, labels: {app: web}}}`,
	`{apiVersion: apps/v1, kind: ReplicaSet, metadata: {name: web-1, namespace: shop, labels: {app: web}}}`,
	`{apiVersion: v1, kind: Service, metadata: {name: web, namespace: shop}, spec: {selector: {app: web}}}`,
	`{apiVersion: v1, kind: Service, metadata: {name: web-front, namespace: shop}, spec: {selector: {app: web, tier: front}}}`,
	`{apiVersion: v1, kind: Service, metadata: {name: api, namespace: shop}, spec: {selector: {app: api}}}`,
	`{apiVersion: v1, kind: Service, metadata: {name: headless, namespace: shop}, spec: {}}`,
	`{apiVersion: v1, kind: Service, metadata: {name: web, namespace: other}, spec: {selector: {app: web}}}`,
	`{apiVersion: networking.k8s.io/v1, kind: Ingress, metadata: {name: web, namespace: shop},
	  spec: {tls: [{secretName: web-tls}], rules: [{http: {paths: [{path: /, pathType: Prefix, backend: {service: {name: web, port: {number: 80}}}}]}}]}}`,
	`{apiVersion: networking.k8s.io/v1, kind: Ingress, metadata: {name: default, namespace: shop}, spec: {defaultBackend: {service: {name: web-front}}}}`,
	`{apiVersion: networking.k8s.io/v1, kind: Ingress, metadata: {name: api, namespace: shop}, spec: {defaultBackend: {service: {name: api}}}}`,
	`{apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute, metadata: {name: web, namespace: shop}, spec: {rules: [{backendRefs: [{name: web, port: 80}]}]}}`,
	`{apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute, metadata: {name: cross, namespace: edge}, spec: {rules: [{backendRefs: [{name: web, namespace: shop, kind: Service}]}]}}`,
	`{apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute, metadata: {name: local, namespace: edge}, spec: {rules: [{backendRefs: [{name: web}]}]}}`,
	`{apiVersion: autoscaling/v2, kind: HorizontalPodAutoscaler, metadata: {name: web, namespace: shop}, spec: {scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: web}}}`,
	`{apiVersion: autoscaling/v2, kind: HorizontalPodAutoscaler, metadata: {name: api, namespace: shop}, spec: {scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: api}}}`,
	`{apiVersion: policy/v1, kind: PodDisruptionBudget, metadata: {name: web, namespace: shop}, spec: {selector: {matchLabels: {app: web}}}}`,
	`{apiVersion: policy/v1, kind: PodDisruptionBudget, metadata: {name: api, namespace: shop}, spec: {selector: {matchLabels: {app: api}}}}`,
	`{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: deny-all, namespace: shop}, spec: {podSelector: {}}}`,
	`{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: front, namespace: shop}, spec: {podSelector: {matchExpressions: [{key: tier, operator: In, values: [front]}]}}}`,
	`{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: api, namespace: shop}, spec: {podSelector: {matchLabels: {app: api}}}}`,
	`{apiVersion: rbac.authorization.k8s.io/v1, kind: RoleBinding, metadata: {name: web, namespace: shop},
	  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: web}, subjects: [{kind: ServiceAccount, name: web}]}`,
	`{apiVersion: rbac.authorization.k8s.io/v1, kind: RoleBinding, metadata: {name: view, namespace: shop},
	  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: view}, subjects: [{kind: ServiceAccount, name: web, namespace: shop}]}`,
	`{apiVersion: rbac.authorization.k8s.io/v1, kind: RoleBinding, metadata: {name: other, namespace: shop},
	  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: other}, subjects: [{kind: ServiceAccount, name: other}]}`,
	`{apiVersion: rbac.authorization.k8s.io/v1, kind: Role, metadata: {name: web, namespace: shop}}`,
	`{apiVersion: rbac.authorization.k8s.io/v1, kind: ClusterRoleBinding, metadata: {name: web-reader},
	  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: reader}, subjects: [{kind: ServiceAccount, name: web, namespace: shop}]}`,
	`{apiVersion: rbac.authorization.k8s.io/v1, kind: ClusterRoleBinding, metadata: {name: elsewhere},
	  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: reader}, subjects: [{kind: ServiceAccount, name: web, namespace: other}]}`,
}

var webApp = kbov1.Application{Kind: kbov1.WorkloadDeployment, Namespace: "shop", Name: "web"}

func TestWorkloadClosure(t *testing.T) {
	src := newSource(t, served, webCluster...)
	namespaced := []string{
		"configmaps shop/cm-env",
		"configmaps shop/cm-envfrom",
		"configmaps shop/cm-ephemeral",
		"configmaps shop/cm-projected",
		"configmaps shop/cm-volume",
		"persistentvolumeclaims shop/data",
		"secrets shop/pull",
		"secrets shop/sa-pull",
		"secrets shop/secret-envfrom",
		"secrets shop/secret-init",
		"secrets shop/secret-projected",
		"secrets shop/secret-volume",
		"secrets shop/web-tls",
		"serviceaccounts shop/web",
		"services shop/web",
		"services shop/web-front",
		"deployments.apps shop/web",
		"horizontalpodautoscalers.autoscaling shop/web",
		"httproutes.gateway.networking.k8s.io edge/cross",
		"httproutes.gateway.networking.k8s.io shop/web",
		"ingresses.networking.k8s.io shop/default",
		"ingresses.networking.k8s.io shop/web",
		"networkpolicies.networking.k8s.io shop/deny-all",
		"networkpolicies.networking.k8s.io shop/front",
		"poddisruptionbudgets.policy shop/web",
		"rolebindings.rbac.authorization.k8s.io shop/view",
		"rolebindings.rbac.authorization.k8s.io shop/web",
		"roles.rbac.authorization.k8s.io shop/web",
	}
	t.Run("without cluster resources", func(t *testing.T) {
		got := refs(t, resolveOne(t, src, webApp, false))
		want := sortedStrings(namespaced)
		if !slices.Equal(got, want) {
			t.Fatalf("closure\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("with cluster resources", func(t *testing.T) {
		got := refs(t, resolveOne(t, src, webApp, true))
		want := sortedStrings(append(slices.Clone(namespaced),
			"clusterrolebindings.rbac.authorization.k8s.io web-reader",
			"clusterroles.rbac.authorization.k8s.io reader",
			"clusterroles.rbac.authorization.k8s.io view",
			"namespaces edge",
			"namespaces shop",
			"persistentvolumes pv-data",
		))
		if !slices.Equal(got, want) {
			t.Fatalf("closure\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
}

func sortedStrings(s []string) []string {
	var refsOf []Ref
	for _, x := range s {
		res, rest, _ := strings.Cut(x, " ")
		resource, group, _ := strings.Cut(res, ".")
		ns, name, found := strings.Cut(rest, "/")
		if !found {
			ns, name = "", rest
		}
		refsOf = append(refsOf, Ref{Group: group, Resource: resource, Namespace: ns, Name: name})
	}
	slices.SortFunc(refsOf, compareRefs)
	var out []string
	for _, r := range refsOf {
		out = append(out, r.String())
	}
	return out
}

func TestClosureLeavesOutWhatTheClusterMakes(t *testing.T) {
	src := newSource(t, served, webCluster...)
	for _, r := range refs(t, resolveOne(t, src, webApp, true)) {
		for _, never := range []string{"pods ", "replicasets.apps ", "endpoints ", "endpointslices", "events"} {
			if strings.HasPrefix(r, never) {
				t.Errorf("the closure holds %s", r)
			}
		}
	}
}

func TestClosureOfACronJobReadsItsJobTemplate(t *testing.T) {
	src := newSource(t, served,
		`apiVersion: batch/v1
kind: CronJob
metadata: {name: report, namespace: shop}
spec:
  schedule: "@daily"
  jobTemplate:
    spec:
      template:
        metadata: {labels: {app: report}}
        spec:
          serviceAccountName: report
          containers:
            - name: report
              image: busybox
              envFrom: [{secretRef: {name: smtp}}]
          volumes: [{name: out, persistentVolumeClaim: {claimName: reports}}]`,
		`{apiVersion: v1, kind: ServiceAccount, metadata: {name: report, namespace: shop}}`,
		`{apiVersion: v1, kind: ServiceAccount, metadata: {name: default, namespace: shop}}`,
	)
	got := refs(t, resolveOne(t, src, kbov1.Application{Kind: kbov1.WorkloadCronJob, Namespace: "shop", Name: "report"}, false))
	want := []string{
		"persistentvolumeclaims shop/reports",
		"secrets shop/smtp",
		"serviceaccounts shop/report",
		"cronjobs.batch shop/report",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("closure %q, want %q", got, want)
	}
}

func TestClosureOfAPodWithoutServiceAccountHoldsTheDefaultOne(t *testing.T) {
	src := newSource(t, served,
		`{apiVersion: apps/v1, kind: DaemonSet, metadata: {name: agent, namespace: ops}, spec: {template: {spec: {containers: [{name: a, image: x}]}}}}`)
	got := refs(t, resolveOne(t, src, kbov1.Application{Kind: kbov1.WorkloadDaemonSet, Namespace: "ops", Name: "agent"}, false))
	want := []string{"serviceaccounts ops/default", "daemonsets.apps ops/agent"}
	if !slices.Equal(got, want) {
		t.Fatalf("closure %q, want %q", got, want)
	}
}

func TestClosureOfAStatefulSetHoldsTheClaimsOfItsTemplates(t *testing.T) {
	src := newSource(t, served,
		`apiVersion: apps/v1
kind: StatefulSet
metadata: {name: db, namespace: data}
spec:
  serviceName: db
  template:
    metadata: {labels: {app: db}}
    spec:
      containers: [{name: db, image: postgres}]
      volumes: [{name: shared, persistentVolumeClaim: {claimName: shared}}]
  volumeClaimTemplates:
    - metadata: {name: data}
    - metadata: {name: wal}`,
		`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data-db-0, namespace: data}}`,
		`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data-db-1, namespace: data}}`,
		`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data-db-7, namespace: data}}`,
		`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: wal-db-0, namespace: data}}`,
		`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: shared, namespace: data}}`,
		// Not of this StatefulSet.
		`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data-db-x, namespace: data}}`,
		`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data-db-2-0, namespace: data}}`,
		`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data-dbx-0, namespace: data}}`,
		`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: logs-db-0, namespace: data}}`,
		`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data-db-0, namespace: other}}`,
	)
	c := resolveOne(t, src, kbov1.Application{Kind: kbov1.WorkloadStatefulSet, Namespace: "data", Name: "db"}, false)
	var got []string
	for _, r := range c.Claims() {
		got = append(got, r.Name)
	}
	want := []string{"data-db-0", "data-db-1", "data-db-7", "shared", "wal-db-0"}
	if !slices.Equal(got, want) {
		t.Fatalf("claims %q, want %q", got, want)
	}
}

// release is a Helm release "web" in "shop" with objects in its namespace,
// in another one and outside of namespaces, and its storage.
var release = []string{
	`apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: shop
  annotations: {meta.helm.sh/release-name: web, meta.helm.sh/release-namespace: shop}
spec:
  template:
    metadata: {labels: {app: web}}
    spec:
      containers: [{name: web, image: nginx, envFrom: [{configMapRef: {name: made-by-hand}}]}]
      volumes: [{name: data, persistentVolumeClaim: {claimName: web-data}}]`,
	`{apiVersion: v1, kind: ConfigMap, metadata: {name: web, namespace: shop, annotations: {meta.helm.sh/release-name: web, meta.helm.sh/release-namespace: shop}}}`,
	`{apiVersion: v1, kind: ConfigMap, metadata: {name: made-by-hand, namespace: shop}}`,
	`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: web-data, namespace: shop, annotations: {meta.helm.sh/release-name: web, meta.helm.sh/release-namespace: shop}}}`,
	`{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: cache, namespace: shop, annotations: {meta.helm.sh/release-name: web, meta.helm.sh/release-namespace: shop}}}`,
	`{apiVersion: v1, kind: ConfigMap, metadata: {name: dashboard, namespace: monitoring, annotations: {meta.helm.sh/release-name: web, meta.helm.sh/release-namespace: shop}}}`,
	`{apiVersion: rbac.authorization.k8s.io/v1, kind: ClusterRole, metadata: {name: web, annotations: {meta.helm.sh/release-name: web, meta.helm.sh/release-namespace: shop}}}`,
	`{apiVersion: v1, kind: Secret, type: helm.sh/release.v1, metadata: {name: sh.helm.release.v1.web.v1, namespace: shop, labels: {owner: helm, name: web, version: "1"}}}`,
	`{apiVersion: v1, kind: Secret, type: helm.sh/release.v1, metadata: {name: sh.helm.release.v1.web.v2, namespace: shop, labels: {owner: helm, name: web, version: "2"}}}`,
	// Another release of the same name in another namespace, another
	// release in the same one, and a Secret that only looks like storage.
	`{apiVersion: v1, kind: ConfigMap, metadata: {name: web, namespace: staging, annotations: {meta.helm.sh/release-name: web, meta.helm.sh/release-namespace: staging}}}`,
	`{apiVersion: v1, kind: Secret, type: helm.sh/release.v1, metadata: {name: sh.helm.release.v1.web.v1, namespace: staging, labels: {owner: helm, name: web}}}`,
	`{apiVersion: v1, kind: ConfigMap, metadata: {name: api, namespace: shop, annotations: {meta.helm.sh/release-name: api, meta.helm.sh/release-namespace: shop}}}`,
	`{apiVersion: v1, kind: Secret, type: helm.sh/release.v1, metadata: {name: sh.helm.release.v1.api.v1, namespace: shop, labels: {owner: helm, name: api}}}`,
	`{apiVersion: v1, kind: Secret, type: Opaque, metadata: {name: lookalike, namespace: shop, labels: {owner: helm, name: web}}}`,
}

var webRelease = kbov1.Application{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "shop", Name: "web"}}

func TestReleaseClosure(t *testing.T) {
	src := newSource(t, served, release...)
	namespaced := []string{
		"configmaps monitoring/dashboard",
		"configmaps shop/made-by-hand",
		"configmaps shop/web",
		"persistentvolumeclaims shop/cache",
		"persistentvolumeclaims shop/web-data",
		"secrets shop/sh.helm.release.v1.web.v1",
		"secrets shop/sh.helm.release.v1.web.v2",
		"serviceaccounts shop/default",
		"deployments.apps shop/web",
	}
	t.Run("without cluster resources", func(t *testing.T) {
		got := refs(t, resolveOne(t, src, webRelease, false))
		if want := sortedStrings(namespaced); !slices.Equal(got, want) {
			t.Fatalf("closure\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("with cluster resources", func(t *testing.T) {
		got := refs(t, resolveOne(t, src, webRelease, true))
		want := sortedStrings(append(slices.Clone(namespaced), "clusterroles.rbac.authorization.k8s.io web",
			"namespaces monitoring", "namespaces shop"))
		if !slices.Equal(got, want) {
			t.Fatalf("closure\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
}

func TestReleaseFoundByItsStorageAlone(t *testing.T) {
	src := newSource(t, served,
		`{apiVersion: v1, kind: Secret, type: helm.sh/release.v1, metadata: {name: sh.helm.release.v1.empty.v1, namespace: shop, labels: {owner: helm, name: empty}}}`)
	got := refs(t, resolveOne(t, src, kbov1.Application{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "shop", Name: "empty"}}, true))
	if want := []string{"namespaces shop", "secrets shop/sh.helm.release.v1.empty.v1"}; !slices.Equal(got, want) {
		t.Fatalf("closure %q, want %q", got, want)
	}
}

func TestMissingApplications(t *testing.T) {
	src := newSource(t, served, release...)
	apps := []kbov1.Application{
		{Kind: kbov1.WorkloadDeployment, Namespace: "shop", Name: "gone"},
		{Kind: kbov1.WorkloadStatefulSet, Namespace: "shop", Name: "web"},
		{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "shop", Name: "gone"}},
		{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "elsewhere", Name: "web"}},
		webRelease,
	}
	res, err := Resolve(context.Background(), src, apps, Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Deployment shop/gone does not exist",
		"StatefulSet shop/web does not exist",
		"HelmRelease shop/gone does not exist: no release Secret and no object of the release found",
		"HelmRelease elsewhere/web does not exist: no release Secret and no object of the release found",
	}
	if got := res.Missing(); !slices.Equal(got, want) {
		t.Fatalf("missing %q, want %q", got, want)
	}
}

func TestUnionAndDeterminism(t *testing.T) {
	src := newSource(t, served, append(slices.Clone(webCluster), release[1:]...)...)
	apps := []kbov1.Application{webApp, webRelease}
	first, err := Resolve(context.Background(), src, apps, Options{ClusterResources: true})
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		again, err := Resolve(context.Background(), src, apps, Options{ClusterResources: true})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(first, again) {
			t.Fatal("two resolutions of the same cluster differ")
		}
	}
	union := first.Union()
	// Each application's objects are in the union, a shared one with both.
	if got := union[Ref{Resource: "configmaps", Namespace: "shop", Name: "cm-volume"}]; !slices.Equal(got, []int{0}) {
		t.Fatalf("cm-volume belongs to %v", got)
	}
	if got := union[Ref{Resource: "configmaps", Namespace: "shop", Name: "web"}]; !slices.Equal(got, []int{1}) {
		t.Fatalf("the release's ConfigMap belongs to %v", got)
	}
}

// claimsOnly are the types the operator reads.
var claimsOnly = []Resource{
	{Version: "v1", Resource: "persistentvolumeclaims", Kind: "PersistentVolumeClaim", Namespaced: true},
	{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment", Namespaced: true},
	{Group: "apps", Version: "v1", Resource: "statefulsets", Kind: "StatefulSet", Namespaced: true},
	{Group: "apps", Version: "v1", Resource: "daemonsets", Kind: "DaemonSet", Namespaced: true},
	{Group: "batch", Version: "v1", Resource: "jobs", Kind: "Job", Namespaced: true},
	{Group: "batch", Version: "v1", Resource: "cronjobs", Kind: "CronJob", Namespaced: true},
}

func TestTheClaimsOfAClosureFollowFromWorkloadsAndClaimsAlone(t *testing.T) {
	objects := append(slices.Clone(webCluster), release[1:]...)
	apps := []kbov1.Application{webApp, webRelease}
	for _, cluster := range []bool{false, true} {
		full, err := Resolve(context.Background(), newSource(t, served, objects...), apps, Options{ClusterResources: cluster})
		if err != nil {
			t.Fatal(err)
		}
		partial, err := Resolve(context.Background(), newSource(t, claimsOnly, objects...), apps, Options{ClusterResources: cluster})
		if err != nil {
			t.Fatal(err)
		}
		for i := range apps {
			if a, b := full.Closures[i].Claims(), partial.Closures[i].Claims(); !slices.Equal(a, b) {
				t.Fatalf("%s: claims %v from every type, %v from workloads and claims", apps[i], a, b)
			}
			if len(full.Closures[i].Claims()) == 0 {
				t.Fatalf("%s has no claims", apps[i])
			}
		}
	}
}

// TestClosureHoldsWhatARestoreElsewhereNeeds covers what a restore into
// another cluster, or after the namespace is gone, needs besides the
// objects of the namespace: the Namespace objects themselves (labels such
// as the Pod Security level), RoleBindings in other namespaces that bind
// the ServiceAccount, and the PriorityClass and RuntimeClass of the pods.
// The roles and bindings every cluster makes itself are left out: a
// restored copy would overwrite what every other application relies on.
func TestClosureHoldsWhatARestoreElsewhereNeeds(t *testing.T) {
	src := newSource(t, served,
		`apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: shop}
spec:
  template:
    spec:
      serviceAccountName: web
      priorityClassName: high
      runtimeClassName: sandboxed
      containers: [{name: web, image: nginx}]`,
		`{apiVersion: apps/v1, kind: DaemonSet, metadata: {name: agent, namespace: ops}, spec: {template: {spec: {priorityClassName: system-node-critical, containers: [{name: a, image: x}]}}}}`,
		`{apiVersion: v1, kind: Namespace, metadata: {name: shop, labels: {pod-security.kubernetes.io/enforce: restricted}}}`,
		`{apiVersion: v1, kind: Namespace, metadata: {name: config}}`,
		`{apiVersion: rbac.authorization.k8s.io/v1, kind: RoleBinding, metadata: {name: web-reader, namespace: config},
		  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: reader}, subjects: [{kind: ServiceAccount, name: web, namespace: shop}]}`,
		`{apiVersion: rbac.authorization.k8s.io/v1, kind: RoleBinding, metadata: {name: local, namespace: config},
		  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: reader}, subjects: [{kind: ServiceAccount, name: web}]}`,
		`{apiVersion: rbac.authorization.k8s.io/v1, kind: RoleBinding, metadata: {name: view, namespace: shop},
		  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: view}, subjects: [{kind: ServiceAccount, name: web}]}`,
		`{apiVersion: rbac.authorization.k8s.io/v1, kind: ClusterRole, metadata: {name: view, labels: {kubernetes.io/bootstrapping: rbac-defaults}}}`,
		`{apiVersion: rbac.authorization.k8s.io/v1, kind: ClusterRoleBinding, metadata: {name: "system:web", labels: {kubernetes.io/bootstrapping: rbac-defaults}},
		  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: "system:web"}, subjects: [{kind: ServiceAccount, name: web, namespace: shop}]}`,
		`{apiVersion: scheduling.k8s.io/v1, kind: PriorityClass, metadata: {name: high}, value: 1000}`,
		`{apiVersion: node.k8s.io/v1, kind: RuntimeClass, metadata: {name: sandboxed}, handler: runsc}`,
	)
	namespaced := []string{
		"serviceaccounts shop/web",
		"deployments.apps shop/web",
		"rolebindings.rbac.authorization.k8s.io config/web-reader",
		"rolebindings.rbac.authorization.k8s.io shop/view",
		"roles.rbac.authorization.k8s.io config/reader",
	}
	t.Run("without cluster resources", func(t *testing.T) {
		got := refs(t, resolveOne(t, src, webApp, false))
		if want := sortedStrings(namespaced); !slices.Equal(got, want) {
			t.Fatalf("closure\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("with cluster resources", func(t *testing.T) {
		got := refs(t, resolveOne(t, src, webApp, true))
		want := sortedStrings(append(slices.Clone(namespaced),
			"namespaces config",
			"namespaces shop",
			"priorityclasses.scheduling.k8s.io high",
			"runtimeclasses.node.k8s.io sandboxed",
		))
		if !slices.Equal(got, want) {
			t.Fatalf("closure\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("a reserved PriorityClass", func(t *testing.T) {
		got := refs(t, resolveOne(t, src, kbov1.Application{Kind: kbov1.WorkloadDaemonSet, Namespace: "ops", Name: "agent"}, true))
		want := sortedStrings([]string{"namespaces ops", "serviceaccounts ops/default", "daemonsets.apps ops/agent"})
		if !slices.Equal(got, want) {
			t.Fatalf("closure %q, want %q", got, want)
		}
	})
}
