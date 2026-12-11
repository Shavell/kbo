package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/layout"
)

// backupWithVolumes is a completed Backup with the copies given as
// "<namespace>/<claim>=<phase>".
func backupWithVolumes(copies ...string) *kbov1.Backup {
	b := &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "b"},
		Spec:       kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: "s3"}},
		Status:     kbov1.BackupStatus{Phase: kbov1.BackupCompleted, Volumes: &kbov1.VolumesBackupStatus{}},
	}
	for _, c := range copies {
		volume, phase, _ := strings.Cut(c, "=")
		namespace, claim, _ := strings.Cut(volume, "/")
		b.Status.Volumes.Items = append(b.Status.Volumes.Items, kbov1.VolumeBackupStatus{Namespace: namespace, Name: claim, Phase: kbov1.ComponentPhase(phase)})
	}
	return b
}

// planned describes planned volumes as "<namespace>/<claim> <phase> <source>".
func planned(items []kbov1.VolumeRestoreStatus) []string {
	var out []string
	for _, it := range items {
		s := it.Namespace + "/" + it.Name + " " + string(it.Phase)
		if it.SourceNamespace != "" || it.SourceClaim != "" {
			s += " from " + firstNonEmpty(it.SourceNamespace, it.Namespace) + "/" + firstNonEmpty(it.SourceClaim, it.Name)
		}
		out = append(out, s)
	}
	return out
}

func TestPlanVolumesOfASelectiveRestore(t *testing.T) {
	backup := backupWithVolumes("shop/data=Completed", "shop/logs=Failed", "shop/cache=Completed", "db/data=Completed", "kube-system/registry=Completed")
	r := &RestoreReconciler{Config: &Config{Namespace: "kbo-system"}}
	for _, tc := range []struct {
		name   string
		spec   kbov1.RestoreSpec
		want   []string
		refuse string
	}{
		{"every volume of the selected namespaces", kbov1.RestoreSpec{}, []string{"db/data Pending", "shop/cache Pending", "shop/data Pending"}, ""},
		{"items: some paths, another claim, a failed copy, a missing claim, a filtered namespace", kbov1.RestoreSpec{
			NamespaceFilter:  kbov1.NamespaceFilter{ExcludedNamespaces: []string{"db"}},
			NamespaceMapping: map[string]string{"shop": "shop2"},
			Volumes: kbov1.VolumesRestoreSpec{Items: []kbov1.VolumeRestoreItem{
				{Namespace: "shop", Claim: "data", Paths: []kbov1.VolumePath{"a"}},
				{Namespace: "shop", Claim: "data", TargetClaim: "compare", TargetPath: "restored"},
				{Namespace: "shop", Claim: "logs"},
				{Namespace: "shop", Claim: "gone"},
				{Namespace: "db", Claim: "data"},
			}},
		}, []string{"db/data Skipped", "shop2/compare Pending from shop/data", "shop2/data Pending from shop/data", "shop2/gone Failed from shop/gone", "shop2/logs Failed from shop/logs"}, ""},
		{"an item names a system namespace", kbov1.RestoreSpec{
			Volumes: kbov1.VolumesRestoreSpec{Items: []kbov1.VolumeRestoreItem{{Namespace: "kube-system", Claim: "registry"}}},
		}, []string{"kube-system/registry Pending"}, ""},
		{"named objects restore the volumes of named claims", kbov1.RestoreSpec{
			Manifests: kbov1.ManifestsRestoreSpec{IncludedObjects: []kbov1.ObjectReference{
				{Kind: "persistentvolumeclaim", Namespace: "shop", Name: "data"},
				{Kind: "Deployment", Group: "apps", Namespace: "shop", Name: "cache"},
				{Kind: "PersistentVolumeClaim", Group: "example.com", Namespace: "db", Name: "data"},
			}},
		}, []string{"shop/data Pending"}, ""},
		{"two namespaces mapped onto one", kbov1.RestoreSpec{
			NamespaceMapping: map[string]string{"shop": "all", "db": "all"},
			Volumes: kbov1.VolumesRestoreSpec{Items: []kbov1.VolumeRestoreItem{
				{Namespace: "shop", Claim: "data"}, {Namespace: "db", Claim: "data"},
			}},
		}, nil, "volumes.items restore shop/data and db/data into the same claim all/data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := &kbov1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Spec: tc.spec}
			items, refuse := r.planVolumes(restore, backup)
			if refuse != tc.refuse {
				t.Fatalf("refused %q, want %q", refuse, tc.refuse)
			}
			if got := planned(items); strings.Join(got, "; ") != strings.Join(tc.want, "; ") {
				t.Errorf("planned %q, want %q", got, tc.want)
			}
			for i := range items {
				if items[i].Phase != kbov1.ComponentPending {
					continue
				}
				if spec := volumeItemOf(restore, &items[i]); (spec != nil) != (len(tc.spec.Volumes.Items) > 0) {
					t.Errorf("%s/%s comes from the item %+v", items[i].Namespace, items[i].Name, spec)
				}
			}
		})
	}
}

