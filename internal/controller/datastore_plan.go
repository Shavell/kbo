package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// Node labels and other facts the plan is derived from.
const (
	labelControlPlane = "node-role.kubernetes.io/control-plane"
	labelMaster       = "node-role.kubernetes.io/master"
	labelEtcdRole     = "node-role.kubernetes.io/etcd"
	// The labels kubeadm gives the static Pods of the control plane.
	labelComponent   = "component"
	labelTier        = "tier"
	tierControlPlane = "control-plane"

	k3sServerDir  = "/var/lib/rancher/k3s/server"
	rke2ServerDir = "/var/lib/rancher/rke2/server"
	kubeadmPKIDir = "/etc/kubernetes/pki/etcd"

	localEtcdEndpoint = "https://127.0.0.1:2379"

	// Values of EnvDatastore.
	datastoreEtcd   = "etcd"
	datastoreSQLite = "sqlite"
)

// datastorePlan says where and how the datastore agent runs. Exactly one
// of Skip, Failure and the pod settings is meaningful.
type datastorePlan struct {
	// Skip: there is no datastore this cluster lets kbo reach; not an error
	// when the distribution was detected, see docs/design.md §5.2.
	Skip string
	// Failure: the configured distribution cannot be backed up here.
	Failure string

	Distribution kbov1.EtcdDistribution
	Node         string
	HostNetwork  bool
	Env          []corev1.EnvVar
	Volumes      []corev1.Volume
	Mounts       []corev1.VolumeMount
}

// planDatastore resolves the distribution and picks the node.
func planDatastore(ctx context.Context, reader client.Reader, spec *kbov1.EtcdBackupSpec) (*datastorePlan, error) {
	distribution := spec.DistributionOrDefault()
	if distribution == kbov1.EtcdExternal {
		return externalPlan(spec), nil
	}
	var nodes corev1.NodeList
	if err := reader.List(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	var etcdPods corev1.PodList
	if distribution == kbov1.EtcdAuto || distribution == kbov1.EtcdKubeadm {
		if err := reader.List(ctx, &etcdPods, client.InNamespace("kube-system"),
			client.MatchingLabels{labelComponent: "etcd", labelTier: tierControlPlane}); err != nil {
			return nil, fmt.Errorf("list etcd pods: %w", err)
		}
	}
	if distribution == kbov1.EtcdAuto {
		switch {
		case kubeletBuild(nodes.Items, "+k3s"):
			distribution = kbov1.EtcdK3s
		case kubeletBuild(nodes.Items, "+rke2"):
			distribution = kbov1.EtcdRKE2
		case len(etcdPods.Items) > 0:
			distribution = kbov1.EtcdKubeadm
		default:
			return &datastorePlan{Skip: "no datastore found: the cluster is neither k3s, RKE2 nor set up with kubeadm, " +
				"so its control plane is not reachable from inside (a managed service, for example)"}, nil
		}
	}

	candidates := nodes.Items
	if len(spec.NodeSelector) > 0 {
		candidates = matching(candidates, spec.NodeSelector)
		if len(candidates) == 0 {
			return &datastorePlan{Failure: "no node matches spec.etcd.nodeSelector"}, nil
		}
	}
	plan := &datastorePlan{Distribution: distribution, HostNetwork: true}
	switch distribution {
	case kbov1.EtcdK3s, kbov1.EtcdRKE2:
		dir := k3sServerDir
		if distribution == kbov1.EtcdRKE2 {
			dir = rke2ServerDir
		}
		if etcd := matching(candidates, map[string]string{labelEtcdRole: "true"}); len(etcd) > 0 {
			plan.Node = pickNode(etcd)
			plan.etcdOnHost(dir+"/tls/etcd", "server-ca.crt", "client.crt", "client.key")
			return plan, nil
		}
		if distribution == kbov1.EtcdRKE2 {
			return &datastorePlan{Failure: "no node carries the label " + labelEtcdRole + "=true"}, nil
		}
		servers := controlPlanes(candidates)
		if len(servers) == 0 {
			return &datastorePlan{Failure: "no node carries the label " + labelControlPlane + "=true"}, nil
		}
		// A k3s server without embedded etcd keeps its state in SQLite (or
		// in an external database, which the agent finds out on the node).
		plan.Node, plan.HostNetwork = pickNode(servers), false
		server, serverMount := hostVolume("server", dir, ServerDataPath)
		work, workMount := tmpVolume("work", WorkPath)
		plan.Volumes, plan.Mounts = []corev1.Volume{server, work}, []corev1.VolumeMount{serverMount, workMount}
		plan.Env = []corev1.EnvVar{
			{Name: EnvDatastore, Value: datastoreSQLite},
			{Name: EnvSQLitePath, Value: ServerDataPath + "/db/state.db"},
			{Name: EnvWorkDir, Value: WorkPath},
		}
	case kbov1.EtcdKubeadm:
		var members []corev1.Node
		for _, pod := range etcdPods.Items {
			for _, node := range candidates {
				if node.Name == pod.Spec.NodeName {
					members = append(members, node)
				}
			}
		}
		if len(members) == 0 {
			members = controlPlanes(candidates)
		}
		if len(members) == 0 {
			return &datastorePlan{Failure: "no etcd pod in kube-system and no node with the label " + labelControlPlane}, nil
		}
		plan.Node = pickNode(members)
		plan.etcdOnHost(kubeadmPKIDir, "ca.crt", "healthcheck-client.crt", "healthcheck-client.key")
	}
	return plan, nil
}

// etcdOnHost configures the plan for an etcd member on the pod's node: the
// local endpoint and the certificates from a directory of the node.
func (p *datastorePlan) etcdOnHost(tlsDir, ca, cert, key string) {
	volume, mount := hostVolume("etcd-tls", tlsDir, EtcdTLSPath)
	p.Volumes, p.Mounts = []corev1.Volume{volume}, []corev1.VolumeMount{mount}
	p.Env = []corev1.EnvVar{
		{Name: EnvDatastore, Value: datastoreEtcd},
		{Name: EnvEtcdEndpoints, Value: localEtcdEndpoint},
		{Name: EnvEtcdCACert, Value: EtcdTLSPath + "/" + ca},
		{Name: EnvEtcdCert, Value: EtcdTLSPath + "/" + cert},
		{Name: EnvEtcdKey, Value: EtcdTLSPath + "/" + key},
	}
}

// externalPlan is the plan for an etcd reached over the network.
func externalPlan(spec *kbov1.EtcdBackupSpec) *datastorePlan {
	plan := &datastorePlan{
		Distribution: kbov1.EtcdExternal,
		Env: []corev1.EnvVar{
			{Name: EnvDatastore, Value: datastoreEtcd},
			{Name: EnvEtcdEndpoints, Value: strings.Join(spec.Endpoints, ",")},
		},
	}
	if spec.TLSSecretRef != nil {
		plan.Volumes = []corev1.Volume{{Name: "etcd-tls", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: spec.TLSSecretRef.Name, DefaultMode: ptr.To[int32](0o440)},
		}}}
		plan.Mounts = []corev1.VolumeMount{{Name: "etcd-tls", MountPath: EtcdTLSPath, ReadOnly: true}}
		plan.Env = append(plan.Env,
			corev1.EnvVar{Name: EnvEtcdCACert, Value: EtcdTLSPath + "/" + SecretKeyCACert},
			corev1.EnvVar{Name: EnvEtcdCert, Value: EtcdTLSPath + "/" + SecretKeyTLSCert},
			corev1.EnvVar{Name: EnvEtcdKey, Value: EtcdTLSPath + "/" + SecretKeyTLSKey},
		)
	}
	return plan
}

