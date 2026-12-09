package manifests

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

func TestExportStoresObjectsAsReturnedWhenCleanupIsDisabled(t *testing.T) {
	c := newCluster(t, namespaceShop, serviceWeb)
	s := newStore(t)
	no := false
	spec := kbov1.ManifestsBackupSpec{Cleanup: kbov1.ManifestCleanupSpec{Enabled: &no}}

	if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: spec}); err != nil {
		t.Fatal(err)
	}
	a := readArchive(t, s)

	var got, want map[string]any
	if err := yaml.Unmarshal([]byte(a.contents["namespaces/shop/core/services/web.yaml"]), &got); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(serviceWeb), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the Service is stored as\n%s\nwant it as the API returned it:\n%s", a.contents["namespaces/shop/core/services/web.yaml"], serviceWeb)
	}
	if managed, _, _ := unstructured.NestedSlice(got, "metadata", "managedFields"); len(managed) != 1 {
		t.Errorf("the stored Service has the managedFields %v, want the one entry the API returned", managed)
	}
	if a.index.Cleaned || a.descriptor.Manifests.Cleaned {
		t.Errorf("index.json says cleaned: %v, the descriptor %v; want false", a.index.Cleaned, a.descriptor.Manifests.Cleaned)
	}
}

func TestExportCleansWithTheSettingsOfTheSpec(t *testing.T) {
	c := newCluster(t, namespaceShop, deploymentWeb)
	s := newStore(t)
	spec := kbov1.ManifestsBackupSpec{Cleanup: kbov1.ManifestCleanupSpec{
		KeepStatus:        true,
		RemoveAnnotations: []string{"team"},
		RemoveLabels:      []string{"ap*"},
	}}

	if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: spec}); err != nil {
		t.Fatal(err)
	}

	want := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: shop
spec:
  replicas: 2
status:
  readyReplicas: 2
