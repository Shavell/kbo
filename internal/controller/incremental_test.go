package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/agent/volume"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	fsstore "github.com/Shavell/kbo/internal/store/fs"
)

// copied returns a finished Backup of the schedule "nightly" in storage s1
// whose copy of app/data has the given type and depth.
func copied(name string, start int, typ kbov1.VolumeCopyType, depth int32) kbov1.Backup {
	t := metav1.NewTime(testNow.Add(time.Duration(start) * time.Hour))
	return kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{kbov1.LabelSchedule: "nightly"}},
		Spec:       kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: "s1"}, DeletionPolicy: kbov1.DeletionPolicyDelete},
		Status: kbov1.BackupStatus{Phase: kbov1.BackupCompleted, StartTime: &t, Volumes: &kbov1.VolumesBackupStatus{Items: []kbov1.VolumeBackupStatus{{
			Namespace: "app", Name: "data", Phase: kbov1.ComponentCompleted, Type: typ, Depth: depth,
			ClaimUID: "claim-1", VolumeName: "pv-1",
		}}}},
	}
}

func TestChooseParent(t *testing.T) {
	next := copied("new", 10, "", 0)
	next.Status = kbov1.BackupStatus{}
	next.Spec.Volumes.Incremental = kbov1.VolumeIncrementalSpec{Mode: kbov1.IncrementalAuto, FullEvery: new(int32(3))}
	item := kbov1.VolumeBackupStatus{Namespace: "app", Name: "data", Phase: kbov1.ComponentPending, ClaimUID: "claim-1", VolumeName: "pv-1"}

	change := func(b kbov1.Backup, f func(*kbov1.Backup)) kbov1.Backup { f(&b); return b }
	for _, tc := range []struct {
		name       string
		backups    []kbov1.Backup
		want       string
		wantDepth  int32
		backupSpec func(*kbov1.Backup)
	}{
		{"no earlier copy", nil, "", 0, nil},
		{"the newest of the schedule", []kbov1.Backup{copied("a", 1, "Full", 0), copied("b", 2, "Incremental", 1)}, "b", 2, nil},
		{"a full copy is due", []kbov1.Backup{copied("a", 1, "Full", 0), copied("b", 2, "Incremental", 1), copied("c", 3, "Incremental", 2)}, "", 0, nil},
		{"the newest decides, not the shallowest", []kbov1.Backup{copied("a", 1, "Full", 0), copied("c", 3, "Incremental", 2)}, "", 0, nil},
		{"partially failed backups count", []kbov1.Backup{change(copied("a", 1, "Full", 0), func(b *kbov1.Backup) { b.Status.Phase = kbov1.BackupPartiallyFailed })}, "a", 1, nil},
		{"a copy without a file index", []kbov1.Backup{copied("a", 1, "", 0)}, "", 0, nil},
		{"a failed copy", []kbov1.Backup{change(copied("a", 1, "Full", 0), func(b *kbov1.Backup) { b.Status.Volumes.Items[0].Phase = kbov1.ComponentFailed })}, "", 0, nil},
		{"a claim created again", []kbov1.Backup{change(copied("a", 1, "Full", 0), func(b *kbov1.Backup) { b.Status.Volumes.Items[0].ClaimUID = "claim-0" })}, "", 0, nil},
		{"another volume", []kbov1.Backup{change(copied("a", 1, "Full", 0), func(b *kbov1.Backup) { b.Status.Volumes.Items[0].VolumeName = "pv-0" })}, "", 0, nil},
		{"another storage", []kbov1.Backup{change(copied("a", 1, "Full", 0), func(b *kbov1.Backup) { b.Spec.StorageRef.Name = "s2" })}, "", 0, nil},
		{"another schedule", []kbov1.Backup{change(copied("a", 1, "Full", 0), func(b *kbov1.Backup) { b.Labels[kbov1.LabelSchedule] = "weekly" })}, "", 0, nil},
		{"imported", []kbov1.Backup{change(copied("a", 1, "Full", 0), func(b *kbov1.Backup) { b.Labels[kbov1.LabelImported] = "true" })}, "", 0, nil},
		{"being deleted", []kbov1.Backup{change(copied("a", 1, "Full", 0), func(b *kbov1.Backup) { b.DeletionTimestamp = &metav1.Time{Time: testNow} })}, "", 0, nil},
		{"still running", []kbov1.Backup{change(copied("a", 1, "Full", 0), func(b *kbov1.Backup) { b.Status.Phase = kbov1.BackupInProgress })}, "", 0, nil},
		{"kept data is not based on data that goes", []kbov1.Backup{copied("a", 1, "Full", 0)}, "", 0,
			func(b *kbov1.Backup) { b.Spec.DeletionPolicy = kbov1.DeletionPolicyRetain }},
		{"kept data on kept data", []kbov1.Backup{change(copied("a", 1, "Full", 0), func(b *kbov1.Backup) { b.Spec.DeletionPolicy = kbov1.DeletionPolicyRetain })}, "a", 1,
			func(b *kbov1.Backup) { b.Spec.DeletionPolicy = kbov1.DeletionPolicyRetain }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backup := next.DeepCopy()
			if tc.backupSpec != nil {
				tc.backupSpec(backup)
			}
			parent, depth := chooseParent(backup, tc.backups, &item)
			if parent != tc.want || depth != tc.wantDepth {
				t.Errorf("chooseParent = %q at depth %d, want %q at %d", parent, depth, tc.want, tc.wantDepth)
			}
		})
	}
}

