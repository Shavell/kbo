package controller

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
)

// selectiveLimitsFixture runs the volumes of a selective Restore with a
// bandwidth limit against a fake cluster and a fake storage.
type selectiveLimitsFixture struct {
	t       *testing.T
	c       client.Client
	r       *RestoreReconciler
	restore *kbov1.Restore
	backup  *kbov1.Backup
	access  *storageAccess
}

func newSelectiveLimitsFixture(t *testing.T, restore *kbov1.Restore, backup *kbov1.Backup, claims ...string) *selectiveLimitsFixture {
	t.Helper()
	gw := fakeGateway{newFakeStore(t)}
	var objects []client.Object
	for _, c := range claims {
		namespace, name, _ := strings.Cut(c, "/")
		objects = append(objects, claimObj(namespace, name))
	}
	for _, v := range backup.Status.Volumes.Items {
		if v.Phase == kbov1.ComponentCompleted {
			storeVolumeCopy(t, gw, v.Namespace, v.Name)
		}
	}
	c := fake.NewClientBuilder().WithScheme(hookScheme(t)).WithObjects(objects...).Build()
	f := &selectiveLimitsFixture{
		t: t, c: c, restore: restore, backup: backup,
		r: &RestoreReconciler{Client: c, Reader: c, Scheme: c.Scheme(),
			Config: &Config{Namespace: "kbo-system", Image: "kbo:test", Now: func() time.Time { return testNow }},
			Open:   func(context.Context, string) (gatewayClient, error) { return gw, nil }},
		access: &storageAccess{url: "https://gateway", ca: []byte("cert"), key: make([]byte, gateway.KeySize)},
	}
	if refuse := f.r.start(restore, backup); refuse != "" {
		t.Fatalf("start refused: %s", refuse)
	}
	return f
}

// stepVolumes reads the volume Jobs that finished and starts waiting ones.
func (f *selectiveLimitsFixture) stepVolumes() {
	f.t.Helper()
	if err := f.r.stepVolumes(context.Background(), f.restore, f.backup, f.access, testNow.Add(time.Hour), false); err != nil {
		f.t.Fatal(err)
	}
}

// volumeJob returns the Job that restores into namespace/claim.
func (f *selectiveLimitsFixture) volumeJob(namespace, claim string) *batchv1.Job {
	f.t.Helper()
	var job batchv1.Job
	key := types.NamespacedName{Namespace: namespace, Name: jobName(RoleVolumeRestore, string(f.restore.UID), namespace, claim)}
	if err := f.c.Get(context.Background(), key, &job); err != nil {
		f.t.Fatalf("the Job of %s/%s: %v", namespace, claim, err)
	}
	return &job
}

// finishVolume replaces the Job of namespace/claim with one that completed.
func (f *selectiveLimitsFixture) finishVolume(namespace, claim string) {
	f.t.Helper()
	name := jobName(RoleVolumeRestore, string(f.restore.UID), namespace, claim)
	if err := f.c.Delete(context.Background(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}); err != nil {
		f.t.Fatal(err)
	}
	job, pod := finishedJob(namespace, name, `{"ok":true,"files":1,"bytes":1}`)
	for _, obj := range []client.Object{job, pod} {
		if err := f.c.Create(context.Background(), obj); err != nil {
			f.t.Fatal(err)
		}
	}
}

// phases describes the planned volumes as "<namespace>/<claim> <phase>".
func (f *selectiveLimitsFixture) phases() string {
	var out []string
	for _, it := range f.restore.Status.Volumes.Items {
		out = append(out, it.Namespace+"/"+it.Name+" "+string(it.Phase))
	}
	return strings.Join(out, "; ")
}