`
	if got := readArchive(t, s).contents["namespaces/shop/apps/deployments/web.yaml"]; got != want {
		t.Errorf("the Deployment is stored as\n%s\nwant\n%s", got, want)
	}
}

// paged is a dynamic client that answers a list the way an API server
// does: with at most Limit objects and a continue token for the rest. The
// fake client it wraps ignores both and does not record them.
type paged struct {
	dynamic.Interface
	requests []listRequest
}

// listRequest is one list call a paged client received.
type listRequest struct {
	resource string
	limit    int64
	token    string
	returned int
}

func (p *paged) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	inner := p.Interface.Resource(gvr)
	return pagedResource{NamespaceableResourceInterface: inner, scope: inner, resource: gvr.Resource, client: p}
}

type pagedResource struct {
	dynamic.NamespaceableResourceInterface
	// scope is the resource in the namespace that is listed.
	scope    dynamic.ResourceInterface
	resource string
	client   *paged
}

func (r pagedResource) Namespace(namespace string) dynamic.ResourceInterface {
	r.scope = r.NamespaceableResourceInterface.Namespace(namespace)
	return r
}

func (r pagedResource) List(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	list, err := r.scope.List(ctx, metav1.ListOptions{LabelSelector: opts.LabelSelector})
	if err != nil {
		return nil, err
	}
	// The continue token is the number of objects served so far.
	start := 0
	if opts.Continue != "" {
		if start, err = strconv.Atoi(opts.Continue); err != nil {
			return nil, err
		}
	}
	end := len(list.Items)
	if opts.Limit > 0 && start+int(opts.Limit) < end {
		end = start + int(opts.Limit)
		list.SetContinue(strconv.Itoa(end))
	}
	list.Items = list.Items[start:end]
	r.client.requests = append(r.client.requests, listRequest{
		resource: r.resource, limit: opts.Limit, token: opts.Continue, returned: len(list.Items),
	})
	return list, nil
}

func TestExportListsInPagesOf500(t *testing.T) {
	c := newCluster(t, namespaceShop)
	widgets := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
	for i := range 1201 {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "example.com/v1",
			"kind":       "Widget",
			"metadata":   map[string]any{"namespace": "shop", "name": fmt.Sprintf("w%04d", i)},
		}}
		if err := c.dyn.Tracker().Create(widgets, obj, "shop"); err != nil {
			t.Fatal(err)
		}
	}
	client := &paged{Interface: c.dyn}
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, client, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}

	var widgetRequests []listRequest
	for _, request := range client.requests {
		if request.limit != 500 {
			t.Errorf("%s were listed with the limit %d, want 500", request.resource, request.limit)
		}
		if request.resource == "widgets" {
			widgetRequests = append(widgetRequests, request)
		}
	}
	want := []listRequest{
		{resource: "widgets", limit: 500, token: "", returned: 500},
		{resource: "widgets", limit: 500, token: "500", returned: 500},
		{resource: "widgets", limit: 500, token: "1000", returned: 201},
	}
	if !slices.Equal(widgetRequests, want) {
		t.Errorf("the widgets were listed with %+v, want %+v", widgetRequests, want)
	}
	a := readArchive(t, s)
	if result.Objects != 1202 || len(a.headers) != 1203 || !slices.IsSorted(a.paths()[:1202]) {
		t.Errorf("Export counts %d objects, the archive holds %d entries; want the namespace, 1201 widgets and the index, sorted",
			result.Objects, len(a.headers))
	}
}

func TestExportAsksForOneObjectToSeeWhetherAResourceHasAny(t *testing.T) {
	c := newCluster(t, everything...)
	client := &paged{Interface: c.dyn}
	s := newStore(t)

	if _, err := Export(context.Background(), c.disco, client, s, prefix, Options{}); err != nil {
		t.Fatal(err)
	}

	var secrets []listRequest
	for _, request := range client.requests {
		if request.resource == "secrets" {
			secrets = append(secrets, request)
		}
	}
	if want := []listRequest{{resource: "secrets", limit: 1}}; !slices.Equal(secrets, want) {
		t.Errorf("secrets, of which the cluster has none, were listed with %+v; want %+v", secrets, want)
	}
}

func TestExportPassesTheLabelSelectorToEveryListOfObjects(t *testing.T) {
	c := newCluster(t, everything...)
	s := newStore(t)
	spec := kbov1.ManifestsBackupSpec{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "shop"}}}

	if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{Spec: spec}); err != nil {
		t.Fatal(err)
	}

	walks := 0
	for _, action := range c.dyn.Actions() {
		opts := action.(clienttesting.ListActionImpl).ListOptions
		// The list that walks the namespaces is the one list of
		// namespaces without a selector; their export has it.
		if action.GetResource().Resource == "namespaces" && opts.LabelSelector == "" {
			walks++
			continue
		}
		if opts.LabelSelector != "app=shop" {
			t.Errorf("%s in namespace %q was listed with the selector %q, want app=shop",
				action.GetResource().Resource, action.GetNamespace(), opts.LabelSelector)
		}
	}
	if walks != 1 {
		t.Errorf("the namespaces were listed %d times without the selector, want once, to walk them", walks)
	}
}

func TestExportListsAResourceWithoutObjectsOnlyOnce(t *testing.T) {
	c := newCluster(t, everything...)
	s := newStore(t)

	if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{}); err != nil {
		t.Fatal(err)
	}

	lists := map[string]int{}
	for _, action := range c.dyn.Actions() {
		lists[action.GetResource().Resource]++
	}
	// Three namespaces: one list to see whether the type has objects,
	// then one per namespace if it has.
	if lists["secrets"] != 1 || lists["jobs"] != 1 {
		t.Errorf("secrets were listed %d times and jobs %d times, want once each: the cluster has none", lists["secrets"], lists["jobs"])
	}
	if lists["configmaps"] != 4 {
		t.Errorf("configmaps were listed %d times, want once and then in each of the 3 namespaces", lists["configmaps"])
	}
}

// listOf returns a reactor that answers a list with the objects, whatever
// was asked for.
func listOf(objects ...map[string]any) clienttesting.ReactionFunc {
	return func(clienttesting.Action) (bool, runtime.Object, error) {
		page := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "example.com/v1", "kind": "WidgetList"}}
		for _, obj := range objects {
			page.Items = append(page.Items, unstructured.Unstructured{Object: obj})
		}
		return true, page, nil
	}
}

func TestExportLeavesOutAnObjectWhoseNameIsNotSafeInAPath(t *testing.T) {
	for _, name := range []string{"..", ".", "", "a/b", "../../etc/passwd", `a\b`} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, namespaceShop)
			c.dyn.PrependReactor("list", "widgets", listOf(
				map[string]any{"metadata": map[string]any{"namespace": "shop", "name": name}},
				map[string]any{"metadata": map[string]any{"namespace": "shop", "name": "good"}},
			))
			s := newStore(t)

			result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
			if err != nil {
				t.Fatal(err)
			}
			a := readArchive(t, s)

			want := []string{"cluster/core/namespaces/shop.yaml", "namespaces/shop/example.com/widgets/good.yaml", "index.json"}
			if got := a.paths(); !slices.Equal(got, want) {
				t.Errorf("the archive holds %q, want %q", got, want)
			}
			if result.Warnings != 1 || len(a.descriptor.Warnings) != 1 || !strings.Contains(a.descriptor.Warnings[0], "cannot be part of a path") {
				t.Errorf("Export counts %d warnings, the descriptor has %q; want one about the name", result.Warnings, a.descriptor.Warnings)
			}
		})
	}
}

func TestExportLeavesOutAnObjectOfAnotherNamespaceThanTheOneListed(t *testing.T) {
	c := newCluster(t, namespaceShop)
	c.dyn.PrependReactor("list", "widgets", listOf(
		map[string]any{"metadata": map[string]any{"namespace": "../../tmp", "name": "stray"}},
		map[string]any{"metadata": map[string]any{"name": "nowhere"}},
		map[string]any{"metadata": map[string]any{"namespace": "shop", "name": "good"}},
	))
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"cluster/core/namespaces/shop.yaml", "namespaces/shop/example.com/widgets/good.yaml", "index.json"}
	if got := readArchive(t, s).paths(); !slices.Equal(got, want) {
		t.Errorf("the archive holds %q, want %q", got, want)
	}
	if result.Warnings != 2 {
		t.Errorf("Export counts %d warnings, want one for each of the two stray objects", result.Warnings)
	}
}

func TestExportStoresAnObjectThatIsListedTwiceOnce(t *testing.T) {
	c := newCluster(t, namespaceShop)
	c.dyn.PrependReactor("list", "widgets", listOf(
		map[string]any{"metadata": map[string]any{"namespace": "shop", "name": "twin"}, "spec": map[string]any{"size": int64(1)}},
		map[string]any{"metadata": map[string]any{"namespace": "shop", "name": "twin"}, "spec": map[string]any{"size": int64(2)}},
	))
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := readArchive(t, s)

	want := []string{"cluster/core/namespaces/shop.yaml", "namespaces/shop/example.com/widgets/twin.yaml", "index.json"}
	if got := a.paths(); !slices.Equal(got, want) {
		t.Errorf("the archive holds %q, want %q", got, want)
	}
	if result.Warnings != 1 || result.Objects != 2 || len(a.index.Objects) != 2 {
		t.Errorf("Export counts %d warnings and %d objects, index.json lists %d; want 1 warning and 2 objects",
			result.Warnings, result.Objects, len(a.index.Objects))
	}
}

func TestExportGivesAnObjectTheTypeItsListImplies(t *testing.T) {
	c := newCluster(t, namespaceShop)
	c.dyn.PrependReactor("list", "widgets", listOf(
		map[string]any{"metadata": map[string]any{"namespace": "shop", "name": "bare"}},
	))
	s := newStore(t)

	if _, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{}); err != nil {
		t.Fatal(err)
	}

	want := `apiVersion: example.com/v1
