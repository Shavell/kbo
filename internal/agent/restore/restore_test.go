package restore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// definitionOf returns the CustomResourceDefinition of a resource.
func definitionOf(group, plural string) map[string]any {
	obj := object("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", plural+"."+group)
	obj["spec"] = map[string]any{"group": group, "names": map[string]any{"plural": plural}}
	return obj
}

// volumeOf returns a PersistentVolume bound to a claim.
func volumeOf(name, claimNamespace, claim string) map[string]any {
	obj := object("v1", "PersistentVolume", "", name)
	obj["spec"] = map[string]any{"claimRef": map[string]any{"namespace": claimNamespace, "name": claim}}
	return obj
}

// everyKind returns one object of every group of the restore order, all
// of the namespace "shop" or cluster-scoped.
func everyKind() []map[string]any {
	const rbac = "rbac.authorization.k8s.io/v1"
	return []map[string]any{
		object("v1", "Namespace", "", "shop"),
		definitionOf("example.com", "widgets"),
		object("storage.k8s.io/v1", "StorageClass", "", "fast"),
		volumeOf("archive", "shop", "data"),
		object("v1", "PersistentVolumeClaim", "shop", "data"),
		object("v1", "ServiceAccount", "shop", "app"),
		object("v1", "Secret", "shop", "credentials"),
		object("v1", "ConfigMap", "shop", "settings"),
		object("v1", "LimitRange", "shop", "limits"),
		object("v1", "ResourceQuota", "shop", "quota"),
		object("scheduling.k8s.io/v1", "PriorityClass", "", "high"),
		object(rbac, "ClusterRole", "", "reader"),
		object(rbac, "ClusterRoleBinding", "", "readers"),
		object(rbac, "Role", "shop", "editor"),
		object(rbac, "RoleBinding", "shop", "editors"),
		object("v1", "Service", "shop", "web"),
		object("networking.k8s.io/v1", "IngressClass", "", "public"),
		object("networking.k8s.io/v1", "Ingress", "shop", "web"),
		object("example.com/v1", "Widget", "shop", "first"),
		object("apps/v1", "Deployment", "shop", "web"),
		object("apps/v1", "StatefulSet", "shop", "db"),
		object("batch/v1", "CronJob", "shop", "report"),
		object("admissionregistration.k8s.io/v1", "ValidatingWebhookConfiguration", "", "policy"),
		object("apiregistration.k8s.io/v1", "APIService", "", "v1.example.com"),
	}
}

// restoreEverything selects the namespace "shop" and every cluster-scoped
// object.
func restoreEverything() kbov1.RestoreSpec {
	s := spec("shop")
	s.Manifests.ClusterResources = kbov1.ClusterResourcesAll
	return s
}

// The order in which the objects of everyKind are applied. Inside a group
// of the order it is the order of the archive: by path.
var (
	preVolumesOrder = []string{
		"namespaces shop",
		"customresourcedefinitions widgets.example.com",
		"storageclasses fast",
		"persistentvolumes archive",
		"persistentvolumeclaims shop/data",
	}
	postVolumesOrder = []string{
		"serviceaccounts shop/app",
		"secrets shop/credentials",
		"configmaps shop/settings",
		"limitranges shop/limits",
		"resourcequotas shop/quota",
		"priorityclasses high",
		"clusterrolebindings readers",
		"clusterroles reader",
		"rolebindings shop/editors",
		"roles shop/editor",
		"services shop/web",
		"ingressclasses public",
		"widgets shop/first",
		"ingresses shop/web",
		"deployments shop/web",
		"statefulsets shop/db",
		"cronjobs shop/report",
		"validatingwebhookconfigurations policy",
		"apiservices v1.example.com",
	}
)