// checkLimits fails unless the Job carries the share, as the annotation and
// in the environment, and the run's priority class and volume resources.
func (f *selectiveLimitsFixture) checkLimits(job *batchv1.Job, share string) {
	f.t.Helper()
	pod := job.Spec.Template.Spec
	if got := job.Annotations[kbov1.AnnotationBandwidth]; got != share {
		f.t.Errorf("%s: bandwidth %q, want %q", job.Name, got, share)
	}
	if got, want := envOf(job, EnvBandwidth), bandwidthEnv(share); got != want {
		f.t.Errorf("%s: %s=%q, want %q", job.Name, EnvBandwidth, got, want)
	}
	if pod.PriorityClassName != f.restore.Spec.PriorityClassName {
		f.t.Errorf("%s: priority class %q, want %q", job.Name, pod.PriorityClassName, f.restore.Spec.PriorityClassName)
	}
	if want := f.restore.Spec.Volumes.Resources; want != nil && !equality.Semantic.DeepEqual(pod.Containers[0].Resources, *want) {
		f.t.Errorf("%s: resources %+v, want %+v", job.Name, pod.Containers[0].Resources, *want)
	}
}

// bandwidthEnv is the value of EnvBandwidth for a share such as "6Mi".
func bandwidthEnv(share string) string { return strconv.FormatInt(quantity(share).Value(), 10) }

// A selective restore with a bandwidth limit: the items that cannot be
// restored (a failed copy, a claim the backup lacks, a namespace the filter
// leaves out) are finished when the run is planned and take no share, so
// the volumes that are restored split the limit among themselves. Each
// volume Job carries the paths and the target directory of its item next
// to its share, the run's priority class and the volume resources.
func TestASelectiveRestoreSplitsItsLimitAmongTheVolumesItRestores(t *testing.T) {
	parallelism := int32(2)
	restore := &kbov1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "uid-r"}, Spec: kbov1.RestoreSpec{
		BackupRef:         kbov1.BackupReference{Name: "b"},
		NamespaceFilter:   kbov1.NamespaceFilter{ExcludedNamespaces: []string{"db"}},
		Bandwidth:         quantity("12Mi"),
		PriorityClassName: "kbo-low",
		Manifests:         kbov1.ManifestsRestoreSpec{Enabled: new(false)},
		Volumes: kbov1.VolumesRestoreSpec{Parallelism: &parallelism, Resources: resourcesOf("300m", "512Mi"), Items: []kbov1.VolumeRestoreItem{
			{Namespace: "shop", Claim: "data", Paths: []kbov1.VolumePath{"db/a", "conf/"}},
			{Namespace: "shop", Claim: "data", TargetClaim: "compare", TargetPath: "restored"},
			{Namespace: "shop", Claim: "cache"},
			{Namespace: "shop", Claim: "logs"}, // its copy failed
			{Namespace: "shop", Claim: "gone"}, // not in the backup
			{Namespace: "db", Claim: "data"},   // left out by the filter
		}},
	}}
	backup := backupWithVolumes("shop/data=Completed", "shop/logs=Failed", "shop/cache=Completed", "db/data=Completed")
	f := newSelectiveLimitsFixture(t, restore, backup, "shop/data", "shop/compare", "shop/cache")
	if got, want := f.phases(), "db/data Skipped; shop/cache Pending; shop/compare Pending; shop/data Pending; shop/gone Failed; shop/logs Failed"; got != want {
		t.Fatalf("planned %q, want %q", got, want)
	}
	if got := restoreVolumeAgents(restore); got != 2 {
		t.Fatalf("%d volume agents at the start, want 2: three volumes to restore, two at a time", got)
	}

	// Two volumes start, a half of the limit each.
	f.stepVolumes()
	cache, compare := f.volumeJob("shop", "cache"), f.volumeJob("shop", "compare")
	f.checkLimits(cache, "6Mi")
	f.checkLimits(compare, "6Mi")
	if envOf(cache, EnvPaths) != "" || envOf(cache, EnvTargetPath) != "" {
		t.Errorf("the whole volume cache has %s=%q %s=%q", EnvPaths, envOf(cache, EnvPaths), EnvTargetPath, envOf(cache, EnvTargetPath))
	}
	if envOf(compare, EnvPaths) != "" || envOf(compare, EnvTargetPath) != "restored" || envOf(compare, EnvClaim) != "compare" {
		t.Errorf("compare: %s=%q %s=%q %s=%q", EnvPaths, envOf(compare, EnvPaths), EnvTargetPath, envOf(compare, EnvTargetPath), EnvClaim, envOf(compare, EnvClaim))
	}
	var jobs batchv1.JobList
	if err := f.c.List(context.Background(), &jobs); err != nil || len(jobs.Items) != 2 {
		t.Fatalf("%d jobs (%v), want 2: the parallelism is 2", len(jobs.Items), err)
	}

	// Both end: the last volume is the only one left and gets the whole
	// limit. Had the items that were finished at the start counted, it
	// would get a half.
	f.finishVolume("shop", "cache")
	f.finishVolume("shop", "compare")
	f.stepVolumes()
	data := f.volumeJob("shop", "data")
	f.checkLimits(data, "12Mi")
	var paths []string
	if err := json.Unmarshal([]byte(envOf(data, EnvPaths)), &paths); err != nil || strings.Join(paths, ",") != "db/a,conf/" {
		t.Errorf("data: %s=%q", EnvPaths, envOf(data, EnvPaths))
	}
	if got, want := f.phases(), "db/data Skipped; shop/cache Completed; shop/compare Completed; shop/data InProgress; shop/gone Failed; shop/logs Failed"; got != want {
		t.Errorf("volumes %q, want %q", got, want)
	}
}