kind: Widget
metadata:
  name: bare
  namespace: shop
`
	if got := readArchive(t, s).contents["namespaces/shop/example.com/widgets/bare.yaml"]; got != want {
		t.Errorf("the object is stored as\n%s\nwant\n%s", got, want)
	}
}

func TestExportLeavesOutAnObjectWhoseKindIsUnknown(t *testing.T) {
	c := newCluster(t, namespaceShop)
	// A discovery that does not say what kind of object widgets are.
	c.disco.Resources = []*metav1.APIResourceList{
		{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "namespaces", Kind: "Namespace", Verbs: readVerbs}}},
		{GroupVersion: "example.com/v1", APIResources: []metav1.APIResource{{Name: "widgets", Namespaced: true, Verbs: readVerbs}}},
	}
	c.dyn.PrependReactor("list", "widgets", listOf(
		map[string]any{"metadata": map[string]any{"namespace": "shop", "name": "bare"}},
		map[string]any{"kind": "Widget", "metadata": map[string]any{"namespace": "shop", "name": "typed"}},
	))
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"cluster/core/namespaces/shop.yaml", "namespaces/shop/example.com/widgets/typed.yaml", "index.json"}
	if got := readArchive(t, s).paths(); !slices.Equal(got, want) {
		t.Errorf("the archive holds %q, want %q", got, want)
	}
	if result.Warnings != 1 {
		t.Errorf("Export counts %d warnings, want one for the object without a kind", result.Warnings)
	}
}

func TestExportWarnsWhenTheVersionOfTheClusterIsUnknown(t *testing.T) {
	c := newCluster(t, namespaceShop)
	c.disco.PrependReactor("get", "version", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, context.DeadlineExceeded
	})
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}

	if a := readArchive(t, s); a.index.KubernetesVersion != "" || result.Warnings != 1 || result.Objects != 1 {
		t.Errorf("index.json has the version %q, Export counts %d warnings and %d objects; want no version, 1 warning, 1 object",
			a.index.KubernetesVersion, result.Warnings, result.Objects)
	}
}

// manyNamespaces returns a cluster with n namespaces "ns-000"... and a
// ConfigMap in each, and a widget in each namespace whose number is given.
func manyNamespaces(t *testing.T, n int, widgetsIn ...int) *cluster {
	t.Helper()
	var objects []string
	for i := range n {
		objects = append(objects,
			fmt.Sprintf(`{apiVersion: v1, kind: Namespace, metadata: {name: ns-%03d}}`, i),
			fmt.Sprintf(`{apiVersion: v1, kind: ConfigMap, metadata: {name: app, namespace: ns-%03d}, data: {n: "%d"}}`, i, i))
	}
	for _, i := range widgetsIn {
		objects = append(objects, fmt.Sprintf(`{apiVersion: example.com/v1, kind: Widget, metadata: {name: w, namespace: ns-%03d}}`, i))
	}
	return newCluster(t, objects...)
}

func TestExportListsAResourceOnlyInTheNamespacesThatHoldItsObjects(t *testing.T) {
	c := manyNamespaces(t, 40, 3, 17)
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}

	lists := map[string]int{}
	for _, action := range c.dyn.Actions() {
		lists[action.GetResource().Resource]++
	}
	// One list of the whole cluster finds the namespaces that hold
	// widgets, then one list in each of them: not one in each of the 40.
	if lists["widgets"] != 3 {
		t.Errorf("widgets were listed %d times, want 3: in the whole cluster and in the 2 namespaces that hold them", lists["widgets"])
	}
	if lists["configmaps"] != 41 {
		t.Errorf("configmaps were listed %d times, want in the whole cluster and in each of the 40 namespaces", lists["configmaps"])
	}
	a := readArchive(t, s)
	for _, path := range []string{
		"namespaces/ns-003/example.com/widgets/w.yaml",
		"namespaces/ns-017/example.com/widgets/w.yaml",
		"namespaces/ns-039/core/configmaps/app.yaml",
	} {
		if _, ok := a.contents[path]; !ok {
			t.Errorf("the archive lacks %s", path)
		}
	}
	if result.Objects != 82 {
		t.Errorf("Export counts %d objects, want 40 namespaces, 40 ConfigMaps and 2 widgets", result.Objects)
	}
}

func TestExportFindsTheNamespacesOfAResourceInPages(t *testing.T) {
	widgetsIn := make([]int, 0, 1200)
	for i := range 1200 {
		widgetsIn = append(widgetsIn, i%12)
	}
	c := newCluster(t)
	widgets := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
	namespacesGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	for i := range 12 {
		ns := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": fmt.Sprintf("ns-%03d", i)},
		}}
		if err := c.dyn.Tracker().Create(namespacesGVR, ns, ""); err != nil {
			t.Fatal(err)
		}
	}
	for i, n := range widgetsIn {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "example.com/v1",
			"kind":       "Widget",
			"metadata":   map[string]any{"namespace": fmt.Sprintf("ns-%03d", n), "name": fmt.Sprintf("w%04d", i)},
		}}
		if err := c.dyn.Tracker().Create(widgets, obj, obj.GetNamespace()); err != nil {
			t.Fatal(err)
		}
	}
	client := &paged{Interface: c.dyn}
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, client, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var clusterWide []listRequest
	for _, request := range client.requests {
		if request.limit != pageSize {
			t.Errorf("%s were listed with the limit %d, want %d", request.resource, request.limit, pageSize)
		}
		if request.resource == "widgets" && request.returned == pageSize {
			clusterWide = append(clusterWide, request)
		}
	}
	if len(clusterWide) != 2 {
		t.Errorf("the widgets of the whole cluster were read in %d full pages, want 2 of 3: %+v", len(clusterWide), client.requests)
	}
	if result.Objects != 1212 {
		t.Errorf("Export counts %d objects, want 12 namespaces and 1200 widgets", result.Objects)
	}
}

func TestSafeSegment(t *testing.T) {
	for segment, want := range map[string]bool{
		"web":                      true,
		"system:controller:job":    true,
		"v1beta1.metrics.k8s.io":   true,
		"a..b":                     true,
		"...":                      true,
		"":                         false,
		".":                        false,
		"..":                       false,
		"a/b":                      false,
		"/":                        false,
		`a\b`:                      false,
		"a\x00b":                   false,
		"../cluster/core/secrets/": false,
	} {
		if got := safeSegment(segment); got != want {
			t.Errorf("safeSegment(%q) = %v, want %v", segment, got, want)
		}
	}
}
