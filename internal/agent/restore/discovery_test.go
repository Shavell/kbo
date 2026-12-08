package restore

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	clienttesting "k8s.io/client-go/testing"

	"github.com/Shavell/kbo/internal/layout"
)

func TestAnObjectIsAppliedInTheVersionOfTheBackupWhenTheClusterServesIt(t *testing.T) {
	c := newCluster(t, nil, object("batch/v1beta1", "CronJob", "shop", "report"))
	// batch/v1 stays the preferred version; v1beta1 is served next to it.
	c.serve("batch/v1beta1", "cronjobs")

	result, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 1 || result.Warnings != 0 {
		t.Fatalf("result = %+v, want 1 object created without a warning", result)
	}
	created := c.get(schema.GroupVersionResource{Group: "batch", Version: "v1beta1", Resource: "cronjobs"}, "shop", "report")
	if created.GetAPIVersion() != "batch/v1beta1" {
		t.Fatalf("the object was sent as %s, want it as stored: batch/v1beta1", created.GetAPIVersion())
	}
}

func TestAnObjectOfAVersionTheClusterDoesNotServeIsAppliedInThePreferredOne(t *testing.T) {
	c := newCluster(t, nil,
		object("apps/v1beta1", "Deployment", "shop", "web"),
		object("apps/v1beta1", "Deployment", "shop", "api"))
	// The cluster prefers apps/v1 and also serves a newer version.
	c.serve("apps/v2alpha1", "deployments")

	result, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 2 || result.Failed != 0 {
		t.Fatalf("result = %+v, want 2 objects created", result)
	}
	if result.Warnings != 1 {
		t.Fatalf("result counts %d warnings, want 1 for the resource type whose version changed", result.Warnings)
	}
	for _, name := range []string{"web", "api"} {
		if got := c.get(gvrDeployments, "shop", name).GetAPIVersion(); got != "apps/v1" {
			t.Errorf("deployment %s was sent as %s, want apps/v1", name, got)
		}
	}
	want := layout.ReportObject{Resource: "deployments.apps", Namespace: "shop", Name: "api", Action: "created",
		Message: "applied as v1, the cluster does not serve v1beta1"}
	if got := c.report(StagePostVolumes).Objects[0]; got != want {
		t.Errorf("the report starts with %+v\nwant %+v", got, want)
	}
}

func TestAnObjectOfAResourceTheClusterDoesNotServeFails(t *testing.T) {
	c := newCluster(t, nil,
		object("example.com/v1", "Widget", "shop", "first"),
		object("v1", "ConfigMap", "shop", "settings"))
	c.stopServing("example.com/v1")

	result, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if result.Failed != 1 || result.Created != 1 {
		t.Fatalf("result = %+v, want 1 object created and 1 failed", result)
	}
	want := layout.ReportObject{Resource: "widgets.example.com", Namespace: "shop", Name: "first", Action: "failed",
		Message: "the cluster does not serve widgets.example.com"}
	if got := c.report(StagePostVolumes).Objects[0]; got != want {
		t.Fatalf("the report starts with %+v\nwant %+v", got, want)
	}
}

func TestAnAPIGroupThatCannotBeDiscoveredIsAWarning(t *testing.T) {
	c := newCluster(t, nil, object("v1", "ConfigMap", "shop", "settings"))
	c.disco.PrependReactor("get", "resource", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{
			{Group: "metrics.k8s.io", Version: "v1beta1"}: errors.New("the server is currently unable to handle the request"),
		}}
	})

	result, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes})
	if err != nil {
		t.Fatalf("one API group that is down failed the stage: %v", err)
	}
	if !result.OK || result.Created != 1 || result.Warnings != 1 {
		t.Fatalf("result = %+v, want 1 object created and 1 warning", result)
	}
}

func TestAClusterWithoutDiscoveryFailsTheStage(t *testing.T) {
	c := newCluster(t, nil, object("v1", "ConfigMap", "shop", "settings"))
	c.disco.PrependReactor("get", "group", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})

	result, err := c.run(Options{Spec: spec("shop"), Stage: StagePostVolumes})
	if err == nil {
		t.Fatalf("Run returned %+v, want an error", result)
	}
	if result.OK || len(c.dyn.Actions()) != 0 {
		t.Fatalf("result = %+v after %d requests, want a failure before anything was applied", result, len(c.dyn.Actions()))
	}
}

func TestCustomResourcesAreAppliedOnceTheirDefinitionIsServed(t *testing.T) {
	c := newCluster(t, nil,
		definitionOf("example.com", "widgets"),
		object("example.com/v1", "Widget", "shop", "first"))
	c.establishDefinitions()
	// As in a real cluster, the resource appears in discovery only after
	// its definition was created.
	c.stopServing("example.com/v1")
	c.dyn.PrependReactor("create", "customresourcedefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		c.serve("example.com/v1", "widgets")
		return false, nil, nil
	})

	result, err := c.run(Options{Spec: spec("shop")})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"namespaces shop", "customresourcedefinitions widgets.example.com", "widgets shop/first"}
	if got := c.created(); !slices.Equal(got, want) {
		t.Fatalf("the run created%s\nwant%s", joined(got), joined(want))
	}
	if result.Failed != 0 || result.Warnings != 0 {
		t.Fatalf("result = %+v, want no failure and no warning", result)
	}
}

