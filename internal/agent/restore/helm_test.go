package restore

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/Shavell/kbo/internal/application"
)

// releaseObjects are a Helm release "web" in "shop": a ConfigMap of the
// release and the Secret that stores it.
func releaseObjects() []map[string]any {
	cm := object("v1", "ConfigMap", "shop", "web")
	cm["metadata"].(map[string]any)["annotations"] = map[string]any{
		application.AnnotationReleaseName: "web", application.AnnotationReleaseNamespace: "shop",
	}
	release := labelled(object("v1", "Secret", "shop", "sh.helm.release.v1.web.v1"), map[string]any{"owner": "helm", "name": "web"})
	release["type"] = application.ReleaseSecretType
	return []map[string]any{object("v1", "Namespace", "", "shop"), cm, release}
}

func TestAMappingThatMovesAHelmReleaseIsRefused(t *testing.T) {
	c := newCluster(t, nil, releaseObjects()...)
	s := restoreEverything()
	s.NamespaceMapping = map[string]string{"shop": "shop-copy"}
	result, err := c.run(Options{Spec: s})
	want := "the namespace mapping would move the storage of Helm releases (shop/sh.helm.release.v1.web.v1 to shop-copy)"
	if err == nil || !strings.Contains(err.Error(), want) || result.OK {
		t.Fatalf("Run = %+v, %v; want a failure with %q", result, err, want)
	}
	if created := c.created(); len(created) != 0 {
		t.Fatalf("a refused restore created %q", created)
	}
}

func TestAHelmReleaseIsRestoredWithoutMapping(t *testing.T) {
	c := newCluster(t, nil, releaseObjects()...)
	s := restoreEverything()
	s.NamespaceMapping = map[string]string{"other": "other-copy"}
	if result, err := c.run(Options{Spec: s}); err != nil || result.Failed != 0 {
		t.Fatalf("Run = %+v, %v", result, err)
	}
	c.get(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, "shop", "sh.helm.release.v1.web.v1")
}

func TestTheMappingMovesTheReleaseNamespaceOfObjectsWithoutTheirRelease(t *testing.T) {
	objects := releaseObjects()[:2]
	c := newCluster(t, nil, objects...)
	s := restoreEverything()
	s.NamespaceMapping = map[string]string{"shop": "shop-copy"}
	if result, err := c.run(Options{Spec: s}); err != nil || result.Failed != 0 {
		t.Fatalf("Run = %+v, %v", result, err)
	}
	cm := c.get(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, "shop-copy", "web")
	if got := cm.GetAnnotations()[application.AnnotationReleaseNamespace]; got != "shop-copy" {
		t.Fatalf("the release namespace of the moved object is %q, want shop-copy", got)
	}
}