// kubeletBuild reports whether a node's kubelet version carries the build
// suffix of a distribution, such as "+k3s" in "v1.35.5+k3s1".
func kubeletBuild(nodes []corev1.Node, suffix string) bool {
	return slices.ContainsFunc(nodes, func(n corev1.Node) bool {
		return strings.Contains(n.Status.NodeInfo.KubeletVersion, suffix)
	})
}

// matching returns the nodes that carry every label of the selector.
func matching(nodes []corev1.Node, selector map[string]string) []corev1.Node {
	sel := labels.SelectorFromSet(selector)
	var out []corev1.Node
	for _, n := range nodes {
		if sel.Matches(labels.Set(n.Labels)) {
			out = append(out, n)
		}
	}
	return out
}

// controlPlanes returns the nodes labelled as control plane, under the
// current label or its predecessor.
func controlPlanes(nodes []corev1.Node) []corev1.Node {
	var out []corev1.Node
	for _, n := range nodes {
		_, current := n.Labels[labelControlPlane]
		_, former := n.Labels[labelMaster]
		if current || former {
			out = append(out, n)
		}
	}
	return out
}

// pickNode chooses one node: a ready one when there is one, and always the
// same for the same set, by name.
func pickNode(nodes []corev1.Node) string {
	sorted := slices.Clone(nodes)
	slices.SortFunc(sorted, func(a, b corev1.Node) int {
		if ra, rb := nodeReady(&a), nodeReady(&b); ra != rb {
			if ra {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return sorted[0].Name
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// clusterDistribution names the distribution of the cluster for the
// backup's status: k3s and RKE2 by the nodes' kubelet versions, kubeadm by
// the static Pods of its control plane, the pods of kube-system labelled
// tier=control-plane (controlPlanePods), of which the API server or etcd
// must be one.
func clusterDistribution(nodes []corev1.Node, controlPlanePods []corev1.Pod) string {
	switch {
	case kubeletBuild(nodes, "+k3s"):
		return "k3s"
	case kubeletBuild(nodes, "+rke2"):
		return "rke2"
	case slices.ContainsFunc(controlPlanePods, func(p corev1.Pod) bool {
		component := p.Labels[labelComponent]
		return p.Labels[labelTier] == tierControlPlane && (component == "kube-apiserver" || component == "etcd")
	}):
		return "kubeadm"
	}
	return ""
}
