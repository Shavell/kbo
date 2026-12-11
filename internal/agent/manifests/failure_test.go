package manifests

import (
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	discoveryfake "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// forbidden is the error of an API server that refuses to list widgets.
var forbidden = apierrors.NewForbidden(schema.GroupResource{Group: "example.com", Resource: "widgets"}, "", errors.New("not allowed"))

func TestExportReportsAResourceThatCannotBeListedAndGoesOn(t *testing.T) {
	c := newCluster(t, everything...)
	c.dyn.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden
	})
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := readArchive(t, s)

	wantPaths := []string{
		"cluster/core/namespaces/shop-eu.yaml",
		"cluster/core/namespaces/shop.yaml",
		"cluster/core/namespaces/tools.yaml",
		"cluster/rbac.authorization.k8s.io/clusterroles/reader.yaml",
		"namespaces/shop/apps/deployments/web.yaml",
		"namespaces/shop/core/configmaps/app.yaml",
		"namespaces/shop/core/services/web.yaml",
		"index.json",
	}
	if got := a.paths(); !slices.Equal(got, wantPaths) {
		t.Errorf("the archive holds\n%q\nwant\n%q", got, wantPaths)
	}
	wantFailed := []layout.ManifestFailure{{Resource: "widgets.example.com", Message: forbidden.Error()}}
	if !reflect.DeepEqual(a.index.Failed, wantFailed) {
		t.Errorf("index.json lists the failures %+v, want %+v", a.index.Failed, wantFailed)
	}
	wantWarnings := []string{"widgets.example.com: " + forbidden.Error()}
	if !result.OK || result.Warnings != 1 || a.descriptor.WarningCount != 1 || !slices.Equal(a.descriptor.Warnings, wantWarnings) {
		t.Errorf("Export = %+v with the descriptor warnings %q (%d); want ok with the one warning %q",
			result, a.descriptor.Warnings, a.descriptor.WarningCount, wantWarnings)
	}
}

func TestExportReportsAClusterScopedResourceThatCannotBeListed(t *testing.T) {
	c := newCluster(t, everything...)
	unavailable := apierrors.NewServiceUnavailable("the server is currently unable to handle the request")
	c.dyn.PrependReactor("list", "clusterroles", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, unavailable
	})
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := readArchive(t, s)

	wantFailed := []layout.ManifestFailure{{Resource: "clusterroles.rbac.authorization.k8s.io", Message: unavailable.Error()}}
	if !reflect.DeepEqual(a.index.Failed, wantFailed) {
		t.Errorf("index.json lists the failures %+v, want %+v", a.index.Failed, wantFailed)
	}
	if result.Warnings != 1 || result.Objects != 8 {
		t.Errorf("Export counts %d warnings and %d objects, want 1 and the 8 other objects", result.Warnings, result.Objects)
	}
}

func TestExportReportsAResourceThatFailsInSomeNamespacesOnce(t *testing.T) {
	c := newCluster(t, namespaceShop, namespaceShopEU, namespaceTools, widgetShop, widgetEU, widgetTools)
	c.dyn.PrependReactor("list", "widgets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if ns := action.GetNamespace(); ns == "shop" || ns == "shop-eu" {
			return true, nil, forbidden
		}
		return false, nil, nil
	})
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := readArchive(t, s)

	if got := a.paths(); !slices.Contains(got, "namespaces/tools/example.com/widgets/w2.yaml") ||
		slices.Contains(got, "namespaces/shop/example.com/widgets/w0.yaml") ||
		slices.Contains(got, "namespaces/shop-eu/example.com/widgets/w1.yaml") {
		t.Errorf("the archive holds %q, want the widgets of the namespace tools and no others", got)
	}
	wantFailed := []layout.ManifestFailure{{
		Resource: "widgets.example.com",
		Message:  `in namespace "shop-eu": ` + forbidden.Error() + " (failures in other namespaces: 1)",
	}}
	if !reflect.DeepEqual(a.index.Failed, wantFailed) {
		t.Errorf("index.json lists the failures %+v, want %+v", a.index.Failed, wantFailed)
	}
	if result.Warnings != 2 {
		t.Errorf("Export counts %d warnings, want one for each namespace the list failed in", result.Warnings)
	}
}