// fakeGateway is a gateway client over a store in a directory.
type fakeGateway struct{ store.Store }

func (fakeGateway) Status(context.Context) (gateway.Readiness, error) {
	return gateway.Readiness{}, nil
}
func (fakeGateway) Close() {}

func newFakeStore(t *testing.T) store.Store {
	t.Helper()
	s, err := fsstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBackupDataStaysWhileIncrementalCopiesDependOnIt(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := kbov1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	parent, child := copied("a", 1, "Full", 0), copied("b", 2, "Incremental", 1)
	parent.Status.Path = layout.BackupPrefix("a")
	child.Status.Volumes.Items[0].Parent = "a"
	storage := &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s1"}, Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageReady}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(storage, &parent, &child).WithStatusSubresource(storage).Build()
	s := newFakeStore(t)
	ctx := context.Background()
	if _, err := s.Put(ctx, layout.IndexKey("a"), strings.NewReader("{}")); err != nil {
		t.Fatal(err)
	}
	r := &BackupReconciler{
		Client: c, Reader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8),
		Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow }},
		Open:   func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil },
	}

	wait, err := r.deleteData(ctx, &parent)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wait, "Backup b") {
		t.Fatalf("deleteData waits for %q, want it to name the dependent Backup b", wait)
	}
	if _, err := s.Stat(ctx, layout.IndexKey("a")); err != nil {
		t.Fatalf("the parent's data is gone: %v", err)
	}
	if got := r.parentRequests(ctx, &child); len(got) != 1 || got[0].Name != "a" {
		t.Errorf("a change of b wakes %v, want a", got)
	}

	// A run that failed early holds no data and depends on nothing, whatever
	// phase its copies were left in; its parent is still woken.
	failedRun := *child.DeepCopy()
	failedRun.Status.Phase = kbov1.BackupFailed
	failedRun.Status.Volumes.Items[0].Phase = kbov1.ComponentInProgress
	if got := dependents(&parent, []kbov1.Backup{failedRun}); len(got) != 0 {
		t.Errorf("dependents = %v, want none for a failed run", got)
	}
	if got := r.parentRequests(ctx, &failedRun); len(got) != 1 || got[0].Name != "a" {
		t.Errorf("a failed run of b wakes %v, want a", got)
	}

	// A failed copy depends on nothing.
	child.Status.Volumes.Items[0].Phase = kbov1.ComponentFailed
	if got := dependents(&parent, []kbov1.Backup{child}); len(got) != 0 {
		t.Errorf("dependents = %v, want none for a failed copy", got)
	}

	if err := c.Delete(ctx, &kbov1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "b"}}); err != nil {
		t.Fatal(err)
	}
	if wait, err := r.deleteData(ctx, &parent); err != nil || wait != "" {
		t.Fatalf("deleteData = %q, %v; want the data deleted", wait, err)
	}
	if _, err := s.Stat(ctx, layout.IndexKey("a")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the parent's data is still there: %v", err)
	}
}

