package clean

import (
	"reflect"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestObjectCleansAPersistentVolumeClaim(t *testing.T) {
	for _, tc := range []testCase{
		{
			name: "volumeName of a provisioned claim goes",
			in: `
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
  annotations:
    volume.kubernetes.io/storage-provisioner: example.com/disk
spec:
  storageClassName: fast
  volumeName: pvc-0b1c
`,
			want: `
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: data}
spec:
  storageClassName: fast
`,
		},
		{
			name: "the beta provisioner annotation counts as well",
			in: `
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
  annotations:
    volume.beta.kubernetes.io/storage-provisioner: example.com/disk
    team: payments
spec:
  volumeName: pvc-0b1c
`,
			want: `
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
  annotations: {team: payments}
spec: {}
`,
		},
		{
			name: "volumeName of a claim bound by hand stays",
			in: `
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
  annotations:
    pv.kubernetes.io/bind-completed: "yes"
spec:
  volumeName: archive-disk
`,
			want: `
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: data}
spec:
  volumeName: archive-disk
`,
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

func TestObjectCleansAPersistentVolume(t *testing.T) {
	in := `
apiVersion: v1
kind: PersistentVolume
metadata: {name: archive-disk}
spec:
  capacity: {storage: 10Gi}
  claimRef:
    apiVersion: v1
    kind: PersistentVolumeClaim
    namespace: shop
    name: data
    uid: 0b1c
    resourceVersion: "812"
`
	want := `
apiVersion: v1
kind: PersistentVolume
metadata: {name: archive-disk}
spec:
  capacity: {storage: 10Gi}
  claimRef:
    apiVersion: v1
    kind: PersistentVolumeClaim
    namespace: shop
    name: data
`
	got := Object(yamlObject(t, in), Options{})
	if !reflect.DeepEqual(got, yamlObject(t, want)) {
		gotYAML, _ := yaml.Marshal(got)
		t.Fatalf("Object =\n%s\nwant\n%s", gotYAML, want)
	}
}

func TestObjectCleansAJob(t *testing.T) {
	for _, tc := range []testCase{
		{
			name: "the generated selector and its template labels go",
			in: `
apiVersion: batch/v1
kind: Job
metadata: {name: report}
spec:
  selector:
    matchLabels: {batch.kubernetes.io/controller-uid: 0b1c}
  template:
    metadata:
      labels:
        app: report
        controller-uid: 0b1c
        batch.kubernetes.io/controller-uid: 0b1c
        job-name: report
        batch.kubernetes.io/job-name: report
    spec: {restartPolicy: Never}
`,
			want: `
apiVersion: batch/v1
kind: Job
metadata: {name: report}
spec:
  template:
    metadata:
      labels:
        app: report
        job-name: report
        batch.kubernetes.io/job-name: report
    spec: {restartPolicy: Never}
`,
		},
		{
			name: "template labels left empty are dropped",
			in: `
apiVersion: batch/v1
kind: Job
metadata: {name: report}
spec:
  template:
    metadata:
      name: report
      labels: {controller-uid: 0b1c}
`,
			want: `
apiVersion: batch/v1
kind: Job
metadata: {name: report}
spec:
  template:
    metadata: {name: report}
`,
		},
		{
			name: "a Job with a manual selector is left alone",
			in: `
apiVersion: batch/v1
kind: Job
metadata: {name: report}
spec:
  manualSelector: true
  selector:
    matchLabels: {controller-uid: mine}
  template:
    metadata:
      labels: {controller-uid: mine}
`,
			want: `
apiVersion: batch/v1
kind: Job
metadata: {name: report}
spec:
  manualSelector: true
  selector:
    matchLabels: {controller-uid: mine}
  template:
    metadata:
      labels: {controller-uid: mine}
`,
		},
		{
			name: "manualSelector false is the default",
			in:   `{apiVersion: batch/v1, kind: Job, metadata: {name: report}, spec: {manualSelector: false, selector: {matchLabels: {controller-uid: 0b1c}}}}`,
			want: `{apiVersion: batch/v1, kind: Job, metadata: {name: report}, spec: {manualSelector: false}}`,
		},
		{
			name: "the job template of a CronJob is not a Job",
			in: `
apiVersion: batch/v1
kind: CronJob
metadata: {name: report}
spec:
  jobTemplate:
    spec:
      selector: {matchLabels: {app: report}}
      template:
        metadata:
          labels: {controller-uid: mine}
`,
			want: `
apiVersion: batch/v1
kind: CronJob
metadata: {name: report}
spec:
  jobTemplate:
    spec:
      selector: {matchLabels: {app: report}}
      template:
        metadata:
          labels: {controller-uid: mine}
`,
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

func TestObjectCleansASecret(t *testing.T) {
	for _, tc := range []testCase{
		{
			name: "a service account token loses its data and the account's uid",
			in: `
apiVersion: v1
kind: Secret
metadata:
  name: builder-token
  annotations:
    kubernetes.io/service-account.name: builder
    kubernetes.io/service-account.uid: 0b1c
type: kubernetes.io/service-account-token
data: {token: ZXlK, ca.crt: LS0t, namespace: c2hvcA==}
`,
			want: `
apiVersion: v1
kind: Secret
metadata:
  name: builder-token
  annotations:
    kubernetes.io/service-account.name: builder
type: kubernetes.io/service-account-token
`,
		},
		{
			name: "a token whose only annotation was the uid loses the annotations",
			in: `
apiVersion: v1
kind: Secret
metadata:
  name: builder-token
  annotations: {kubernetes.io/service-account.uid: 0b1c}
type: kubernetes.io/service-account-token
`,
			want: `
apiVersion: v1
kind: Secret
metadata: {name: builder-token}
type: kubernetes.io/service-account-token
`,
		},
		{
			name: "any other Secret keeps its data and annotations",
			in: `
apiVersion: v1
kind: Secret
metadata:
  name: registry
  annotations: {kubernetes.io/service-account.uid: 0b1c}
type: Opaque
data: {password: c2VjcmV0}
`,
			want: `
apiVersion: v1
kind: Secret
metadata:
  name: registry
  annotations: {kubernetes.io/service-account.uid: 0b1c}
type: Opaque
data: {password: c2VjcmV0}
`,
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

func TestObjectCleansAServiceAccount(t *testing.T) {
	in := `
apiVersion: v1
kind: ServiceAccount
metadata: {name: builder}
secrets:
- name: builder-token-x7k2p
imagePullSecrets:
- name: registry
automountServiceAccountToken: false
`
	want := `
apiVersion: v1
kind: ServiceAccount
metadata: {name: builder}
imagePullSecrets:
- name: registry
automountServiceAccountToken: false
`
	got := Object(yamlObject(t, in), Options{})
	if !reflect.DeepEqual(got, yamlObject(t, want)) {
		gotYAML, _ := yaml.Marshal(got)
		t.Fatalf("Object =\n%s\nwant\n%s", gotYAML, want)
	}
}

func TestObjectCleansANamespace(t *testing.T) {
	for _, tc := range []testCase{
		{
			name: "spec.finalizers go, and the spec with them",
			in:   `{apiVersion: v1, kind: Namespace, metadata: {name: shop}, spec: {finalizers: [kubernetes]}, status: {phase: Active}}`,
			want: `{apiVersion: v1, kind: Namespace, metadata: {name: shop}}`,
		},
		{
			name: "anything else in the spec stays",
			in:   `{apiVersion: v1, kind: Namespace, metadata: {name: shop}, spec: {finalizers: [kubernetes], other: 1}}`,
			want: `{apiVersion: v1, kind: Namespace, metadata: {name: shop}, spec: {other: 1}}`,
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

func TestObjectAppliesKindRulesOnlyToTheKindOfThatGroup(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"a Service of another group", `{apiVersion: serving.example.com/v1, kind: Service, metadata: {name: web}, spec: {clusterIP: 10.0.0.1, healthCheckNodePort: 1}}`},
		{"a Pod of another group", `{apiVersion: example.com/v1, kind: Pod, metadata: {name: web}, spec: {nodeName: node-1}}`},
		{"a Job of another group", `{apiVersion: example.com/v1, kind: Job, metadata: {name: report}, spec: {selector: {matchLabels: {a: b}}}}`},
		{"a Job-like kind of the core group", `{apiVersion: v1, kind: Job, metadata: {name: report}, spec: {selector: {matchLabels: {a: b}}}}`},
		{"a Secret of another group", `{apiVersion: example.com/v1, kind: Secret, metadata: {name: s}, type: kubernetes.io/service-account-token, data: {a: b}}`},
		{"a ServiceAccount of another group", `{apiVersion: example.com/v1, kind: ServiceAccount, metadata: {name: s}, secrets: [{name: a}]}`},
		{"a Namespace of another group", `{apiVersion: example.com/v1, kind: Namespace, metadata: {name: s}, spec: {finalizers: [a]}}`},
		{"a PersistentVolume of another group", `{apiVersion: example.com/v1, kind: PersistentVolume, metadata: {name: s}, spec: {claimRef: {uid: 0b1c}}}`},
		{"a claim of another group", `{apiVersion: example.com/v1, kind: PersistentVolumeClaim, metadata: {name: s, annotations: {team: a}}, spec: {volumeName: v}}`},
		{"a kind in other letters", `{apiVersion: v1, kind: service, metadata: {name: web}, spec: {clusterIP: 10.0.0.1}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Object(yamlObject(t, tc.in), Options{})
			if want := yamlObject(t, tc.in); !reflect.DeepEqual(got, want) {
				gotYAML, _ := yaml.Marshal(got)
				t.Fatalf("Object =\n%s\nwant it unchanged:\n%s", gotYAML, tc.in)
			}
		})
	}
}