// brokenGroup is a discovery whose request for the resources of one group
// version fails, as it does for an aggregated API that is not available.
type brokenGroup struct {
	*discoveryfake.FakeDiscovery
	groupVersion string
}

func (d brokenGroup) ServerResourcesForGroupVersionWithContext(ctx context.Context, groupVersion string) (*metav1.APIResourceList, error) {
	if groupVersion == d.groupVersion {
		return nil, errors.New("the server is currently unable to handle the request")
	}
	return d.FakeDiscovery.ServerResourcesForGroupVersionWithContext(ctx, groupVersion)
}

func TestExportReportsAGroupWhoseDiscoveryFailsAndGoesOn(t *testing.T) {
	c := newCluster(t, everything...)
	s := newStore(t)
	disco := brokenGroup{FakeDiscovery: c.disco, groupVersion: "example.com/v1"}

	result, err := Export(context.Background(), disco, c.dyn, s, prefix, Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := readArchive(t, s)

	wantFailed := []layout.ManifestFailure{{
		Resource: "*.example.com",
		Message:  "discovery of example.com/v1 failed: the server is currently unable to handle the request",
	}}
	if !reflect.DeepEqual(a.index.Failed, wantFailed) {
		t.Errorf("index.json lists the failures %+v, want %+v", a.index.Failed, wantFailed)
	}
	if result.Warnings != 1 || a.descriptor.WarningCount != 1 {
		t.Errorf("Export counts %d warnings, the descriptor %d; want 1", result.Warnings, a.descriptor.WarningCount)
	}
	if result.Objects != 7 || !slices.Contains(a.paths(), "namespaces/shop/core/configmaps/app.yaml") {
		t.Errorf("the archive holds %q, want the 7 objects of the other groups", a.paths())
	}
}

func TestExportReportsAFailedGroupOnlyWhenItWouldExportFromIt(t *testing.T) {
	for _, tc := range []struct {
		name         string
		groupVersion string
		filter       kbov1.ResourceFilter
		wantFailed   bool
	}{
		{name: "a group that is never exported", groupVersion: "metrics.k8s.io/v1beta1", wantFailed: false},
		{
			name: "a group that is never exported, with a wildcard", groupVersion: "metrics.k8s.io/v1beta1",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"*.metrics.k8s.io"}}, wantFailed: false,
		},
		{
			name: "a group that is never exported, with a resource of it named", groupVersion: "metrics.k8s.io/v1beta1",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"pods.metrics.k8s.io"}}, wantFailed: true,
		},
		{
			name: "an excluded group", groupVersion: "example.com/v1",
			filter: kbov1.ResourceFilter{ExcludedResources: []string{"*.example.com"}}, wantFailed: false,
		},
		{
			name: "a group no inclusion reaches", groupVersion: "example.com/v1",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"deployments.apps", "*.batch"}}, wantFailed: false,
		},
		{
			name: "a group an inclusion without a group may reach", groupVersion: "example.com/v1",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"widgets"}}, wantFailed: true,
		},
		{
			name: "an included group", groupVersion: "example.com/v1",
			filter: kbov1.ResourceFilter{IncludedResources: []string{"*.example.com"}}, wantFailed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, everything...)
			s := newStore(t)
			disco := brokenGroup{FakeDiscovery: c.disco, groupVersion: tc.groupVersion}
			spec := kbov1.ManifestsBackupSpec{ResourceFilter: tc.filter}

			result, err := Export(context.Background(), disco, c.dyn, s, prefix, Options{Spec: spec})
			if err != nil {
				t.Fatal(err)
			}
			failed := readArchive(t, s).index.Failed
			if got := len(failed) == 1 && result.Warnings == 1; got != tc.wantFailed || len(failed) > 1 {
				t.Fatalf("index.json lists the failures %+v and Export counts %d warnings; want a failure: %v",
					failed, result.Warnings, tc.wantFailed)
			}
		})
	}
}