func TestStageAllAppliesObjectsInDependencyOrder(t *testing.T) {
	c := newCluster(t, nil, everyKind()...)
	c.establishDefinitions()

	result, err := c.run(Options{Spec: restoreEverything(), Stage: StageAll})
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(preVolumesOrder), postVolumesOrder...)
	if got := c.created(); !slices.Equal(got, want) {
		t.Fatalf("objects were created in the order%s\nwant%s", joined(got), joined(want))
	}
	if !result.OK || int(result.Created) != len(want) || result.Failed != 0 || result.Warnings != 0 {
		t.Fatalf("result = %+v, want %d objects created and nothing else", result, len(want))
	}
}

func TestPreVolumesStageAppliesOnlyWhatVolumesNeed(t *testing.T) {
	c := newCluster(t, nil, everyKind()...)
	c.establishDefinitions()

	result, err := c.run(Options{Spec: restoreEverything(), Stage: StagePreVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.created(); !slices.Equal(got, preVolumesOrder) {
		t.Fatalf("the stage created%s\nwant%s", joined(got), joined(preVolumesOrder))
	}
	if int(result.Created) != len(preVolumesOrder) {
		t.Fatalf("result counts %d created objects, want %d", result.Created, len(preVolumesOrder))
	}
}

func TestPostVolumesStageAppliesEverythingElse(t *testing.T) {
	c := newCluster(t, nil, everyKind()...)

	result, err := c.run(Options{Spec: restoreEverything(), Stage: StagePostVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.created(); !slices.Equal(got, postVolumesOrder) {
		t.Fatalf("the stage created%s\nwant%s", joined(got), joined(postVolumesOrder))
	}
	if int(result.Created) != len(postVolumesOrder) {
		t.Fatalf("result counts %d created objects, want %d", result.Created, len(postVolumesOrder))
	}
}

func TestObjectsAreCreatedWithTheFieldManagerOfTheOperator(t *testing.T) {
	c := newCluster(t, nil, object("v1", "Namespace", "", "shop"), object("v1", "ConfigMap", "shop", "settings"))

	if _, err := c.run(Options{Spec: spec("shop")}); err != nil {
		t.Fatal(err)
	}
	actions := c.dyn.Actions()
	if len(actions) != 2 {
		t.Fatalf("the cluster received %d requests, want 2 creates", len(actions))
	}
	for _, action := range actions {
		create := action.(clienttesting.CreateActionImpl)
		if create.CreateOptions.FieldManager != "kbo" {
			t.Errorf("%s was created with the field manager %q, want kbo", action.GetResource().Resource, create.CreateOptions.FieldManager)
		}
	}
}

func TestAnExistingObjectIsSkippedByDefault(t *testing.T) {
	existing := object("v1", "ConfigMap", "shop", "settings")
	existing["data"] = map[string]any{"colour": "red"}
	backedUp := object("v1", "ConfigMap", "shop", "settings")
	backedUp["data"] = map[string]any{"colour": "blue"}
	c := newCluster(t, []map[string]any{existing}, object("v1", "Namespace", "", "shop"), backedUp)

	result, err := c.run(Options{Spec: spec("shop")})
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 1 || result.SkippedObjects != 1 || result.Updated != 0 || result.Failed != 0 {
		t.Fatalf("result = %+v, want the namespace created and the config map skipped", result)
	}
	colour, _, _ := unstructured.NestedString(c.get(gvrConfigMaps, "shop", "settings").Object, "data", "colour")
	if colour != "red" {
		t.Fatalf("the existing config map now holds %q, want it untouched", colour)
	}
	for _, action := range c.dyn.Actions() {
		if action.GetVerb() == "patch" {
			t.Fatalf("an existing object was patched although the policy is Skip: %v", action)
		}
	}
}

func TestAnExistingObjectIsAppliedOverWithThePolicyUpdate(t *testing.T) {
	existing := object("v1", "ConfigMap", "shop", "settings")
	existing["data"] = map[string]any{"colour": "red"}
	backedUp := object("v1", "ConfigMap", "shop", "settings")
	backedUp["data"] = map[string]any{"colour": "blue"}
	c := newCluster(t, []map[string]any{existing}, backedUp)
	// The fake cluster cannot merge an apply patch into an object without
	// a schema; accepting the patch is all this test needs from it.
	var applied []clienttesting.PatchActionImpl
	c.dyn.PrependReactor("patch", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		applied = append(applied, action.(clienttesting.PatchActionImpl))
		return true, &unstructured.Unstructured{Object: object("v1", "ConfigMap", "shop", "settings")}, nil
	})

	s := spec("shop")
	s.Manifests.ExistingResourcePolicy = kbov1.ExistingResourceUpdate
	result, err := c.run(Options{Spec: s, Stage: StagePostVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if result.Updated != 1 || result.Created != 0 || result.SkippedObjects != 0 || result.Failed != 0 {
		t.Fatalf("result = %+v, want one object updated", result)
	}
	if len(applied) != 1 {
		t.Fatalf("the cluster received %d patches, want 1", len(applied))
	}
	patch := applied[0]
	if patch.GetPatchType() != types.ApplyPatchType || patch.GetName() != "settings" || patch.GetNamespace() != "shop" {
		t.Fatalf("the patch is %s for %s/%s, want a server-side apply for shop/settings", patch.GetPatchType(), patch.GetNamespace(), patch.GetName())
	}
	if patch.PatchOptions.FieldManager != "kbo" || patch.PatchOptions.Force == nil || !*patch.PatchOptions.Force {
		t.Fatalf("the apply used the options %+v, want the field manager kbo and force", patch.PatchOptions)
	}
	if !strings.Contains(string(patch.GetPatch()), `"colour":"blue"`) {
		t.Fatalf("the apply does not carry the backed-up object: %s", patch.GetPatch())
	}
}

func TestAFailedApplyOfAnExistingObjectIsCountedAsFailed(t *testing.T) {
	c := newCluster(t, []map[string]any{object("v1", "ConfigMap", "shop", "settings")}, object("v1", "ConfigMap", "shop", "settings"))
	c.dyn.PrependReactor("patch", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, "settings", errors.New("the object changed"))
	})

	s := spec("shop")
	s.Manifests.ExistingResourcePolicy = kbov1.ExistingResourceUpdate
	result, err := c.run(Options{Spec: s, Stage: StagePostVolumes})
	if err != nil {
		t.Fatal(err)
	}
	if result.Failed != 1 || result.Updated != 0 {
		t.Fatalf("result = %+v, want one failed object", result)
	}
}

func TestARefusedObjectIsCountedAndTheRunGoesOn(t *testing.T) {
	c := newCluster(t, nil,
		object("v1", "Namespace", "", "shop"),
		object("v1", "Secret", "shop", "credentials"),
		object("v1", "ConfigMap", "shop", "settings"),
		object("apps/v1", "Deployment", "shop", "web"))
	c.dyn.PrependReactor("create", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "credentials", errors.New("no secrets today"))
	})

	result, err := c.run(Options{Spec: spec("shop")})
	if err != nil {
		t.Fatalf("a refused object failed the stage: %v", err)
	}
	if !result.OK || result.Failed != 1 || result.Created != 3 {
		t.Fatalf("result = %+v, want the stage done with 3 objects created and 1 failed", result)
	}
	wantMessage := `1 of 4 objects failed; the first: secrets shop/credentials: secrets "credentials" is forbidden: no secrets today`
	if result.Message != wantMessage {
		t.Fatalf("result message = %q\nwant %q", result.Message, wantMessage)
	}
	report := c.report(StageAll)
	if len(report.Objects) != 4 {
		t.Fatalf("the report lists %d objects, want 4", len(report.Objects))
	}
	want := layout.ReportObject{Resource: "secrets", Namespace: "shop", Name: "credentials", Action: "failed",
		Message: `secrets "credentials" is forbidden: no secrets today`}
	if report.Objects[0] != want {
		t.Fatalf("the report starts with %+v\nwant the failure %+v", report.Objects[0], want)
	}
}

func TestTheReportListsEveryOutcomeFailuresFirst(t *testing.T) {
	existing := []map[string]any{
		object("v1", "ConfigMap", "shop", "kept"),
		object("v1", "Namespace", "", "shop"),
	}
	c := newCluster(t, existing,
		object("v1", "Namespace", "", "shop"),
		object("v1", "ConfigMap", "shop", "kept"),
		object("v1", "ConfigMap", "shop", "new"),
		object("v1", "Secret", "shop", "refused"))
	c.dyn.PrependReactor("create", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewBadRequest("not like this")
	})

	if _, err := c.run(Options{Spec: spec("shop"), Stage: StageAll}); err != nil {
		t.Fatal(err)
	}
	got := c.report(StageAll)
	if got.FormatVersion != layout.BaseFormatVersion || got.Restore != restoreName || got.Stage != "all" || got.Backup != backupName {
		t.Fatalf("the report is of format %d, restore %q, stage %q, backup %q; want %d, %q, all, %q",
			got.FormatVersion, got.Restore, got.Stage, got.Backup, layout.BaseFormatVersion, restoreName, backupName)
	}
	if got.Created != 1 || got.Updated != 0 || got.Skipped != 2 || got.Failed != 1 {
		t.Fatalf("the report counts %d created, %d updated, %d skipped, %d failed; want 1, 0, 2, 1", got.Created, got.Updated, got.Skipped, got.Failed)
	}
	want := []layout.ReportObject{
		{Resource: "secrets", Namespace: "shop", Name: "refused", Action: "failed", Message: "not like this"},
		{Resource: "configmaps", Namespace: "shop", Name: "new", Action: "created"},
		{Resource: "namespaces", Name: "shop", Action: "skipped", Message: "already exists"},
		{Resource: "configmaps", Namespace: "shop", Name: "kept", Action: "skipped", Message: "already exists"},
	}
	if !slices.Equal(got.Objects, want) {
		t.Fatalf("the report lists %+v\nwant %+v", got.Objects, want)
	}
}

