package clean

import (
	"reflect"
	"testing"

	"sigs.k8s.io/yaml"
)

// testCase is one object before and after cleaning, as YAML.
type testCase struct {
	name string
	opts Options
	in   string
	want string
}

func yamlObject(t *testing.T, text string) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := yaml.Unmarshal([]byte(text), &obj); err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestObjectAppliesTheGeneralRules(t *testing.T) {
	for _, tc := range []testCase{
		{
			name: "server-maintained metadata goes",
			in: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app
  namespace: shop
  uid: 0b1c
  resourceVersion: "42"
  generation: 3
  creationTimestamp: "2026-11-01T10:00:00Z"
  deletionTimestamp: "2026-11-02T10:00:00Z"
  deletionGracePeriodSeconds: 30
  selfLink: /api/v1/namespaces/shop/configmaps/app
  managedFields:
  - manager: kubectl
  ownerReferences:
  - {apiVersion: v1, kind: Pod, name: owner, uid: 9f}
  labels: {app: shop}
data: {key: value}
`,
			want: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app
  namespace: shop
  labels: {app: shop}
data: {key: value}
`,
		},
		{
			name: "generateName goes when a name is set",
			in:   `{apiVersion: v1, kind: ConfigMap, metadata: {name: app-x7k2p, generateName: app-}}`,
			want: `{apiVersion: v1, kind: ConfigMap, metadata: {name: app-x7k2p}}`,
		},
		{
			name: "generateName stays without a name",
			in:   `{apiVersion: v1, kind: ConfigMap, metadata: {generateName: app-}}`,
			want: `{apiVersion: v1, kind: ConfigMap, metadata: {generateName: app-}}`,
		},
		{
			name: "finalizers of the control plane go, others stay",
			in: `
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
  finalizers:
  - kubernetes.io/pvc-protection
  - example.com/keep
  - kubernetes.io/pv-protection
  - foregroundDeletion
  - orphan
`,
			want: `
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
  finalizers: [example.com/keep]
`,
		},
		{
			name: "finalizers left empty are dropped",
			in:   `{apiVersion: v1, kind: PersistentVolume, metadata: {name: pv, finalizers: [kubernetes.io/pv-protection]}}`,
			want: `{apiVersion: v1, kind: PersistentVolume, metadata: {name: pv}}`,
		},
		{
			name: "bookkeeping annotations go, others stay",
			in: `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  annotations:
    kubectl.kubernetes.io/last-applied-configuration: '{"kind":"Deployment"}'
    deployment.kubernetes.io/revision: "7"
    control-plane.alpha.kubernetes.io/leader: '{"holderIdentity":"a"}'
    pv.kubernetes.io/bind-completed: "yes"
    pv.kubernetes.io/bound-by-controller: "yes"
    volume.kubernetes.io/selected-node: node-1
    volume.kubernetes.io/storage-provisioner: example.com/disk
    volume.beta.kubernetes.io/storage-provisioner: example.com/disk
    team: payments
`,
			want: `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  annotations: {team: payments}
`,
		},
		{
			name: "annotations left empty are dropped",
			in:   `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web, annotations: {deployment.kubernetes.io/revision: "2"}}}`,
			want: `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}}`,
		},
		{
			name: "empty annotations and labels are dropped",
			in:   `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web, annotations: {}, labels: {}}}`,
			want: `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}}`,
		},
		{
			name: "status goes",
			in:   `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {replicas: 2}, status: {readyReplicas: 2}}`,
			want: `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {replicas: 2}}`,
		},
		{
			name: "null creationTimestamps of templates go",
			in: `
apiVersion: batch/v1
kind: CronJob
metadata: {name: report}
spec:
  jobTemplate:
    metadata: {creationTimestamp: null}
    spec:
      template:
        metadata:
          creationTimestamp: null
          labels: {app: report}
  volumeClaimTemplates:
  - metadata: {name: data, creationTimestamp: null}
`,
			want: `
apiVersion: batch/v1
kind: CronJob
metadata: {name: report}
spec:
  jobTemplate:
    metadata: {}
    spec:
      template:
        metadata:
          labels: {app: report}
  volumeClaimTemplates:
  - metadata: {name: data}
`,
		},
		{
			name: "a template timestamp that is set stays",
			in: `
apiVersion: example.com/v1
kind: Snapshot
metadata: {name: s}
spec:
  source:
    metadata: {creationTimestamp: "2026-01-01T00:00:00Z"}
`,
			want: `
apiVersion: example.com/v1
kind: Snapshot
metadata: {name: s}
spec:
  source:
    metadata: {creationTimestamp: "2026-01-01T00:00:00Z"}
`,
		},
		{
			name: "an object without metadata",
			in:   `{kind: Thing, status: {ok: true}}`,
			want: `{kind: Thing}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Object(yamlObject(t, tc.in), tc.opts)
			if want := yamlObject(t, tc.want); !reflect.DeepEqual(got, want) {
				gotYAML, _ := yaml.Marshal(got)
				t.Fatalf("Object =\n%s\nwant\n%s", gotYAML, tc.want)
			}
		})
	}
}

func TestObjectAppliesTheOptions(t *testing.T) {
	for _, tc := range []testCase{
		{
			name: "KeepStatus keeps the status",
			opts: Options{KeepStatus: true},
			in:   `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web, uid: 1a}, status: {readyReplicas: 2}}`,
			want: `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, status: {readyReplicas: 2}}`,
		},
		{
			name: "RemoveAnnotations removes a key",
			opts: Options{RemoveAnnotations: []string{"example.com/synced-at"}},
			in: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app
  annotations:
    example.com/synced-at: "2026-11-01"
    example.com/synced-at-first: "2026-01-01"
`,
			want: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app
  annotations:
    example.com/synced-at-first: "2026-01-01"
