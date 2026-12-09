package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/application"
)

func appDeployment(namespace, name string, annotations map[string]string, claims ...string) *appsv1.Deployment {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Annotations: annotations}}
	for _, c := range claims {
		d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes, corev1.Volume{Name: c, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: c},
		}})
	}
	return d
}

func releaseAnnotations(namespace, name string) map[string]string {
	return map[string]string{application.AnnotationReleaseName: name, application.AnnotationReleaseNamespace: namespace}
}

// appObjects is a namespace with a Deployment, a StatefulSet, a release
// and claims of each, and claims of nothing.
func appObjects() []client.Object {
	db := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "db"},
		Spec: appsv1.StatefulSetSpec{VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
			{ObjectMeta: metav1.ObjectMeta{Name: "data"}},
		}},
	}
	labelled := claimObj("shop", "web-cache")
	labelled.Labels = map[string]string{"backup": "yes"}
	released := claimObj("shop", "cache")
	released.Annotations = releaseAnnotations("shop", "store")
	return []client.Object{
		appDeployment("shop", "web", nil, "web-data", "web-cache"),
		appDeployment("shop", "api", releaseAnnotations("shop", "store"), "api-data"),
		db,
		claimObj("shop", "web-data"), labelled, released, claimObj("shop", "api-data"),
		claimObj("shop", "data-db-0"), claimObj("shop", "data-db-1"), claimObj("shop", "unrelated"),
		workloadPod("shop", "web-1", hooksAnnotations("sync", ""), "web-data"),
		workloadPod("shop", "other-1", hooksAnnotations("sync", ""), "unrelated"),
	}
}

func itemNames(items []kbov1.VolumeBackupStatus) []string {
	var out []string
	for _, i := range items {
		out = append(out, i.Name)
	}
	return out
}

func TestVolumePlanOfApplications(t *testing.T) {
	web := kbov1.Application{Kind: kbov1.WorkloadDeployment, Namespace: "shop", Name: "web"}
	db := kbov1.Application{Kind: kbov1.WorkloadStatefulSet, Namespace: "shop", Name: "db"}
	store := kbov1.Application{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "shop", Name: "store"}}
	for _, tc := range []struct {
		name    string
		apps    []kbov1.Application
		volumes kbov1.VolumesBackupSpec
		want    []string
		claims  []int32
	}{
		{name: "a Deployment", apps: []kbov1.Application{web}, want: []string{"web-cache", "web-data"}, claims: []int32{2}},
		{name: "a StatefulSet", apps: []kbov1.Application{db}, want: []string{"data-db-0", "data-db-1"}, claims: []int32{2}},
		{name: "a Helm release", apps: []kbov1.Application{store}, want: []string{"api-data", "cache"}, claims: []int32{2}},
		{
			name: "the union of several", apps: []kbov1.Application{web, db, store},
			want:   []string{"api-data", "cache", "data-db-0", "data-db-1", "web-cache", "web-data"},
			claims: []int32{2, 2, 2},
		},
		{
			name: "the label selector still applies", apps: []kbov1.Application{web, db},
			volumes: kbov1.VolumesBackupSpec{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"backup": "yes"}}},
			want:    []string{"web-cache"}, claims: []int32{1, 0},
		},
		{
			name: "the namespace filter still applies", apps: []kbov1.Application{web},
			volumes: kbov1.VolumesBackupSpec{NamespaceFilter: kbov1.NamespaceFilter{ExcludedNamespaces: []string{"shop"}}},
			want:    nil, claims: []int32{0},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHookFixture(t, 2, appObjects()...)
			f.backup.Spec.Applications = tc.apps
			f.backup.Spec.Volumes.LabelSelector = tc.volumes.LabelSelector
			f.backup.Spec.Volumes.NamespaceFilter = tc.volumes.NamespaceFilter
			items, apps, err := f.r.planVolumes(context.Background(), f.backup)
			if err != nil {
				t.Fatal(err)
			}
			if got := itemNames(items); !slices.Equal(got, tc.want) {
				t.Fatalf("planned %q, want %q", got, tc.want)
			}
			if apps == nil || apps.Failure != "" || !slices.Equal(apps.Claims, tc.claims) {
				t.Fatalf("applications %+v, want claims %v", apps, tc.claims)
			}
		})
	}
}

func TestVolumePlanOfApplicationsRunsTheHooksOfTheirPodsOnly(t *testing.T) {
	f := newHookFixture(t, 2, appObjects()...)
	f.backup.Spec.Applications = []kbov1.Application{{Kind: kbov1.WorkloadDeployment, Namespace: "shop", Name: "web"}}
	f.plan()
	var pods []string
	for _, h := range f.backup.Status.Volumes.Hooks {
		pods = append(pods, h.Pod)
	}
	if !slices.Equal(pods, []string{"web-1"}) {
		t.Fatalf("hooks planned for %q, want web-1 only", pods)
	}
}

func TestVolumePlanOfAMissingApplicationFails(t *testing.T) {
	for _, tc := range []struct {
		name      string
		app       kbov1.Application
		manifests bool
		want      string
	}{
		{"a missing workload", kbov1.Application{Kind: kbov1.WorkloadDeployment, Namespace: "shop", Name: "gone"}, true, "Deployment shop/gone does not exist"},
		{"a release without workloads or claims and no manifests part", kbov1.Application{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "shop", Name: "gone"}}, false,
			"HelmRelease shop/gone: no workload or claim of the release found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHookFixture(t, 2, appObjects()...)
			f.backup.Spec.Applications = []kbov1.Application{tc.app}
			f.backup.Spec.Manifests.Enabled = &tc.manifests
			items, apps, err := f.r.planVolumes(context.Background(), f.backup)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 0 || apps == nil || !strings.Contains(apps.Failure, tc.want) {
				t.Fatalf("planned %q, %+v; want a failure with %q", itemNames(items), apps, tc.want)
			}
		})
	}
}

func TestVolumePlanLeavesAReleaseItCannotSeeToTheManifestsPart(t *testing.T) {
	f := newHookFixture(t, 2, appObjects()...)
	f.backup.Spec.Applications = []kbov1.Application{{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "shop", Name: "config-only"}}}
	items, apps, err := f.r.planVolumes(context.Background(), f.backup)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 || apps == nil || apps.Failure != "" || !slices.Equal(apps.Claims, []int32{0}) {
		t.Fatalf("planned %q, %+v; want nothing and no failure", itemNames(items), apps)
	}
}

// A type the operator cannot list while looking for the workloads and
// claims of a Helm release (a ClusterRole from before applications) must
// not silently leave the release's claims out of the backup.
func TestVolumePlanOfAReleaseFailsWhenAWorkloadTypeCannotBeListed(t *testing.T) {
	f := newHookFixture(t, 2, appObjects()...)
	f.r.Reader = interceptor.NewClient(f.r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if u, ok := list.(*unstructured.UnstructuredList); ok && u.GroupVersionKind().Kind == "CronJobList" {
				return apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "cronjobs"}, "", errors.New("no rule"))
			}
			return c.List(ctx, list, opts...)
		},
	})
	f.backup.Spec.Applications = []kbov1.Application{{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "shop", Name: "store"}}}
	items, apps, err := f.r.planVolumes(context.Background(), f.backup)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 || apps == nil || !strings.Contains(apps.Failure, "cronjobs.batch could not be listed") {
		t.Fatalf("planned %q, %+v; want a failure naming cronjobs.batch", itemNames(items), apps)
	}
}
