package clean

import (
	"encoding/json"
	"reflect"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestObjectCleansAPod(t *testing.T) {
	for _, tc := range []testCase{
		{
			name: "the node assignment goes",
			in:   `{apiVersion: v1, kind: Pod, metadata: {name: web}, spec: {nodeName: node-1, nodeSelector: {disk: ssd}}}`,
			want: `{apiVersion: v1, kind: Pod, metadata: {name: web}, spec: {nodeSelector: {disk: ssd}}}`,
		},
		{
			name: "serviceAccount goes next to serviceAccountName",
			in:   `{apiVersion: v1, kind: Pod, metadata: {name: web}, spec: {serviceAccount: web, serviceAccountName: web}}`,
			want: `{apiVersion: v1, kind: Pod, metadata: {name: web}, spec: {serviceAccountName: web}}`,
		},
		{
			name: "serviceAccount stays when it alone names the account",
			in:   `{apiVersion: v1, kind: Pod, metadata: {name: web}, spec: {serviceAccount: web}}`,
			want: `{apiVersion: v1, kind: Pod, metadata: {name: web}, spec: {serviceAccount: web}}`,
		},
		{
			name: "the token volume goes with its mounts in every kind of container",
			in: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  initContainers:
  - name: init
    volumeMounts:
    - {name: kube-api-access-x7k2p, mountPath: /var/run/secrets/kubernetes.io/serviceaccount, readOnly: true}
  containers:
  - name: web
    volumeMounts:
    - {name: data, mountPath: /data}
    - {name: kube-api-access-x7k2p, mountPath: /var/run/secrets/kubernetes.io/serviceaccount, readOnly: true}
  - name: sidecar
    volumeMounts:
    - {name: kube-api-access-x7k2p, mountPath: /var/run/secrets/kubernetes.io/serviceaccount, readOnly: true}
  ephemeralContainers:
  - name: debug
    volumeMounts:
    - {name: kube-api-access-x7k2p, mountPath: /var/run/secrets/kubernetes.io/serviceaccount, readOnly: true}
  volumes:
  - name: data
    emptyDir: {}
  - name: kube-api-access-x7k2p
    projected:
      sources:
      - serviceAccountToken: {path: token, expirationSeconds: 3607}
`,
			want: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  initContainers:
  - name: init
  containers:
  - name: web
    volumeMounts:
    - {name: data, mountPath: /data}
  - name: sidecar
  ephemeralContainers:
  - name: debug
  volumes:
  - name: data
    emptyDir: {}
`,
		},
		{
			name: "volumes left empty are dropped",
			in: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: web
  volumes:
  - name: kube-api-access-x7k2p
    projected: {sources: []}
`,
			want: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: web
`,
		},
		{
			name: "a volume of that name that is not projected stays with its mounts",
			in: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: web
    volumeMounts:
    - {name: kube-api-access-mine, mountPath: /token}
  volumes:
  - name: kube-api-access-mine
    secret: {secretName: token}
`,
			want: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: web
    volumeMounts:
    - {name: kube-api-access-mine, mountPath: /token}
  volumes:
  - name: kube-api-access-mine
    secret: {secretName: token}
`,
		},
		{
			name: "a projected volume of another name stays",
			in: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: web
    volumeMounts:
    - {name: identity, mountPath: /identity}
  volumes:
  - name: identity
    projected: {sources: []}
`,
			want: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: web
    volumeMounts:
    - {name: identity, mountPath: /identity}
  volumes:
  - name: identity
    projected: {sources: []}
`,
		},
		{
			name: "the two default tolerations go, others stay",
			in: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  tolerations:
  - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: 300}
  - {key: dedicated, operator: Equal, value: batch, effect: NoSchedule}
  - {key: node.kubernetes.io/unreachable, operator: Exists, effect: NoExecute, tolerationSeconds: 300}
`,
			want: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  tolerations:
  - {key: dedicated, operator: Equal, value: batch, effect: NoSchedule}
`,
		},
		{
			name: "tolerations left empty are dropped",
			in: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers: [{name: web}]
  tolerations:
  - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: 300}
  - {key: node.kubernetes.io/unreachable, operator: Exists, effect: NoExecute, tolerationSeconds: 300}
`,
			want: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers: [{name: web}]
`,
		},
		{
			name: "a toleration that differs from the default in any field stays",
			in: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  tolerations:
  - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: 30}
  - {key: node.kubernetes.io/unreachable, operator: Exists, effect: NoExecute}
  - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoSchedule, tolerationSeconds: 300}
  - {key: node.kubernetes.io/unreachable, operator: Equal, effect: NoExecute, tolerationSeconds: 300}
  - {key: node.kubernetes.io/unreachable, operator: Exists, effect: NoExecute, tolerationSeconds: 300, value: x}
  - {key: node.kubernetes.io/disk-pressure, operator: Exists, effect: NoExecute, tolerationSeconds: 300}
  - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: "300"}
`,
			want: `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  tolerations:
  - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: 30}
  - {key: node.kubernetes.io/unreachable, operator: Exists, effect: NoExecute}
  - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoSchedule, tolerationSeconds: 300}
  - {key: node.kubernetes.io/unreachable, operator: Equal, effect: NoExecute, tolerationSeconds: 300}
  - {key: node.kubernetes.io/unreachable, operator: Exists, effect: NoExecute, tolerationSeconds: 300, value: x}
  - {key: node.kubernetes.io/disk-pressure, operator: Exists, effect: NoExecute, tolerationSeconds: 300}
  - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: "300"}
`,
		},
		{
			name: "a pod template is not a Pod",
			in: `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  template:
    spec:
      nodeName: node-1
      serviceAccount: web
      serviceAccountName: web
      containers:
      - name: web
        volumeMounts:
        - {name: kube-api-access-mine, mountPath: /token}
      volumes:
      - name: kube-api-access-mine
        projected: {sources: []}
      tolerations:
      - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: 300}
`,
			want: `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  template:
    spec:
      nodeName: node-1
      serviceAccount: web
      serviceAccountName: web
      containers:
      - name: web
        volumeMounts:
        - {name: kube-api-access-mine, mountPath: /token}
      volumes:
      - name: kube-api-access-mine
        projected: {sources: []}
      tolerations:
      - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: 300}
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

func TestObjectRecognisesTheDefaultTolerationInEveryNumberForm(t *testing.T) {
	for _, seconds := range []any{int64(300), float64(300), 300, json.Number("300")} {
		in := map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"spec": map[string]any{
				"tolerations": []any{map[string]any{
					"key": "node.kubernetes.io/unreachable", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": seconds,
				}},
			},
		}
		got := Object(in, Options{})
		if _, kept := got["spec"].(map[string]any)["tolerations"]; kept {
			t.Errorf("the default toleration with tolerationSeconds %T(%v) was kept", seconds, seconds)
		}
	}
}
