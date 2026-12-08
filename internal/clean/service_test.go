package clean

import (
	"reflect"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestObjectCleansAService(t *testing.T) {
	for _, tc := range []testCase{
		{
			name: "allocated addresses and the health check port go",
			in: `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  type: LoadBalancer
  clusterIP: 10.43.0.17
  clusterIPs: [10.43.0.17]
  healthCheckNodePort: 31044
  externalTrafficPolicy: Local
  ports:
  - {port: 80, nodePort: 30080}
`,
			want: `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  type: LoadBalancer
  externalTrafficPolicy: Local
  ports:
  - {port: 80, nodePort: 30080}
`,
		},
		{
			name: "a headless Service keeps None in both fields",
			in: `
apiVersion: v1
kind: Service
metadata: {name: db}
spec:
  clusterIP: None
  clusterIPs: [None]
`,
			want: `
apiVersion: v1
kind: Service
metadata: {name: db}
spec:
  clusterIP: None
  clusterIPs: [None]
`,
		},
		{
			name: "a headless Service that only has clusterIPs keeps it",
			in:   `{apiVersion: v1, kind: Service, metadata: {name: db}, spec: {clusterIPs: [None]}}`,
			want: `{apiVersion: v1, kind: Service, metadata: {name: db}, spec: {clusterIPs: [None]}}`,
		},
		{
			name: "the defaulted single-stack family goes",
			in: `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  ipFamilies: [IPv4]
  ipFamilyPolicy: SingleStack
  selector: {app: web}
`,
			want: `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  selector: {app: web}
`,
		},
		{
			name: "a dual-stack policy stays with its families",
			in: `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  ipFamilies: [IPv4, IPv6]
  ipFamilyPolicy: PreferDualStack
`,
			want: `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  ipFamilies: [IPv4, IPv6]
  ipFamilyPolicy: PreferDualStack
`,
		},
		{
			name: "a dual-stack policy with one family stays",
			in: `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  ipFamilies: [IPv4]
  ipFamilyPolicy: PreferDualStack
`,
			want: `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  ipFamilies: [IPv4]
  ipFamilyPolicy: PreferDualStack
`,
		},
		{
			name: "single stack with two families stays",
			in: `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  ipFamilies: [IPv4, IPv6]
  ipFamilyPolicy: SingleStack
`,
			want: `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  ipFamilies: [IPv4, IPv6]
  ipFamilyPolicy: SingleStack
`,
		},
		{
			name: "single stack without families stays",
			in:   `{apiVersion: v1, kind: Service, metadata: {name: web}, spec: {ipFamilyPolicy: SingleStack}}`,
			want: `{apiVersion: v1, kind: Service, metadata: {name: web}, spec: {ipFamilyPolicy: SingleStack}}`,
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