func TestExportFailsWhenDiscoveryFails(t *testing.T) {
	c := newCluster(t, everything...)
	c.disco.PrependReactor("get", "group", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})

	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("Export = %+v, %v; want the error of the discovery", result, err)
	}
	if _, statErr := s.Stat(context.Background(), layout.DescriptorKey(prefix)); !errors.Is(statErr, store.ErrNotFound) {
		t.Fatalf("the descriptor exists after a failed export (Stat: %v)", statErr)
	}
}

func TestExportFailsWhenTheNamespacesCannotBeListed(t *testing.T) {
	c := newCluster(t, everything...)
	c.dyn.PrependReactor("list", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("namespaces is forbidden")
	})
	s := newStore(t)

	result, err := Export(context.Background(), c.disco, c.dyn, s, prefix, Options{})

	if err == nil || !strings.Contains(err.Error(), "namespaces is forbidden") {
		t.Fatalf("Export = %+v, %v; want the error of the namespace list", result, err)
	}
	if _, statErr := s.Stat(context.Background(), layout.DescriptorKey(prefix)); !errors.Is(statErr, store.ErrNotFound) {
		t.Fatalf("the descriptor exists after a failed export (Stat: %v)", statErr)
	}
}

// brokenStore is a storage that takes no data.
type brokenStore struct{ store.Store }

func (brokenStore) Put(_ context.Context, _ string, r io.Reader) (store.Object, error) {
	// Take some of the stream first, as a storage does that fails late.
	_, _ = io.CopyN(io.Discard, r, 16)
	return store.Object{}, store.ErrUnavailable
}

func TestExportFailsAndLeavesNoDescriptorWhenTheStorageFails(t *testing.T) {
	c := newCluster(t, everything...)
	s := newStore(t)
	// An earlier attempt was killed after it had stored a chunk.
	chunk := store.Join(prefix, layout.ChunkName(layout.ManifestsName, 0))
	if _, err := s.Put(context.Background(), chunk, strings.NewReader("a chunk")); err != nil {
		t.Fatal(err)
	}

	result, err := Export(context.Background(), c.disco, c.dyn, brokenStore{s}, prefix, Options{})

	if !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("Export = %+v, %v; want the error of the storage", result, err)
	}
	if result.OK || result.Message == "" {
		t.Errorf("Export returns the result %+v with its error, want a failure with a message", result)
	}
	if _, statErr := s.Stat(context.Background(), layout.DescriptorKey(prefix)); !errors.Is(statErr, store.ErrNotFound) {
		t.Fatalf("the descriptor exists after a failed export (Stat: %v)", statErr)
	}
}

func TestExportStopsWhenItsContextIsCancelled(t *testing.T) {
	c := newCluster(t, everything...)
	ctx, cancel := context.WithCancel(context.Background())
	// The export is cancelled while it reads the cluster.
	c.dyn.PrependReactor("list", "clusterroles", func(clienttesting.Action) (bool, runtime.Object, error) {
		cancel()
		return false, nil, nil
	})
	s := newStore(t)

	result, err := Export(ctx, c.disco, c.dyn, s, prefix, Options{})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Export = %+v, %v; want context.Canceled", result, err)
	}
	if _, statErr := s.Stat(context.Background(), layout.DescriptorKey(prefix)); !errors.Is(statErr, store.ErrNotFound) {
		t.Fatalf("the descriptor exists after a cancelled export (Stat: %v)", statErr)
	}
	for _, action := range c.dyn.Actions() {
		if action.GetNamespace() != "" {
			t.Fatalf("the export went on to list %s in namespace %s after it was cancelled",
				action.GetResource().Resource, action.GetNamespace())
		}
	}
}