func TestEveryStageWritesItsOwnReport(t *testing.T) {
	c := newCluster(t, nil, object("v1", "Namespace", "", "shop"), object("v1", "ConfigMap", "shop", "settings"))

	for _, stage := range []Stage{StagePreVolumes, StagePostVolumes} {
		if _, err := c.run(Options{Spec: spec("shop"), Stage: stage}); err != nil {
			t.Fatal(err)
		}
	}
	if report := c.report(StagePreVolumes); report.Stage != "pre-volumes" || len(report.Objects) != 1 || report.Objects[0].Resource != "namespaces" {
		t.Errorf("the report of pre-volumes is %+v, want the namespace only", report)
	}
	if report := c.report(StagePostVolumes); report.Stage != "post-volumes" || len(report.Objects) != 1 || report.Objects[0].Resource != "configmaps" {
		t.Errorf("the report of post-volumes is %+v, want the config map only", report)
	}
}

func TestAReportListsAtMostItsLimitOfObjects(t *testing.T) {
	var o outcomes
	for range layout.MaxReportObjects + 5 {
		o.add(layout.ReportObject{Resource: "configmaps", Name: "c", Action: actionCreated})
	}
	for range 3 {
		o.add(layout.ReportObject{Resource: "secrets", Name: "s", Action: actionFailed})
	}

	listed := o.listed()
	if len(listed) != layout.MaxReportObjects {
		t.Fatalf("the report lists %d objects, want the limit of %d", len(listed), layout.MaxReportObjects)
	}
	if listed[0].Action != actionFailed || listed[2].Action != actionFailed || listed[3].Action != actionCreated {
		t.Fatalf("the report does not start with the 3 failures: %+v", listed[:4])
	}
	if o.counts[actionCreated] != layout.MaxReportObjects+5 {
		t.Fatalf("%d created objects were counted, want all %d", o.counts[actionCreated], layout.MaxReportObjects+5)
	}
}