// impatient returns a runner for the cluster that waits only moments for
// definitions, so that a test of the timeouts does not take a minute.
func impatient(t *testing.T, c *cluster, opts Options) *runner {
	t.Helper()
	opts.Restore, opts.Backup = restoreName, backupName
	r, err := newRunner(c.disco, c.dyn, c.store, srcPrefix, c.store, opts)
	if err != nil {
		t.Fatal(err)
	}
	r.establishTimeout, r.establishInterval = 50*time.Millisecond, 5*time.Millisecond
	r.discoveryTimeout, r.discoveryInterval = 50*time.Millisecond, 5*time.Millisecond
	return r
}

func TestADefinitionThatIsNotEstablishedInTimeIsAWarning(t *testing.T) {
	c := newCluster(t, nil,
		definitionOf("example.com", "widgets"),
		object("v1", "ConfigMap", "shop", "settings"),
		object("example.com/v1", "Widget", "shop", "first"))
	c.stopServing("example.com/v1")

	result, err := impatient(t, c, Options{Spec: spec("shop"), Stage: StageAll}).run(context.Background())
	if err != nil {
		t.Fatalf("a definition that is not established failed the stage: %v", err)
	}
	if result.Warnings != 1 {
		t.Fatalf("result counts %d warnings, want 1 for the definition", result.Warnings)
	}
	if result.Created != 3 || result.Failed != 1 {
		t.Fatalf("result = %+v, want the namespace, the definition and the config map created and the custom resource failed", result)
	}
}

func TestAnEstablishedDefinitionThatDiscoveryDoesNotListInTimeIsAWarning(t *testing.T) {
	c := newCluster(t, nil,
		definitionOf("example.com", "widgets"),
		object("example.com/v1", "Widget", "shop", "first"))
	c.establishDefinitions()
	c.stopServing("example.com/v1")

	result, err := impatient(t, c, Options{Spec: spec("shop"), Stage: StageAll}).run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Warnings != 1 || result.Failed != 1 {
		t.Fatalf("result = %+v, want 1 warning for the resource and its object failed", result)
	}
	if message := c.report(StageAll).Objects[0].Message; message != "the cluster does not serve widgets.example.com" {
		t.Fatalf("the custom resource failed with %q, want the missing resource named", message)
	}
}

func TestTheWaitForADefinitionEndsWhenTheRunIsCancelled(t *testing.T) {
	c := newCluster(t, nil, definitionOf("example.com", "widgets"), object("example.com/v1", "Widget", "shop", "first"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.dyn.PrependReactor("get", "customresourcedefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		cancel()
		return false, nil, nil
	})

	started := time.Now()
	result, err := Run(ctx, c.disco, c.dyn, c.store, srcPrefix, c.store,
		Options{Restore: restoreName, Backup: backupName, Spec: spec("shop"), Stage: StageAll})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v, want the cancellation", err)
	}
	if waited := time.Since(started); waited > 10*time.Second {
		t.Fatalf("the cancelled run took %v, want it to end at once", waited)
	}
	if result.OK || result.Created != 2 {
		t.Fatalf("result = %+v, want a failed run that created the namespace and the definition", result)
	}
}

func TestThePreferredVersionOfAResourceIsTheFirstTheClusterServesItIn(t *testing.T) {
	c := newCluster(t, nil)
	// A resource that only exists in the second version of its group.
	c.serve("example.com/v2", "widgets", "sprockets")
	r := &resolver{disco: c.disco}
	if _, err := r.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		resource, version string
		want              string
	}{
		{"widgets", "v1", "v1"},
		{"widgets", "v2", "v2"},
		{"widgets", "v1alpha1", "v1"},
		{"sprockets", "v1", "v2"},
		{"sprockets", "v2", "v2"},
	}
	for _, tt := range tests {
		gvr, err := r.resolve("example.com", tt.version, tt.resource)
		if err != nil {
			t.Errorf("resolve(%s in %s): %v", tt.resource, tt.version, err)
			continue
		}
		if gvr.Version != tt.want || gvr.Group != "example.com" || gvr.Resource != tt.resource {
			t.Errorf("%s of the version %s resolves to %v, want the version %s", tt.resource, tt.version, gvr, tt.want)
		}
	}
	if _, err := r.resolve("example.com", "v1", "gizmos"); err == nil || err.Error() != "the cluster does not serve gizmos.example.com" {
		t.Errorf("a resource that is not served resolves with the error %v, want it named", err)
	}
	if _, err := r.resolve("", "v1", "gizmos"); err == nil || err.Error() != "the cluster does not serve gizmos" {
		t.Errorf("a core resource that is not served resolves with the error %v, want it named without a group", err)
	}
}
