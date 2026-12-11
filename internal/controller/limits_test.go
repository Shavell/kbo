package controller

import (
	"context"
	"math/rand/v2"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
)

func quantity(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func resourcesOf(cpu, memory string) *corev1.ResourceRequirements {
	return &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(memory)},
	}
}

func TestBandwidthShare(t *testing.T) {
	for _, tc := range []struct {
		limit  *resource.Quantity
		agents int
		want   int64
	}{
		{nil, 4, 0},
		{quantity("10Mi"), 1, 10 << 20},
		{quantity("10Mi"), 4, 10 << 20 / 4},
		{quantity("10Mi"), 3, 3495253}, // rounded down: the shares stay within the limit
		{quantity("64Ki"), 34, 1927},
		{quantity("10Mi"), 0, 10 << 20},
		{quantity("1"), 4, 1},
	} {
		if got := bandwidthShare(tc.limit, tc.agents); got != tc.want {
			t.Errorf("bandwidthShare(%v, %d) = %d, want %d", tc.limit, tc.agents, got, tc.want)
		}
	}
	if got := bandwidthAnnotation(5 << 20); got != "5Mi" {
		t.Errorf("annotation of 5 MiB/s = %q, want 5Mi", got)
	}
	if got := bandwidthAnnotation(3495253); got != "3495253" {
		t.Errorf("annotation of 3495253 B/s = %q", got)
	}
}

func TestBackupAgents(t *testing.T) {
	volumes := func(phases ...kbov1.ComponentPhase) *kbov1.VolumesBackupStatus {
		v := &kbov1.VolumesBackupStatus{}
		for _, p := range phases {
			v.Items = append(v.Items, kbov1.VolumeBackupStatus{Phase: p})
		}
		return v
	}
	pending, running, done := kbov1.ComponentPending, kbov1.ComponentInProgress, kbov1.ComponentCompleted
	for _, tc := range []struct {
		name        string
		parallelism int32
		status      kbov1.BackupStatus
		want        int
	}{
		{"every part at the start", 2, kbov1.BackupStatus{
			Etcd: &kbov1.EtcdBackupStatus{Phase: pending}, Manifests: &kbov1.ManifestsBackupStatus{Phase: pending},
			Volumes: volumes(pending, pending, pending, pending)}, 4},
		{"fewer volumes than the parallelism", 4, kbov1.BackupStatus{
			Etcd: &kbov1.EtcdBackupStatus{Phase: running}, Volumes: volumes(running, pending)}, 3},
		{"the snapshot and the export finished", 2, kbov1.BackupStatus{
			Etcd: &kbov1.EtcdBackupStatus{Phase: kbov1.ComponentSkipped}, Manifests: &kbov1.ManifestsBackupStatus{Phase: done},
			Volumes: volumes(done, done, running, pending, pending)}, 2},
		{"the last volume", 2, kbov1.BackupStatus{
			Manifests: &kbov1.ManifestsBackupStatus{Phase: kbov1.ComponentFailed}, Volumes: volumes(done, kbov1.ComponentFailed, pending)}, 1},
		{"no parts", 2, kbov1.BackupStatus{}, 1},
	} {
		backup := &kbov1.Backup{Spec: kbov1.BackupSpec{Volumes: kbov1.VolumesBackupSpec{Parallelism: &tc.parallelism}}, Status: tc.status}
		if got := backupAgents(backup); got != tc.want {
			t.Errorf("%s: %d agents, want %d", tc.name, got, tc.want)
		}
	}
}

func TestRestoreVolumeAgents(t *testing.T) {
	restore := func(parallelism int32, phases ...kbov1.ComponentPhase) *kbov1.Restore {
		r := &kbov1.Restore{Spec: kbov1.RestoreSpec{Volumes: kbov1.VolumesRestoreSpec{Parallelism: &parallelism}}}
		r.Status.Volumes = &kbov1.VolumesRestoreStatus{}
		for _, p := range phases {
			r.Status.Volumes.Items = append(r.Status.Volumes.Items, kbov1.VolumeRestoreStatus{Phase: p})
		}
		return r
	}
	pending, done := kbov1.ComponentPending, kbov1.ComponentCompleted
	for _, tc := range []struct {
		name    string
		restore *kbov1.Restore
		want    int
	}{
		{"more volumes than the parallelism", restore(3, pending, pending, pending, pending), 3},
		{"two left", restore(3, done, kbov1.ComponentSkipped, pending, kbov1.ComponentInProgress), 2},
		{"none left", restore(3, done), 1},
		{"no volumes part", &kbov1.Restore{}, 1},
	} {
		if got := restoreVolumeAgents(tc.restore); got != tc.want {
			t.Errorf("%s: %d agents, want %d", tc.name, got, tc.want)
		}
	}
}