// A restore of named objects with a limit: the object restore runs alone
// with the whole limit and the named objects in its spec; then only the
// volumes of the named claims are restored, and they split the limit
// among themselves, not among every volume of the backup.
func TestARestoreOfNamedObjectsSplitsItsLimitAmongTheNamedClaims(t *testing.T) {
	restore := &kbov1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "uid-r"}, Spec: kbov1.RestoreSpec{
		BackupRef: kbov1.BackupReference{Name: "b"},
		Bandwidth: quantity("8Mi"),
		Manifests: kbov1.ManifestsRestoreSpec{
			Resources: resourcesOf("250m", "1Gi"),
			IncludedObjects: []kbov1.ObjectReference{
				{Kind: "PersistentVolumeClaim", Namespace: "shop", Name: "data"},
				{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "web"},
			},
		},
	}}
	backup := backupWithVolumes("shop/data=Completed", "shop/cache=Completed", "shop/logs=Completed")
	backup.Status.Manifests = &kbov1.ManifestsBackupStatus{Phase: kbov1.ComponentCompleted}
	f := newSelectiveLimitsFixture(t, restore, backup, "shop/data", "shop/cache", "shop/logs")
	if got := f.phases(); got != "shop/data Pending" {
		t.Fatalf("planned %q, want only the named claim", got)
	}

	ctx := context.Background()
	if err := f.r.stepManifests(ctx, restore, backup, f.access, testNow.Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}
	var job batchv1.Job
	key := client.ObjectKey{Namespace: "kbo-system", Name: jobName(RoleManifestsRestore, "uid-r", StagePreVolumes)}
	if err := f.c.Get(ctx, key, &job); err != nil {
		t.Fatal(err)
	}
	if got := job.Annotations[kbov1.AnnotationBandwidth]; got != "8Mi" || envOf(&job, EnvBandwidth) != "8388608" {
		t.Errorf("object restore: bandwidth %q, %s=%q; want the whole limit", got, EnvBandwidth, envOf(&job, EnvBandwidth))
	}
	if !equality.Semantic.DeepEqual(job.Spec.Template.Spec.Containers[0].Resources, *restore.Spec.Manifests.Resources) {
		t.Errorf("object restore: resources %+v", job.Spec.Template.Spec.Containers[0].Resources)
	}
	var spec kbov1.RestoreSpec
	if err := json.Unmarshal([]byte(envOf(&job, EnvSpec)), &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.Manifests.IncludedObjects) != 2 || kbov1.BytesPerSecond(spec.Bandwidth) != 8<<20 {
		t.Errorf("the object restore's spec names %v with a bandwidth of %v", spec.Manifests.IncludedObjects, spec.Bandwidth)
	}

	// The pre-volumes stage is done: the one named claim is restored with
	// the whole limit.
	restore.Status.Manifests.Stage = StageVolumes
	f.stepVolumes()
	f.checkLimits(f.volumeJob("shop", "data"), "8Mi")
	var jobs batchv1.JobList
	if err := f.c.List(ctx, &jobs, client.InNamespace("shop")); err != nil || len(jobs.Items) != 1 {
		t.Fatalf("%d volume jobs (%v), want 1", len(jobs.Items), err)
	}
}