func TestAReportThatCannotBeWrittenIsAWarning(t *testing.T) {
	c := newCluster(t, nil, object("v1", "Namespace", "", "shop"))

	result, err := Run(context.Background(), c.disco, c.dyn, c.store, srcPrefix, store.ReadOnly(c.store),
		Options{Restore: restoreName, Backup: backupName, Spec: spec("shop"), Stage: StageAll})
	if err != nil {
		t.Fatalf("a report that cannot be written failed the stage: %v", err)
	}
	if !result.OK || result.Created != 1 || result.Warnings != 1 {
		t.Fatalf("result = %+v, want the stage done with 1 object created and 1 warning", result)
	}
	// The warning says why, for the status of the Restore.
	if want := "the report could not be written: the storage is read-only"; result.Message != want {
		t.Fatalf("message = %q, want %q", result.Message, want)
	}
}

// A stage with failed objects and a report that cannot be written says
// both.
func TestAReportThatCannotBeWrittenAfterFailures(t *testing.T) {
	broken := object("v1", "ConfigMap", "shop", "broken")
	c := newCluster(t, nil, object("v1", "Namespace", "", "shop"), broken)
	c.dyn.PrependReactor("create", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("admission webhook denied the request")
	})

	result, err := Run(context.Background(), c.disco, c.dyn, c.store, srcPrefix, store.ReadOnly(c.store),
		Options{Restore: restoreName, Backup: backupName, Spec: spec("shop"), Stage: StageAll})
	if err != nil {
		t.Fatal(err)
	}
	if result.Failed != 1 || !strings.HasPrefix(result.Message, "1 of 2 objects failed; the first: configmaps shop/broken") ||
		!strings.HasSuffix(result.Message, "; the report could not be written: the storage is read-only") {
		t.Fatalf("result = %+v, want the failure and the report in its message", result)
	}
}