// Agents start and end in any order the controller allows; at no moment
// do the shares of the agents that run add up to more than the limit.
func TestTheSharesOfRunningAgentsStayWithinTheLimit(t *testing.T) {
	const limit = 100 << 20
	rng := rand.New(rand.NewPCG(1, 2))
	for run := range 200 {
		parallelism := int32(1 + rng.IntN(32))
		volumes := rng.IntN(40)
		backup := &kbov1.Backup{Spec: kbov1.BackupSpec{
			Bandwidth: quantity("100Mi"),
			Volumes:   kbov1.VolumesBackupSpec{Parallelism: &parallelism},
		}}
		status := &backup.Status
		status.Etcd = &kbov1.EtcdBackupStatus{Phase: kbov1.ComponentPending}
		status.Manifests = &kbov1.ManifestsBackupStatus{Phase: kbov1.ComponentPending}
		status.Volumes = &kbov1.VolumesBackupStatus{Items: make([]kbov1.VolumeBackupStatus, volumes)}
		for i := range status.Volumes.Items {
			status.Volumes.Items[i].Phase = kbov1.ComponentPending
		}
		phases := []*kbov1.ComponentPhase{&status.Etcd.Phase, &status.Manifests.Phase}
		for i := range status.Volumes.Items {
			phases = append(phases, &status.Volumes.Items[i].Phase)
		}
		shares := map[*kbov1.ComponentPhase]int64{}
		running := func() (n int, sum int64) {
			for phase, share := range shares {
				if *phase == kbov1.ComponentInProgress {
					n++
					sum += share
				}
			}
			return n, sum
		}
		for step := 0; ; step++ {
			// Start what the controller would start: the snapshot, the
			// export, and pending volumes up to the parallelism.
			for i, phase := range phases {
				volumesRunning := 0
				for _, p := range phases[2:] {
					if *p == kbov1.ComponentInProgress {
						volumesRunning++
					}
				}
				if *phase != kbov1.ComponentPending || (i >= 2 && volumesRunning >= int(parallelism)) || rng.IntN(3) == 0 {
					continue
				}
				shares[phase] = bandwidthShare(backup.Spec.Bandwidth, backupAgents(backup))
				*phase = kbov1.ComponentInProgress
				if _, sum := running(); sum > limit {
					t.Fatalf("run %d, step %d: the running agents share %d B/s, more than the limit of %d", run, step, sum, limit)
				}
			}
			n, _ := running()
			if n == 0 && !anyPending(phases) {
				break
			}
			// Some of them end.
			for phase := range shares {
				if *phase == kbov1.ComponentInProgress && rng.IntN(2) == 0 {
					*phase = kbov1.ComponentCompleted
				}
			}
		}
	}
}

func anyPending(phases []*kbov1.ComponentPhase) bool {
	for _, p := range phases {
		if *p == kbov1.ComponentPending {
			return true
		}
	}
	return false
}