func TestStartRefusesTwoItemsIntoOneClaim(t *testing.T) {
	backup := backupWithVolumes("shop/data=Completed", "db/data=Completed")
	restore := &kbov1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Spec: kbov1.RestoreSpec{
		NamespaceMapping: map[string]string{"shop": "all", "db": "all"},
		Volumes:          kbov1.VolumesRestoreSpec{Items: []kbov1.VolumeRestoreItem{{Namespace: "shop", Claim: "data"}, {Namespace: "db", Claim: "data"}}},
	}}
	r := &RestoreReconciler{Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow }}}
	if refuse := r.start(restore, backup); !strings.Contains(refuse, "into the same claim all/data") {
		t.Fatalf("start = %q", refuse)
	}
}

// storeVolumeCopy stores the descriptor of a full copy of namespace/claim
// in backup b.
func storeVolumeCopy(t *testing.T, gw fakeGateway, namespace, claim string) {
	t.Helper()
	w, err := artifact.NewWriter(context.Background(), gw, layout.VolumePrefix("b", namespace, claim), layout.VolumeName, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(layout.Artifact{Kind: layout.KindVolume, Encoding: layout.EncodingTarZstd,
		Volume: &layout.VolumeDetails{Namespace: namespace, Claim: claim}}); err != nil {
		t.Fatal(err)
	}
}

func TestVolumeJobOfASelectiveRestore(t *testing.T) {
	gw := fakeGateway{newFakeStore(t)}
	storeVolumeCopy(t, gw, "shop", "data")
	backup := backupWithVolumes("shop/data=Completed")
	restore := &kbov1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "uid-r"}, Spec: kbov1.RestoreSpec{
		BackupRef:        kbov1.BackupReference{Name: "b"},
		NamespaceMapping: map[string]string{"shop": "shop2"},
		Volumes: kbov1.VolumesRestoreSpec{Overwrite: true, Items: []kbov1.VolumeRestoreItem{
			{Namespace: "shop", Claim: "data", TargetClaim: "compare", TargetPath: "/restored/", Paths: []kbov1.VolumePath{"db/a", "/conf/"}},
		}},
	}}
	c := fake.NewClientBuilder().WithScheme(hookScheme(t)).WithObjects(claimObj("shop2", "compare")).Build()
	r := &RestoreReconciler{Client: c, Reader: c, Scheme: c.Scheme(),
		Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow }},
		Open:   func(context.Context, string) (gatewayClient, error) { return gw, nil }}
	items, refuse := r.planVolumes(restore, backup)
	if refuse != "" || len(items) != 1 {
		t.Fatalf("planned %+v, %q", items, refuse)
	}
	access := &storageAccess{url: "https://gateway", ca: []byte("cert"), key: make([]byte, gateway.KeySize)}
	if err := r.startVolume(context.Background(), restore, backup, access, testNow.Add(time.Hour), &items[0]); err != nil {
		t.Fatal(err)
	}
	if items[0].Phase != kbov1.ComponentInProgress {
		t.Fatalf("volume %s %q", items[0].Phase, items[0].Message)
	}
	var job batchv1.Job
	key := types.NamespacedName{Namespace: "shop2", Name: jobName(RoleVolumeRestore, "uid-r", "shop2", "compare")}
	if err := c.Get(context.Background(), key, &job); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	var paths []string
	if err := json.Unmarshal([]byte(env[EnvPaths]), &paths); err != nil || strings.Join(paths, ",") != "db/a,/conf/" {
		t.Errorf("%s = %q", EnvPaths, env[EnvPaths])
	}
	if env[EnvTargetPath] != "/restored/" || env[EnvOverwrite] != "true" || env[EnvClaim] != "compare" {
		t.Errorf("environment %v", env)
	}
	// The token reads the copy of the source claim, and nothing else.
	if want := layout.VolumePrefix("b", "shop", "data"); env[EnvPrefix] != want {
		t.Errorf("%s = %q, want %q", EnvPrefix, env[EnvPrefix], want)
	}
	claims, err := gateway.Verify(make([]byte, gateway.KeySize), env[EnvGatewayToken], testNow)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Access != gateway.AccessRead || claims.Prefix != layout.VolumePrefix("b", "shop", "data") {
		t.Errorf("token %+v, want read access to the source copy", claims)
	}
	var mounted string
	for _, v := range job.Spec.Template.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			mounted = v.PersistentVolumeClaim.ClaimName
		}
	}
	if mounted != "compare" {
		t.Errorf("the Job mounts %q, want the target claim", mounted)
	}
}

