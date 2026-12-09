package controller

import (
	"context"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// agentPod returns a pod of the Job that ended in phase with the
// termination message result; owned says whether the Job controls it.
func agentPod(job *batchv1.Job, name string, phase corev1.PodPhase, exitCode int32, result string, created time.Time, owned bool) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: job.Namespace, Name: name, CreationTimestamp: metav1.NewTime(created),
			Labels: map[string]string{batchv1.JobNameLabel: job.Name},
		},
		Spec: corev1.PodSpec{NodeName: name + "-node"},
		Status: corev1.PodStatus{Phase: phase, ContainerStatuses: []corev1.ContainerStatus{{
			Name: agentContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Message: result}},
		}}},
	}
	if owned {
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
	}
	return pod
}

// A user who may create pods in an agent's namespace (volume agents run
// next to the claim) can give a pod the Job's name label and any
// termination message. The operator must not take that message as the
// agent's result: it would turn a failed copy into a completed one, or put
// made-up numbers and a made-up parent into the Backup's status.
func TestReadJobIgnoresPodsTheJobDoesNotControl(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Namespace: "app", Name: "kbo-volume-backup-x", UID: "job-uid", CreationTimestamp: metav1.NewTime(now.Add(-time.Hour)),
	}}
	read := func(pods ...*corev1.Pod) jobOutcome {
		t.Helper()
		b := fake.NewClientBuilder().WithScheme(scheme).WithObjects(job)
		for _, p := range pods {
			b = b.WithObjects(p)
		}
		got, err := readJob(context.Background(), b.Build(), job, now)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	// The agent failed; a newer pod, read first, claims success.
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	real := agentPod(job, "real", corev1.PodFailed, 1, `{"ok":false,"message":"the volume could not be read"}`, now.Add(-30*time.Minute), true)
	forged := agentPod(job, "forged", corev1.PodSucceeded, 0, `{"ok":true,"files":1,"bytes":1}`, now.Add(-time.Minute), false)
	if got := read(real, forged); !got.Done || got.Failure != "the volume could not be read" || got.Node != "real-node" {
		t.Fatalf("failed Job: readJob = %+v, want the failure the agent reported on real-node", got)
	}

	// The agent succeeded: the forged pod's numbers and parent must not
	// become the result.
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	real = agentPod(job, "real", corev1.PodSucceeded, 0, `{"ok":true,"files":42,"bytes":4200}`, now.Add(-30*time.Minute), true)
	forged = agentPod(job, "forged", corev1.PodSucceeded, 0, `{"ok":true,"files":1,"bytes":1,"parent":"someone-elses-backup"}`, now.Add(-time.Minute), false)
	if got := read(real, forged); got.Failure != "" || got.Result.Files != 42 || got.Result.Parent != "" {
		t.Fatalf("completed Job: readJob = %+v, want the result of the agent's own pod", got)
	}

	// Only a forged pod: the result is missing, not the forged one.
	if got := read(forged); got.Result.OK || got.Failure == "" {
		t.Fatalf("completed Job without its own pod: readJob = %+v, want a failure", got)
	}
}