func TestACancelledRunReturnsAnErrorAndReportsWhatItDid(t *testing.T) {
	c := newCluster(t, nil,
		object("v1", "Namespace", "", "shop"),
		object("v1", "ConfigMap", "shop", "first"),
		object("v1", "ConfigMap", "shop", "second"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.dyn.PrependReactor("create", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		cancel()
		return false, nil, nil
	})

	result, err := Run(ctx, c.disco, c.dyn, c.store, srcPrefix, c.store,
		Options{Restore: restoreName, Backup: backupName, Spec: spec("shop"), Stage: StageAll})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v, want the cancellation", err)
	}
	if result.OK || result.Created != 2 || result.Failed != 0 {
		t.Fatalf("result = %+v, want a failed run that created 2 objects before it was cancelled", result)
	}
	if report := c.report(StageAll); report.Created != 2 || len(report.Objects) != 2 {
		t.Fatalf("the report of the cancelled run is %+v, want the 2 objects it created", report)
	}
}

func TestRunRefusesOptionsItCannotWorkWith(t *testing.T) {
	invalidSelector := spec("shop")
	invalidSelector.Manifests.LabelSelector = &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Resembles", Values: []string{"web"}}},
	}
	tests := []struct {
		name string
		opts Options
	}{
		{"an unknown stage", Options{Restore: restoreName, Stage: "between-volumes"}},
		{"no stage", Options{Restore: restoreName}},
		{"no restore name", Options{Stage: StageAll}},
		{"a label selector that is not valid", Options{Restore: restoreName, Stage: StageAll, Spec: invalidSelector}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(t, nil, object("v1", "Namespace", "", "shop"))
			result, err := Run(context.Background(), c.disco, c.dyn, c.store, srcPrefix, c.store, tt.opts)
			if err == nil {
				t.Fatalf("Run accepted the options and returned %+v", result)
			}
			if result.OK || result.Message == "" {
				t.Fatalf("result = %+v, want a failure with a message", result)
			}
			if len(c.dyn.Actions()) != 0 {
				t.Fatalf("the cluster was touched: %v", c.dyn.Actions())
			}
		})
	}
}
