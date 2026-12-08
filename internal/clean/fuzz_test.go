package clean

import (
	"encoding/json"
	"reflect"
	"testing"
)

// FuzzObject feeds Object arbitrary JSON objects: it must not panic, must
// not modify its input and must give the same answer for the same input.
func FuzzObject(f *testing.F) {
	for _, seed := range []string{
		`{}`,
		`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a","uid":"1","managedFields":[{}],"annotations":{"deployment.kubernetes.io/revision":"1"},"labels":{"a":"b"},"finalizers":["orphan","x"]},"status":{}}`,
		`{"apiVersion":"v1","kind":"Service","spec":{"clusterIP":"10.0.0.1","clusterIPs":["10.0.0.1"],"healthCheckNodePort":1,"ipFamilies":["IPv4"],"ipFamilyPolicy":"SingleStack"}}`,
		`{"apiVersion":"v1","kind":"Service","spec":{"clusterIP":"None","clusterIPs":["None"]}}`,
		`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p","generateName":"p-"},"spec":{"nodeName":"n","serviceAccount":"a","serviceAccountName":"a","containers":[{"volumeMounts":[{"name":"kube-api-access-x"}]}],"initContainers":[null],"ephemeralContainers":[{"volumeMounts":{}}],"volumes":[{"name":"kube-api-access-x","projected":{}}],"tolerations":[{"key":"node.kubernetes.io/not-ready","operator":"Exists","effect":"NoExecute","tolerationSeconds":300}]}}`,
		`{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"annotations":{"volume.kubernetes.io/storage-provisioner":"p"}},"spec":{"volumeName":"v"}}`,
		`{"apiVersion":"v1","kind":"PersistentVolume","spec":{"claimRef":{"uid":"1","resourceVersion":"2"}}}`,
		`{"apiVersion":"batch/v1","kind":"Job","spec":{"selector":{},"template":{"metadata":{"creationTimestamp":null,"labels":{"controller-uid":"1"}}}}}`,
		`{"apiVersion":"batch/v1","kind":"Job","spec":{"manualSelector":true,"selector":{}}}`,
		`{"apiVersion":"v1","kind":"Secret","type":"kubernetes.io/service-account-token","metadata":{"annotations":{"kubernetes.io/service-account.uid":"1"}},"data":{"token":"eA=="}}`,
		`{"apiVersion":"v1","kind":"ServiceAccount","secrets":[{"name":"t"}]}`,
		`{"apiVersion":"v1","kind":"Namespace","spec":{"finalizers":["kubernetes"]}}`,
		`{"apiVersion":1,"kind":[],"metadata":"text","spec":[{"metadata":{"creationTimestamp":null}}],"status":null}`,
		`{"apiVersion":"v1","kind":"Pod","metadata":{"annotations":[],"labels":"x","finalizers":{}},"spec":{"volumes":"x","containers":[1,"a",{"volumeMounts":[1]}],"tolerations":[[]]}}`,
	} {
		f.Add([]byte(seed), "example.com/*", "a")
	}
	f.Fuzz(func(t *testing.T, data []byte, removeAnnotation, removeLabel string) {
		var obj, untouched map[string]any
		if json.Unmarshal(data, &obj) != nil {
			t.Skip()
		}
		if err := json.Unmarshal(data, &untouched); err != nil {
			t.Fatal(err)
		}
		opts := Options{RemoveAnnotations: []string{removeAnnotation}, RemoveLabels: []string{removeLabel}}

		got := Object(obj, opts)

		if !reflect.DeepEqual(obj, untouched) {
			t.Fatalf("Object modified its input: %v, was %s", obj, data)
		}
		if again := Object(obj, opts); !reflect.DeepEqual(got, again) {
			t.Fatalf("Object gave two answers for %s: %v and %v", data, got, again)
		}
		if _, kept := got["status"]; kept {
			t.Fatalf("Object kept the status of %s", data)
		}
		// Cleaning what is clean changes nothing: a restore cleans the
		// objects of a backup a second time.
		if twice := Object(got, opts); !reflect.DeepEqual(got, twice) {
			t.Fatalf("Object is not idempotent for %s: %v, then %v", data, got, twice)
		}
	})
}