func TestResolveChainFollowsTheDescriptors(t *testing.T) {
	s := newFakeStore(t)
	ctx := context.Background()
	src := t.TempDir()
	write := func(name, data string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	details := layout.VolumeDetails{Namespace: "app", Claim: "data"}
	parent := ""
	for i, name := range []string{"b1", "b2", "b3"} {
		write(name, strings.Repeat("x", i+1))
		opts := volume.BackupOptions{Source: src, Details: details}
		if parent != "" {
			opts.Parent = &volume.Parent{Backup: parent, Store: s, Prefix: layout.VolumePrefix(parent, "app", "data")}
		}
		if _, err := volume.Backup(ctx, s, layout.VolumePrefix(name, "app", "data"), opts); err != nil {
			t.Fatal(err)
		}
		parent = name
	}
	desc, err := artifact.ReadDescriptor(ctx, s, layout.VolumePrefix("b3", "app", "data"))
	if err != nil {
		t.Fatal(err)
	}
	chain, err := resolveChain(ctx, s, desc, "app", "data")
	if err != nil || !slices.Equal(chain, []string{"b1", "b2"}) {
		t.Fatalf("resolveChain = %v, %v; want [b1 b2]", chain, err)
	}

	access := &storageAccess{url: "https://gw", ca: []byte("ca"), key: make([]byte, gateway.KeySize)}
	env, err := chainEnv(access, testNow.Add(time.Hour), "restore/r", chain, "app", "data")
	if err != nil || env.Name != EnvChain || !strings.Contains(env.Value, `"prefix":"backups/b1/volumes/app/data"`) {
		t.Errorf("chainEnv = %+v, %v", env, err)
	}

	if _, err := s.DeletePrefix(ctx, layout.VolumePrefix("b1", "app", "data")); err != nil {
		t.Fatal(err)
	}
	_, err = resolveChain(ctx, s, desc, "app", "data")
	if !errors.Is(err, errBrokenChain) || !strings.Contains(err.Error(), "backup b1") {
		t.Errorf("resolveChain without b1 = %v, want a broken chain that names b1", err)
	}
}

func TestScheduleWritesFullEveryIntoItsBackups(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kbov1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &ScheduleReconciler{Client: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), Config: &Config{}}
	schedule := &kbov1.BackupSchedule{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly"},
		Spec: kbov1.BackupScheduleSpec{Schedule: "@daily", FullEvery: new(int32(4)), Template: kbov1.BackupTemplate{Spec: kbov1.BackupSpec{
			StorageRef: kbov1.StorageReference{Name: "s1"},
			Volumes:    kbov1.VolumesBackupSpec{Incremental: kbov1.VolumeIncrementalSpec{Mode: kbov1.IncrementalAuto, FullEvery: new(int32(9))}},
		}}},
	}
	if err := r.runAt(context.Background(), schedule, testNow, testNow); err != nil {
		t.Fatal(err)
	}
	var backup kbov1.Backup
	if err := c.Get(context.Background(), types.NamespacedName{Name: schedule.Status.LastBackup}, &backup); err != nil {
		t.Fatal(err)
	}
	if got := backup.Spec.Volumes.Incremental.FullEveryOrDefault(); got != 4 || *schedule.Spec.Template.Spec.Volumes.Incremental.FullEvery != 9 {
		t.Errorf("the Backup has fullEvery %d, want the schedule's 4 (and the template unchanged)", got)
	}
}
