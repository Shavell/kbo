package application

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// mapSource serves fixed objects of the types in served, without a fake
// client's checks: the objects are whatever the fuzzer made of them.
type mapSource map[string][]*unstructured.Unstructured

func (m mapSource) Resources() []Resource { return served }

func (m mapSource) Get(_ context.Context, r Resource, namespace, name string) (*unstructured.Unstructured, error) {
	for _, obj := range m[r.Resource] {
		if obj.GetNamespace() == namespace && obj.GetName() == name {
			return obj, nil
		}
	}
	return nil, nil
}

func (m mapSource) List(_ context.Context, r Resource, namespace, _ string, visit func(*unstructured.Unstructured)) error {
	for _, obj := range m[r.Resource] {
		if namespace == "" || obj.GetNamespace() == namespace {
			visit(obj)
		}
	}
	return nil
}

// FuzzResolve feeds objects of any shape, as the API server could return
// them, to the resolution of a workload and a release: it may fail, but
// never panic.
func FuzzResolve(f *testing.F) {
	f.Add([]byte(webDeployment), []byte(webCluster[10]))
	f.Add([]byte(release[0]), []byte(release[7]))
	f.Add([]byte(`{metadata: {name: web, namespace: shop}, spec: {template: {spec: {volumes: [{persistentVolumeClaim: 3}]}}}}`), []byte(`{spec: {selector: [1]}}`))
	f.Add([]byte(`{metadata: {name: web, namespace: shop}, spec: {volumeClaimTemplates: [{metadata: {name: "a.*"}}]}}`), []byte(`{subjects: x}`))
	f.Fuzz(func(t *testing.T, workload, other []byte) {
		var w, o map[string]any
		if yaml.Unmarshal(workload, &w) != nil || yaml.Unmarshal(other, &o) != nil {
			return
		}
		wu := &unstructured.Unstructured{Object: w}
		wu.SetNamespace("shop")
		wu.SetName("web")
		wu.SetAnnotations(map[string]string{AnnotationReleaseName: "web", AnnotationReleaseNamespace: "shop"})
		ou := &unstructured.Unstructured{Object: o}
		ou.SetNamespace("shop")
		src := mapSource{}
		for _, r := range served {
			src[r.Resource] = []*unstructured.Unstructured{ou}
		}
		src["deployments"] = []*unstructured.Unstructured{wu}
		src["statefulsets"] = []*unstructured.Unstructured{wu}
		apps := []kbov1.Application{
			{Kind: kbov1.WorkloadDeployment, Namespace: "shop", Name: "web"},
			{Kind: kbov1.WorkloadStatefulSet, Namespace: "shop", Name: "web"},
			{HelmRelease: &kbov1.HelmReleaseReference{Namespace: "shop", Name: "web"}},
		}
		_, _ = Resolve(context.Background(), src, apps, Options{ClusterResources: true})
	})
}
