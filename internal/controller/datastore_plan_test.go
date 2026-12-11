package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

func node(name, kubelet string, labels map[string]string, ready bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{KubeletVersion: kubelet},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
		},
	}
}

func reader(t *testing.T, objects ...client.Object) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func env(plan *datastorePlan, name string) string {
	for _, e := range plan.Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

var (
	controlPlane = map[string]string{labelControlPlane: "true"}
	etcdMember   = map[string]string{labelControlPlane: "true", labelEtcdRole: "true"}
)

func TestPlanDatastoreK3sWithEmbeddedEtcd(t *testing.T) {
	r := reader(t,
		node("server-1", "v1.35.5+k3s1", etcdMember, true),
		node("server-0", "v1.35.5+k3s1", etcdMember, false),
		node("agent-0", "v1.35.5+k3s1", nil, true),
	)
	plan, err := planDatastore(context.Background(), r, &kbov1.EtcdBackupSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Distribution != kbov1.EtcdK3s || plan.Node != "server-1" || !plan.HostNetwork {
		t.Fatalf("plan = %+v, want K3s on the ready etcd member with host network", plan)
	}
	if env(plan, EnvDatastore) != datastoreEtcd || env(plan, EnvEtcdEndpoints) != localEtcdEndpoint {
		t.Fatalf("env = %+v", plan.Env)
	}
	if got := plan.Volumes[0].HostPath.Path; got != k3sServerDir+"/tls/etcd" {
		t.Fatalf("host path = %s", got)
	}
	if !plan.Mounts[0].ReadOnly {
		t.Fatal("the certificates are mounted writable")
	}
}

func TestPlanDatastoreK3sWithSQLite(t *testing.T) {
	r := reader(t, node("server-0", "v1.35.5+k3s1", controlPlane, true))
	plan, err := planDatastore(context.Background(), r, &kbov1.EtcdBackupSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Distribution != kbov1.EtcdK3s || plan.HostNetwork || env(plan, EnvDatastore) != datastoreSQLite {
		t.Fatalf("plan = %+v, want the SQLite database without host network", plan)
	}
	if !strings.HasSuffix(env(plan, EnvSQLitePath), "/db/state.db") {
		t.Fatalf("SQLite path = %s", env(plan, EnvSQLitePath))
	}
}

func TestPlanDatastoreKubeadm(t *testing.T) {
	etcdPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "etcd-cp-1", Namespace: "kube-system", Labels: map[string]string{"component": "etcd", "tier": "control-plane"}},
		Spec:       corev1.PodSpec{NodeName: "cp-1"},
	}
	r := reader(t, node("cp-0", "v1.35.0", controlPlane, true), node("cp-1", "v1.35.0", controlPlane, true), etcdPod)
	plan, err := planDatastore(context.Background(), r, &kbov1.EtcdBackupSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Distribution != kbov1.EtcdKubeadm || plan.Node != "cp-1" {
		t.Fatalf("plan = %+v, want Kubeadm on the node of the etcd pod", plan)
	}
	if env(plan, EnvEtcdCert) != EtcdTLSPath+"/healthcheck-client.crt" {
		t.Fatalf("client certificate = %s", env(plan, EnvEtcdCert))
	}
}

// The backup's status names the distribution. A kind cluster, whose nodes
// kubeadm sets up, reported none: its kubelet version carries no build
// suffix, and kubeadm leaves no mark on the nodes.
func TestClusterDistribution(t *testing.T) {
	staticPod := func(component string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: component + "-cp-0",
			Labels: map[string]string{"component": component, "tier": "control-plane"}}}
	}
	plain := []corev1.Node{*node("cp-0", "v1.37.0", controlPlane, true)}
	cases := []struct {
		name  string
		nodes []corev1.Node
		pods  []corev1.Pod
		want  string
	}{
		{"k3s", []corev1.Node{*node("server-0", "v1.35.5+k3s1", controlPlane, true)}, nil, "k3s"},
		{"RKE2, whose control plane is static Pods too", []corev1.Node{*node("server-0", "v1.35.5+rke2r1", controlPlane, true)},
			[]corev1.Pod{staticPod("kube-apiserver"), staticPod("etcd")}, "rke2"},
		{"kubeadm", plain, []corev1.Pod{staticPod("kube-apiserver"), staticPod("etcd"), staticPod("kube-scheduler")}, "kubeadm"},
		{"kubeadm with an external etcd", plain, []corev1.Pod{staticPod("kube-apiserver")}, "kubeadm"},
		{"only a scheduler pod", plain, []corev1.Pod{staticPod("kube-scheduler")}, ""},
		{"a managed control plane", []corev1.Node{*node("worker", "v1.35.0-eks-1", nil, true)}, nil, ""},
	}
	for _, tc := range cases {
		if got := clusterDistribution(tc.nodes, tc.pods); got != tc.want {
			t.Errorf("%s: distribution = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPlanDatastoreOfAManagedClusterIsSkipped(t *testing.T) {
	r := reader(t, node("worker", "v1.35.0-eks-1", nil, true))
	plan, err := planDatastore(context.Background(), r, &kbov1.EtcdBackupSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Skip == "" {
		t.Fatalf("plan = %+v, want a skip", plan)
	}
}

func TestPlanDatastoreFailures(t *testing.T) {
	r := reader(t, node("worker", "v1.35.0", nil, true))
	plan, err := planDatastore(context.Background(), r, &kbov1.EtcdBackupSpec{Distribution: kbov1.EtcdKubeadm})
	if err != nil || plan.Failure == "" {
		t.Fatalf("Kubeadm without control plane: plan = %+v, err = %v, want a failure", plan, err)
	}
	plan, err = planDatastore(context.Background(), r, &kbov1.EtcdBackupSpec{NodeSelector: map[string]string{"x": "y"}, Distribution: kbov1.EtcdK3s})
	if err != nil || plan.Failure == "" {
		t.Fatalf("a node selector nothing matches: plan = %+v, err = %v, want a failure", plan, err)
	}
}

func TestPlanDatastoreExternal(t *testing.T) {
	plan, err := planDatastore(context.Background(), reader(t), &kbov1.EtcdBackupSpec{
		Distribution: kbov1.EtcdExternal,
		Endpoints:    []string{"https://10.0.0.1:2379", "https://10.0.0.2:2379"},
		TLSSecretRef: &kbov1.SecretReference{Name: "etcd-client"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.HostNetwork || plan.Node != "" || env(plan, EnvEtcdEndpoints) != "https://10.0.0.1:2379,https://10.0.0.2:2379" {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.Volumes[0].Secret == nil || plan.Volumes[0].Secret.SecretName != "etcd-client" {
		t.Fatalf("volumes = %+v, want the TLS Secret", plan.Volumes)
	}
}