func TestBuildJobLimits(t *testing.T) {
	defaults := resourcesOf("50m", "64Mi")
	cfg := &Config{Namespace: "kbo-system", Image: "kbo:test", AgentResources: *defaults, AgentPriorityClassName: "kbo-default"}
	scheme := hookScheme(t)
	owner := &kbov1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "uid"}}
	annotations := map[string]string{kbov1.AnnotationVolume: "shop/data"}

	t.Run("the operator's defaults", func(t *testing.T) {
		job, err := cfg.buildJob(scheme, agentJob{Name: "j", Namespace: "shop", Role: RoleVolumeBackup, Owner: owner, Annotations: annotations})
		if err != nil {
			t.Fatal(err)
		}
		pod := job.Spec.Template.Spec
		if !equality.Semantic.DeepEqual(pod.Containers[0].Resources, *defaults) || pod.PriorityClassName != "kbo-default" {
			t.Fatalf("resources %+v, priority class %q; want the defaults", pod.Containers[0].Resources, pod.PriorityClassName)
		}
		if v := envOf(job, EnvBandwidth); v != "" || job.Annotations[kbov1.AnnotationBandwidth] != "" {
			t.Fatalf("a run without a limit has %s=%q and the annotation %q", EnvBandwidth, v, job.Annotations[kbov1.AnnotationBandwidth])
		}
		if v := envOf(job, EnvCompression); v != "" {
			t.Fatalf("%s=%q without a level", EnvCompression, v)
		}
	})

	t.Run("the run's settings", func(t *testing.T) {
		own := resourcesOf("1", "2Gi")
		job, err := cfg.buildJob(scheme, agentJob{
			Name: "j", Namespace: "shop", Role: RoleVolumeBackup, Owner: owner, Annotations: annotations,
			Resources: own, PriorityClassName: "kbo-low", Bandwidth: 5 << 20, Compression: kbov1.CompressionBest,
		})
		if err != nil {
			t.Fatal(err)
		}
		pod := job.Spec.Template.Spec
		if !equality.Semantic.DeepEqual(pod.Containers[0].Resources, *own) || pod.PriorityClassName != "kbo-low" {
			t.Fatalf("resources %+v, priority class %q; want the run's", pod.Containers[0].Resources, pod.PriorityClassName)
		}
		if envOf(job, EnvBandwidth) != "5242880" || envOf(job, EnvCompression) != "Best" {
			t.Fatalf("%s=%q %s=%q", EnvBandwidth, envOf(job, EnvBandwidth), EnvCompression, envOf(job, EnvCompression))
		}
		for _, a := range []map[string]string{job.Annotations, job.Spec.Template.Annotations} {
			if a[kbov1.AnnotationBandwidth] != "5Mi" || a[kbov1.AnnotationVolume] != "shop/data" {
				t.Fatalf("annotations %v", a)
			}
		}
		if len(annotations) != 1 {
			t.Fatalf("the caller's annotations changed: %v", annotations)
		}
	})
}