// finishedJob returns a Job that completed and the pod of it that reported
// result.
func finishedJob(namespace, name, result string) (*batchv1.Job, *corev1.Pod) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("uid-" + name)},
		Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name + "-pod", CreationTimestamp: metav1.NewTime(testNow),
			Labels:          map[string]string{batchv1.JobNameLabel: name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: agentContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: result}},
		}}},
	}
	return job, pod
}

// The pre-volumes stage reports the named objects the backup lacks; the
// post-volumes stage, which fails none, must not wipe out what they were.
func TestObjectsAStageFailedStayInTheMessage(t *testing.T) {
	restore := &kbov1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "uid-r"},
		Spec:       kbov1.RestoreSpec{BackupRef: kbov1.BackupReference{Name: "b"}},
		Status: kbov1.RestoreStatus{
			StartTime: &metav1.Time{Time: testNow},
			Manifests: &kbov1.ManifestsRestoreStatus{Phase: kbov1.ComponentInProgress, Stage: StagePreVolumes},
			Volumes:   &kbov1.VolumesRestoreStatus{Phase: kbov1.ComponentCompleted, Total: 1, Completed: 1},
		},
	}
	pre, prePod := finishedJob("kbo-system", jobName(RoleManifestsRestore, "uid-r", StagePreVolumes),
		`{"ok":true,"created":1,"failed":1,"message":"1 of 2 objects failed; the first: ConfigMap shop/nope: the backup holds no such object"}`)
	post, postPod := finishedJob("kbo-system", jobName(RoleManifestsRestore, "uid-r", StagePostVolumes), `{"ok":true,"created":3}`)
	c := fake.NewClientBuilder().WithScheme(hookScheme(t)).WithObjects(pre, prePod).Build()
	r := &RestoreReconciler{Client: c, Reader: c, Scheme: c.Scheme(),
		Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow.Add(time.Minute) }}}
	access := &storageAccess{url: "https://gateway", ca: []byte("cert"), key: make([]byte, gateway.KeySize)}
	backup := backupWithVolumes()
	step := func() {
		t.Helper()
		if err := r.stepManifests(context.Background(), restore, backup, access, testNow.Add(time.Hour), false); err != nil {
			t.Fatal(err)
		}
	}
	step() // reads pre-volumes
	step() // starts post-volumes
	if m := restore.Status.Manifests; m.Stage != StagePostVolumes || !strings.Contains(m.Message, "no such object") {
		t.Fatalf("after starting post-volumes: %+v", m)
	}
	// The fake client made a Job of its own; the finished one replaces it.
	if err := c.Delete(context.Background(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: post.Namespace, Name: post.Name}}); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []client.Object{post, postPod} {
		if err := c.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	step() // reads post-volumes
	m := restore.Status.Manifests
	if m.Phase != kbov1.ComponentPartiallyFailed || m.Created != 4 || m.Failed != 1 || !strings.Contains(m.Message, "no such object") {
		t.Fatalf("after post-volumes: %+v", m)
	}
	r.finish(restore)
	if restore.Status.Phase != kbov1.RestorePartiallyFailed || !strings.Contains(restore.Status.Message, "ConfigMap shop/nope: the backup holds no such object") {
		t.Errorf("restore %s %q", restore.Status.Phase, restore.Status.Message)
	}
}

func TestVolumeRestoreRecordsSkippedFiles(t *testing.T) {
	restore := &kbov1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "uid-r"},
		Status: kbov1.RestoreStatus{Volumes: &kbov1.VolumesRestoreStatus{Items: []kbov1.VolumeRestoreStatus{
			{Namespace: "shop", Name: "data", Phase: kbov1.ComponentInProgress},
		}}},
	}
	job, pod := finishedJob("shop", jobName(RoleVolumeRestore, "uid-r", "shop", "data"), `{"ok":true,"files":2,"bytes":10,"skippedFiles":3}`)
	c := fake.NewClientBuilder().WithScheme(hookScheme(t)).WithObjects(job, pod).Build()
	r := &RestoreReconciler{Client: c, Reader: c, Scheme: c.Scheme(),
		Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow.Add(time.Minute) }}}
	if err := r.stepVolumes(context.Background(), restore, &kbov1.Backup{}, nil, testNow.Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}
	if item := restore.Status.Volumes.Items[0]; item.Phase != kbov1.ComponentCompleted || item.Files != 2 || item.SkippedFiles != 3 {
		t.Fatalf("volume = %+v", item)
	}
}
