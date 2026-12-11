package controller

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

func TestSummarize(t *testing.T) {
	c, p, f := kbov1.ComponentCompleted, kbov1.ComponentPartiallyFailed, kbov1.ComponentFailed
	s := kbov1.ComponentSkipped
	cases := []struct {
		name                         string
		parts                        []kbov1.ComponentPhase
		completed, partially, failed bool
	}{
		{"every part completed", []kbov1.ComponentPhase{c, c, c}, true, false, false},
		{"a skipped part does not fail the run", []kbov1.ComponentPhase{s, c}, true, false, false},
		{"one failed part next to a completed one", []kbov1.ComponentPhase{c, f}, false, true, false},
		{"a partially failed part", []kbov1.ComponentPhase{p}, false, true, false},
		{"nothing usable", []kbov1.ComponentPhase{f, s}, false, false, true},
	}
	for _, tc := range cases {
		completed, partially, failed := summarize(tc.parts...)
		if completed != tc.completed || partially != tc.partially || failed != tc.failed {
			t.Errorf("%s: summarize = %v %v %v, want %v %v %v", tc.name, completed, partially, failed, tc.completed, tc.partially, tc.failed)
		}
	}
}

func TestClipKeepsCharactersWhole(t *testing.T) {
	long := ""
	for len(long) < 2*maxStatusMessage {
		long += "ğüş"
	}
	got := clip(long)
	if len(got) > maxStatusMessage {
		t.Fatalf("clip returned %d bytes, want at most %d", len(got), maxStatusMessage)
	}
	for _, r := range got {
		if r == '�' {
			t.Fatal("clip split a character")
		}
	}
	if clip("short") != "short" {
		t.Fatal("clip changed a short message")
	}
}

func TestVolumeIdentity(t *testing.T) {
	workload := &corev1.Pod{Spec: corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{RunAsUser: ptr.To[int64](1000), FSGroup: ptr.To[int64](2000), SupplementalGroups: []int64{3000}},
		Volumes:         []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}}},
		Containers: []corev1.Container{{
			Name: "app", VolumeMounts: []corev1.VolumeMount{{Name: "v", MountPath: "/data"}},
			SecurityContext: &corev1.SecurityContext{RunAsGroup: ptr.To[int64](1001)},
		}},
	}}

	root := volumeIdentity(kbov1.VolumeRunAsAuto, "baseline", workload, "data", nil, false)
	if root.RunAs != RunAsRoot || *root.Pod.RunAsUser != 0 || len(root.Container.Capabilities.Add) != 1 || root.Container.Capabilities.Add[0] != "DAC_OVERRIDE" {
		t.Fatalf("Auto in a baseline namespace = %+v, want root with DAC_OVERRIDE only", root)
	}
	restore := volumeIdentity(kbov1.VolumeRunAsRoot, "", nil, "data", nil, true)
	if got := restore.Container.Capabilities.Add; len(got) != 4 {
		t.Fatalf("restore as root adds %v, want CHOWN, DAC_OVERRIDE, FOWNER and FSETID", got)
	}

	id := volumeIdentity(kbov1.VolumeRunAsAuto, "restricted", workload, "data", nil, false)
	if id.RunAs != RunAsWorkload {
		t.Fatalf("Auto in a restricted namespace runs as %s, want Workload", id.RunAs)
	}
	if *id.Pod.RunAsUser != 1000 || *id.Pod.RunAsGroup != 1001 || !*id.Pod.RunAsNonRoot {
		t.Fatalf("workload identity = user %d group %d, want 1000/1001 non-root", *id.Pod.RunAsUser, *id.Pod.RunAsGroup)
	}
	if got := id.Pod.SupplementalGroups; len(got) != 2 || got[0] != 3000 || got[1] != 2000 {
		t.Fatalf("supplemental groups = %v, want [3000 2000]: the fsGroup joins them", got)
	}
	if id.Pod.FSGroup != nil {
		t.Fatal("a volume agent sets fsGroup: the kubelet would change ownership in the volume")
	}
	if len(id.Container.Capabilities.Add) != 0 || id.Container.Capabilities.Drop[0] != "ALL" {
		t.Fatalf("workload identity capabilities = %+v, want none added and ALL dropped", id.Container.Capabilities)
	}

	stored := volumeIdentity(kbov1.VolumeRunAsWorkload, "", nil, "data", &workloadIDs{User: 4000, Group: 4000}, true)
	if *stored.Pod.RunAsUser != 4000 {
		t.Fatalf("a restore without a consumer runs as %d, want the stored 4000", *stored.Pod.RunAsUser)
	}
	fallback := volumeIdentity(kbov1.VolumeRunAsWorkload, "", nil, "data", nil, true)
	if *fallback.Pod.RunAsUser != nonRootID {
		t.Fatalf("without consumer and stored IDs the agent runs as %d, want %d", *fallback.Pod.RunAsUser, nonRootID)
	}
}