func envOf(job *batchv1.Job, name string) string {
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

// The Jobs of a Backup's parts carry the resources of their part, the
// run's priority class and compression, and their share of the run's
// bandwidth, which grows as fewer agents can run beside them.
func TestBackupJobsCarryTheRunsLimits(t *testing.T) {
	f := newHookFixture(t, 2,
		claimObj("shop", "a"), claimObj("shop", "b"), claimObj("shop", "c"), claimObj("shop", "d"),
		node("server-0", "v1.35.5+k3s1", controlPlane, true))
	f.r.Config.AgentResources = *resourcesOf("50m", "64Mi")
	spec := &f.backup.Spec
	spec.Bandwidth = quantity("12Mi")
	spec.PriorityClassName = "kbo-low"
	spec.Compression = kbov1.CompressionFastest
	spec.Etcd.Resources = resourcesOf("100m", "128Mi")
	spec.Manifests.Resources = resourcesOf("200m", "256Mi")
	spec.Volumes.Resources = resourcesOf("300m", "512Mi")
	f.plan()
	status := &f.backup.Status
	status.Etcd = &kbov1.EtcdBackupStatus{Phase: kbov1.ComponentPending}
	status.Manifests = &kbov1.ManifestsBackupStatus{Phase: kbov1.ComponentPending}
	ctx, expires := context.Background(), f.now.Add(7*time.Hour)

	if err := f.r.stepEtcd(ctx, f.backup, f.access, expires, false, false); err != nil {
		t.Fatal(err)
	}
	if err := f.r.stepManifests(ctx, f.backup, f.access, expires, false, false); err != nil {
		t.Fatal(err)
	}
	f.step(false)

	// The snapshot, the export and two volumes run: a quarter each.
	want := map[string]struct {
		resources *corev1.ResourceRequirements
		bandwidth string
	}{
		jobName(RoleEtcd, "backup-uid"):                      {spec.Etcd.Resources, "3Mi"},
		jobName(RoleManifests, "backup-uid"):                 {spec.Manifests.Resources, "3Mi"},
		jobName(RoleVolumeBackup, "backup-uid", "shop", "a"): {spec.Volumes.Resources, "3Mi"},
		jobName(RoleVolumeBackup, "backup-uid", "shop", "b"): {spec.Volumes.Resources, "3Mi"},
	}
	checkJobs := func() {
		t.Helper()
		var jobs batchv1.JobList
		if err := f.r.List(ctx, &jobs); err != nil {
			t.Fatal(err)
		}
		if len(jobs.Items) != len(want) {
			t.Fatalf("%d jobs, want %d", len(jobs.Items), len(want))
		}
		for i := range jobs.Items {
			job := &jobs.Items[i]
			w, ok := want[job.Name]
			if !ok {
				t.Fatalf("unexpected job %s", job.Name)
			}
			pod := job.Spec.Template.Spec
			if !equality.Semantic.DeepEqual(pod.Containers[0].Resources, *w.resources) {
				t.Errorf("%s: resources %+v, want %+v", job.Name, pod.Containers[0].Resources, *w.resources)
			}
			if pod.PriorityClassName != "kbo-low" || envOf(job, EnvCompression) != "Fastest" {
				t.Errorf("%s: priority class %q, compression %q", job.Name, pod.PriorityClassName, envOf(job, EnvCompression))
			}
			if got := job.Annotations[kbov1.AnnotationBandwidth]; got != w.bandwidth {
				t.Errorf("%s: bandwidth %q, want %q", job.Name, got, w.bandwidth)
			}
		}
	}
	checkJobs()

	// Two volumes end, and so do the snapshot and the export: the last two
	// volumes share the limit between them.
	f.finishJob("a")
	f.finishJob("b")
	status.Etcd.Phase, status.Manifests.Phase = kbov1.ComponentCompleted, kbov1.ComponentCompleted
	for _, name := range []string{jobName(RoleEtcd, "backup-uid"), jobName(RoleManifests, "backup-uid")} {
		if err := deleteJob(ctx, f.r.Client, types.NamespacedName{Namespace: "kbo-system", Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	f.step(false)
	want = map[string]struct {
		resources *corev1.ResourceRequirements
		bandwidth string
	}{
		jobName(RoleVolumeBackup, "backup-uid", "shop", "c"): {spec.Volumes.Resources, "6Mi"},
		jobName(RoleVolumeBackup, "backup-uid", "shop", "d"): {spec.Volumes.Resources, "6Mi"},
	}
	checkJobs()
}

// The object restore runs alone and gets the whole limit, with the
// resources of spec.manifests.
func TestRestoreManifestsJobCarriesTheRunsLimits(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(hookScheme(t)).Build()
	cfg := &Config{Namespace: "kbo-system", Image: "kbo:test", AgentPriorityClassName: "kbo-default", Now: time.Now}
	r := &RestoreReconciler{Client: c, Reader: c, Scheme: c.Scheme(), Config: cfg}
	restore := &kbov1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "restore-uid"},
		Spec: kbov1.RestoreSpec{
			BackupRef: kbov1.BackupReference{Name: "b"},
			Bandwidth: quantity("20Mi"),
			Manifests: kbov1.ManifestsRestoreSpec{Resources: resourcesOf("250m", "1Gi")},
		},
		Status: kbov1.RestoreStatus{Manifests: &kbov1.ManifestsRestoreStatus{Phase: kbov1.ComponentPending}},
	}
	backup := &kbov1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: "s3"}}}
	access := &storageAccess{url: "https://gw", ca: []byte("ca"), key: make([]byte, gateway.KeySize)}
	if err := r.startManifests(context.Background(), restore, backup, access, time.Now().Add(time.Hour), false, StagePreVolumes); err != nil {
		t.Fatal(err)
	}
	var job batchv1.Job
	key := client.ObjectKey{Namespace: "kbo-system", Name: jobName(RoleManifestsRestore, "restore-uid", StagePreVolumes)}
	if err := c.Get(context.Background(), key, &job); err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if !equality.Semantic.DeepEqual(pod.Containers[0].Resources, *restore.Spec.Manifests.Resources) || pod.PriorityClassName != "kbo-default" {
		t.Fatalf("resources %+v, priority class %q", pod.Containers[0].Resources, pod.PriorityClassName)
	}
	if got := job.Annotations[kbov1.AnnotationBandwidth]; got != "20Mi" || envOf(&job, EnvBandwidth) != "20971520" {
		t.Fatalf("bandwidth annotation %q, env %q; want the whole limit", got, envOf(&job, EnvBandwidth))
	}
}