`,
		},
		{
			name: "RemoveAnnotations removes every key with a prefix",
			opts: Options{RemoveAnnotations: []string{"sync.example.com/*"}},
			in: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app
  annotations:
    sync.example.com/at: "2026-11-01"
    sync.example.com/by: controller
    sync.example.org/at: "2026-11-01"
`,
			want: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app
  annotations:
    sync.example.org/at: "2026-11-01"
`,
		},
		{
			name: "RemoveAnnotations does not touch labels",
			opts: Options{RemoveAnnotations: []string{"team"}},
			in:   `{apiVersion: v1, kind: ConfigMap, metadata: {name: app, annotations: {team: a}, labels: {team: a}}}`,
			want: `{apiVersion: v1, kind: ConfigMap, metadata: {name: app, labels: {team: a}}}`,
		},
		{
			name: "RemoveLabels removes a key and every key with a prefix",
			opts: Options{RemoveLabels: []string{"pod-template-hash", "sync.example.com/*"}},
			in: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app
  labels:
    app: shop
    pod-template-hash: 5d4f8
    sync.example.com/instance: a
    sync.example.com/revision: "4"
`,
			want: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app
  labels: {app: shop}
`,
		},
		{
			name: "RemoveLabels does not touch annotations or template labels",
			opts: Options{RemoveLabels: []string{"team"}},
			in: `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, annotations: {team: a}, labels: {team: a}}
spec:
  template:
    metadata:
      labels: {team: a}
`,
			want: `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, annotations: {team: a}}
spec:
  template:
    metadata:
      labels: {team: a}
`,
		},
		{
			name: "a lone star removes every key",
			opts: Options{RemoveLabels: []string{"*"}},
			in:   `{apiVersion: v1, kind: ConfigMap, metadata: {name: app, labels: {app: shop, tier: web}}}`,
			want: `{apiVersion: v1, kind: ConfigMap, metadata: {name: app}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Object(yamlObject(t, tc.in), tc.opts)
			if want := yamlObject(t, tc.want); !reflect.DeepEqual(got, want) {
				gotYAML, _ := yaml.Marshal(got)
				t.Fatalf("Object =\n%s\nwant\n%s", gotYAML, tc.want)
			}
		})
	}
}
