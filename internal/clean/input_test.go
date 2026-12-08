package clean

import (
	"reflect"
	"testing"

	"sigs.k8s.io/yaml"
)

// everyRule is an object that every general rule and the rules of its kind
// change.
const everyRule = `
apiVersion: v1
kind: Pod
metadata:
  name: web
  generateName: web-
  uid: 0b1c
  managedFields:
  - manager: kubectl
  ownerReferences:
  - {apiVersion: v1, kind: Node, name: n, uid: 9f}
  finalizers: [foregroundDeletion, example.com/keep]
  annotations: {deployment.kubernetes.io/revision: "1", example.com/drop: x}
  labels: {example.com/drop: x}
spec:
  nodeName: node-1
  serviceAccount: web
  serviceAccountName: web
  containers:
  - name: web
    volumeMounts:
    - {name: kube-api-access-x7k2p, mountPath: /var/run/secrets/kubernetes.io/serviceaccount}
  volumes:
  - name: kube-api-access-x7k2p
    projected: {sources: []}
  tolerations:
  - {key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: 300}
  template:
    metadata: {creationTimestamp: null}
status: {phase: Running}
`

func TestObjectDoesNotModifyItsInput(t *testing.T) {
	in := yamlObject(t, everyRule)
	untouched := yamlObject(t, everyRule)
	opts := Options{RemoveAnnotations: []string{"example.com/*"}, RemoveLabels: []string{"example.com/drop"}}

	got := Object(in, opts)

	if !reflect.DeepEqual(in, untouched) {
		inYAML, _ := yaml.Marshal(in)
		t.Fatalf("Object modified its input, which is now\n%s", inYAML)
	}
	want := yamlObject(t, `
apiVersion: v1
kind: Pod
metadata:
  name: web
  finalizers: [example.com/keep]
spec:
  serviceAccountName: web
  containers:
  - name: web
  template:
    metadata: {}
`)
	if !reflect.DeepEqual(got, want) {
		gotYAML, _ := yaml.Marshal(got)
		t.Fatalf("Object =\n%s\nwhich is not the object with every rule applied", gotYAML)
	}
}

func TestObjectReturnsACopyThatSharesNothingWithItsInput(t *testing.T) {
	in := yamlObject(t, `{apiVersion: v1, kind: ConfigMap, metadata: {name: app, labels: {app: shop}}, data: {key: value}, list: [{a: 1}]}`)
	untouched := yamlObject(t, `{apiVersion: v1, kind: ConfigMap, metadata: {name: app, labels: {app: shop}}, data: {key: value}, list: [{a: 1}]}`)

	got := Object(in, Options{})
	got["data"].(map[string]any)["key"] = "changed"
	got["metadata"].(map[string]any)["labels"].(map[string]any)["app"] = "changed"
	got["list"].([]any)[0].(map[string]any)["a"] = "changed"

	if !reflect.DeepEqual(in, untouched) {
		t.Fatalf("a change of the result reached the input: %v", in)
	}
}

func TestObjectLeavesUnexpectedShapesAlone(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"metadata is a string", `{apiVersion: v1, kind: ConfigMap, metadata: text}`},
		{"metadata is a list", `{apiVersion: v1, kind: ConfigMap, metadata: [uid, name]}`},
		{"annotations are a list", `{apiVersion: v1, kind: ConfigMap, metadata: {name: a, annotations: [deployment.kubernetes.io/revision]}}`},
		{"labels are a string", `{apiVersion: v1, kind: ConfigMap, metadata: {name: a, labels: text}}`},
		{"finalizers are a map", `{apiVersion: v1, kind: ConfigMap, metadata: {name: a, finalizers: {orphan: true}}}`},
		{"finalizers hold other things than strings", `{apiVersion: v1, kind: ConfigMap, metadata: {name: a, finalizers: [1, {orphan: true}, null]}}`},
		{"the name is a number", `{apiVersion: v1, kind: ConfigMap, metadata: {name: 7, generateName: app-}}`},
		{"apiVersion and kind are not strings", `{apiVersion: 1, kind: [Service], spec: {clusterIP: 10.0.0.1}}`},
		{"a Service whose spec is a string", `{apiVersion: v1, kind: Service, spec: text}`},
		{"a Service whose addresses are maps", `{apiVersion: v1, kind: Service, spec: {clusterIP: None, clusterIPs: {a: b}, ipFamilies: {a: b}, ipFamilyPolicy: [SingleStack]}}`},
		{"a Pod whose spec is a list", `{apiVersion: v1, kind: Pod, spec: [nodeName]}`},
		{"a Pod whose volumes are a map", `{apiVersion: v1, kind: Pod, spec: {volumes: {name: kube-api-access-x}, containers: text, tolerations: text}}`},
		{"a Pod whose volumes and containers hold strings", `{apiVersion: v1, kind: Pod, spec: {volumes: [kube-api-access-x, 3], containers: [a, {volumeMounts: [kube-api-access-x, {name: 5}]}], tolerations: [a, null]}}`},
		{"a Pod whose token volume is not projected", `{apiVersion: v1, kind: Pod, spec: {volumes: [{name: kube-api-access-x, projected: text}]}}`},
		{"a claim whose spec is a list", `{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: a}, spec: [volumeName]}`},
		{"a volume whose claimRef is a string", `{apiVersion: v1, kind: PersistentVolume, spec: {claimRef: shop/data}}`},
		{"a Job whose template is a string", `{apiVersion: batch/v1, kind: Job, spec: {manualSelector: true, selector: text, template: text}}`},
		{"a Job whose template labels are a list", `{apiVersion: batch/v1, kind: Job, spec: {template: {metadata: {labels: [controller-uid]}}}}`},
		{"a Secret whose type is a list", `{apiVersion: v1, kind: Secret, type: [kubernetes.io/service-account-token], data: {token: eA==}}`},
		{"a Namespace whose spec is a string", `{apiVersion: v1, kind: Namespace, spec: finalizers}`},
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

func TestObjectAcceptsValuesThatAreNotJSON(t *testing.T) {
	in := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]any{"name": "web", "uid": 7, "labels": map[string]string{"app": "web"}},
		"spec": map[string]any{
			"nodeName":    []string{"node-1"},
			"tolerations": []any{map[string]any{"key": "node.kubernetes.io/not-ready", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 300}},
			"volumes":     []map[string]any{{"name": "kube-api-access-x"}},
			"weight":      int32(3),
		},
	}

	got := Object(in, Options{})

	want := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]any{"name": "web", "labels": map[string]string{"app": "web"}},
		"spec": map[string]any{
			"volumes": []map[string]any{{"name": "kube-api-access-x"}},
			"weight":  int32(3),
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Object = %v, want %v", got, want)
	}
}

func TestObjectOfNilIsNil(t *testing.T) {
	if got := Object(nil, Options{}); got != nil {
		t.Fatalf("Object(nil) = %v, want nil", got)
	}
}