func TestPinnedNode(t *testing.T) {
	pod := func(node string) corev1.Pod { return corev1.Pod{Spec: corev1.PodSpec{NodeName: node}} }
	if got := pinnedNode([]corev1.Pod{pod("a"), pod("a")}); got != "a" {
		t.Errorf("pods on one node: %q, want a", got)
	}
	if got := pinnedNode([]corev1.Pod{pod("a"), pod("b")}); got != "" {
		t.Errorf("pods on two nodes: %q, want none", got)
	}
	if got := pinnedNode([]corev1.Pod{pod("")}); got != "" {
		t.Errorf("an unscheduled pod: %q, want none", got)
	}
}

func TestMostRecentRun(t *testing.T) {
	plan, loc, err := parseSchedule("0 2 * * *", "Europe/Istanbul")
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if _, ok := mostRecentRun(plan, created.In(loc), created.Add(time.Hour).In(loc)); ok {
		t.Fatal("a run is due before the first scheduled time")
	}
	// Three days later: only the latest missed time runs.
	due, ok := mostRecentRun(plan, created.In(loc), created.Add(72*time.Hour).In(loc))
	if !ok {
		t.Fatal("no run is due after three days")
	}
	want := time.Date(2026, 12, 4, 2, 0, 0, 0, loc)
	if !due.Equal(want) {
		t.Fatalf("due = %v, want %v (02:00 in Istanbul)", due, want)
	}
	// A long pause with a frequent schedule stays quick and exact.
	every, _, _ := parseSchedule("@every 1m", "")
	due, ok = mostRecentRun(every, created, created.Add(400*24*time.Hour))
	if !ok || created.Add(400*24*time.Hour).Sub(due) >= time.Minute {
		t.Fatalf("after a long pause due = %v", due)
	}
	if _, _, err := parseSchedule("not a schedule", ""); err == nil {
		t.Error("an invalid schedule was accepted")
	}
	if _, _, err := parseSchedule("@daily", "Mars/Olympus"); err == nil {
		t.Error("an unknown time zone was accepted")
	}
}

func TestGatewaySecretDataKeepsGoodMaterial(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	names := []string{"kbo-gateway-s3.kbo-system.svc", "kbo-gateway-s3"}
	first, changed, err := gatewaySecretData(nil, names, now, certificateRenewBefore)
	if err != nil || !changed {
		t.Fatalf("first call: changed=%v err=%v, want new material", changed, err)
	}
	again, changed, err := gatewaySecretData(first, names, now.Add(24*time.Hour), certificateRenewBefore)
	if err != nil || changed || string(again[SecretKeyTLSCert]) != string(first[SecretKeyTLSCert]) {
		t.Fatalf("a good certificate was replaced (changed=%v, err=%v)", changed, err)
	}
	renamed, changed, _ := gatewaySecretData(first, append(names, "other"), now, certificateRenewBefore)
	if !changed || string(renamed[SecretKeyTokenKey]) != string(first[SecretKeyTokenKey]) {
		t.Fatal("new names must re-issue the certificate and keep the token key")
	}
	late, changed, _ := gatewaySecretData(first, names, now.Add(certificateLifetime-certificateRenewBefore+time.Hour), certificateRenewBefore)
	if !changed || string(late[SecretKeyTLSCert]) == string(first[SecretKeyTLSCert]) {
		t.Fatal("a certificate close to its end was kept")
	}
}

func TestRunConditions(t *testing.T) {
	now := metav1.Now()
	conds := runConditions(3, now, false, true, false, "volumes: 1 of 2 failed")
	if conds[0].Type != kbov1.ConditionComplete || conds[0].Status != metav1.ConditionFalse {
		t.Fatalf("Complete = %+v", conds[0])
	}
	if conds[1].Type != kbov1.ConditionFailed || conds[1].Status != metav1.ConditionTrue || conds[1].Message == "" || conds[1].ObservedGeneration != 3 {
		t.Fatalf("Failed = %+v", conds[1])
	}
}
