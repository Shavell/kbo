package v1alpha1_test

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel/model"
	"k8s.io/apimachinery/pkg/api/resource"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/environment"
	"sigs.k8s.io/yaml"

	"github.com/Shavell/kbo/api/v1alpha1"
)

// celValidator compiles the CEL rules of a generated CRD.
func celValidator(t *testing.T, file string) *cel.Validator {
	t.Helper()
	data, err := os.ReadFile("../../config/crd/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	var props apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &props, nil); err != nil {
		t.Fatal(err)
	}
	structural, err := schema.NewStructural(&props)
	if err != nil {
		t.Fatal(err)
	}
	v := cel.NewValidator(structural, true, celconfig.PerCallLimit)
	if v == nil {
		t.Fatal("the schema has no CEL rules")
	}
	return v
}

func validate(t *testing.T, v *cel.Validator, obj string) []string {
	t.Helper()
	// As the API server decodes an object: integers stay integers.
	data, err := yaml.YAMLToJSON([]byte(obj))
	if err != nil {
		t.Fatal(err)
	}
	var o map[string]any
	if err := utiljson.Unmarshal(data, &o); err != nil {
		t.Fatal(err)
	}
	errs, _ := v.Validate(context.Background(), field.NewPath(""), nil, o, nil, celconfig.RuntimeCELCostBudget)
	var out []string
	for _, e := range errs {
		out = append(out, e.Error())
	}
	return out
}

// A bandwidth is a quantity of bytes per second, as a string or an
// integer, with a lower bound: 64Ki for a run, 1Mi for a gateway.
func TestBandwidthRules(t *testing.T) {
	runCases := []struct{ bandwidth, want string }{
		{"50Mi", ""},
		{"64Ki", ""},
		{"1.5Gi", ""},
		{"100M", ""},
		{"65536", ""},
		{"1E", ""},
		{"63Ki", "at least 64Ki"},
		{"65535", "at least 64Ki"},
		{"'0'", "at least 64Ki"},
		{"-50Mi", "at least 64Ki"},
		{"100m", "at least 64Ki"}, // a tenth of a byte
	}
	objects := map[string]string{
		"kbo.kubebench.io_backups.yaml":         "kind: Backup\nmetadata: {name: b}\nspec: {storageRef: {name: s3}, bandwidth: %s}",
		"kbo.kubebench.io_backupschedules.yaml": "kind: BackupSchedule\nmetadata: {name: s}\nspec: {schedule: '@daily', template: {spec: {storageRef: {name: s3}, bandwidth: %s}}}",
		"kbo.kubebench.io_restores.yaml":        "kind: Restore\nmetadata: {name: r}\nspec: {backupRef: {name: b}, bandwidth: %s}",
	}
	for file, object := range objects {
		v := celValidator(t, file)
		for _, c := range runCases {
			t.Run(file+"/"+c.bandwidth, func(t *testing.T) {
				wantErrors(t, validate(t, v, "apiVersion: kbo.kubebench.io/v1alpha1\n"+fmt.Sprintf(object, c.bandwidth)), c.want)
			})
		}
	}

	v := celValidator(t, "kbo.kubebench.io_backupstorages.yaml")
	for _, c := range []struct{ bandwidth, want string }{
		{"200Mi", ""},
		{"1Mi", ""},
		{"1048576", ""},
		{"1023Ki", "at least 1Mi"},
		{"64Ki", "at least 1Mi"},
		{"1048575", "at least 1Mi"},
	} {
		t.Run("storage/"+c.bandwidth, func(t *testing.T) {
			obj := "apiVersion: kbo.kubebench.io/v1alpha1\nkind: BackupStorage\nmetadata: {name: s3}\n" +
				"spec: {s3: {bucket: kbo, credentialsSecretRef: {name: c}}, gateway: {bandwidth: " + c.bandwidth + "}}"
			wantErrors(t, validate(t, v, obj), c.want)
		})
	}
}

// wantErrors fails unless errs is empty (want "") or one error that
// contains want.
func wantErrors(t *testing.T, errs []string, want string) {
	t.Helper()
	switch {
	case want == "" && len(errs) > 0:
		t.Fatalf("refused: %v", errs)
	case want != "" && (len(errs) != 1 || !strings.Contains(errs[0], want)):
		t.Fatalf("got %v, want one error with %q", errs, want)
	}
}

func TestBytesPerSecond(t *testing.T) {
	for _, tc := range []struct {
		quantity string
		want     int64
	}{
		{"50Mi", 50 << 20},
		{"1.5Ki", 1536},
		{"100.5", 101},
		{"0", 0},
		{"-1Mi", 0},
		{"8E", 8e18},
		{"10E", math.MaxInt64},
	} {
		q := resource.MustParse(tc.quantity)
		if got := v1alpha1.BytesPerSecond(&q); got != tc.want {
			t.Errorf("BytesPerSecond(%s) = %d, want %d", tc.quantity, got, tc.want)
		}
	}
	if got := v1alpha1.BytesPerSecond(nil); got != 0 {
		t.Errorf("BytesPerSecond(nil) = %d, want 0", got)
	}
}

func TestApplicationRules(t *testing.T) {
	cases := []struct {
		name, applications, want string
	}{
		{"workload", `[{kind: Deployment, namespace: shop, name: web}]`, ""},
		{"release", `[{helmRelease: {namespace: shop, name: web}}]`, ""},
		{"both kinds of entries", `[{kind: StatefulSet, namespace: db, name: pg}, {helmRelease: {namespace: shop, name: web}}]`, ""},
		{"workload without a name", `[{kind: Deployment, namespace: shop}]`, "an application is a workload"},
		{"workload without a namespace", `[{kind: CronJob, name: web}]`, "an application is a workload"},
		{"empty entry", `[{}]`, "an application is a workload"},
		{"release with a kind", `[{kind: Deployment, helmRelease: {namespace: shop, name: web}}]`, "a helmRelease application has no kind"},
		{"release with a name", `[{name: web, helmRelease: {namespace: shop, name: web}}]`, "a helmRelease application has no kind"},
	}
	for _, file := range []string{"kbo.kubebench.io_backups.yaml", "kbo.kubebench.io_backupschedules.yaml"} {
		v := celValidator(t, file)
		for _, c := range cases {
			t.Run(file+"/"+c.name, func(t *testing.T) {
				spec := "storageRef: {name: s3}\napplications: " + c.applications
				var obj string
				if strings.Contains(file, "schedules") {
					obj = "apiVersion: kbo.kubebench.io/v1alpha1\nkind: BackupSchedule\nmetadata: {name: nightly}\nspec:\n  schedule: '@daily'\n  template:\n    spec:\n      " +
						strings.ReplaceAll(spec, "\n", "\n      ")
				} else {
					obj = "apiVersion: kbo.kubebench.io/v1alpha1\nkind: Backup\nmetadata: {name: app}\nspec:\n  " + strings.ReplaceAll(spec, "\n", "\n  ")
				}
				errs := validate(t, v, obj)
				switch {
				case c.want == "" && len(errs) > 0:
					t.Fatalf("refused: %v", errs)
				case c.want != "" && (len(errs) != 1 || !strings.Contains(errs[0], c.want)):
					t.Fatalf("got %v, want one error with %q", errs, c.want)
				}
			})
		}
	}
}

func TestBackupStorageHasExactlyOneDestination(t *testing.T) {
	destinations := map[string]string{
		"s3":    `{endpoint: "https://s3.example.com", bucket: backups, credentialsSecretRef: {name: s3}}`,
		"nfs":   `{server: nfs.example.com, path: /exports/backups}`,
		"pvc":   `{claimName: backups}`,
		"azure": `{account: kbobackups, container: backups, credentialsSecretRef: {name: azure}}`,
		"gcs":   `{bucket: kbo-backups, credentialsSecretRef: {name: gcs}}`,
		"sftp":  `{host: files.example.com, path: /upload, username: kbo, credentialsSecretRef: {name: sftp}, knownHosts: "ssh-ed25519 AAAA"}`,
	}
	v := celValidator(t, "kbo.kubebench.io_backupstorages.yaml")
	storage := func(fields ...string) string {
		spec := ""
		for _, f := range fields {
			spec += "\n  " + f + ": " + destinations[f]
		}
		if spec == "" {
			spec = " {}"
		}
		return "apiVersion: kbo.kubebench.io/v1alpha1\nkind: BackupStorage\nmetadata: {name: backups}\nspec:" + spec
	}
	for name := range destinations {
		if errs := validate(t, v, storage(name)); len(errs) > 0 {
			t.Errorf("%s alone is refused: %v", name, errs)
		}
	}
	for _, fields := range [][]string{nil, {"s3", "azure"}, {"gcs", "sftp"}, {"nfs", "pvc", "azure"}} {
		errs := validate(t, v, storage(fields...))
		if len(errs) != 1 || !strings.Contains(errs[0], "exactly one of s3, nfs, pvc, azure, gcs and sftp") {
			t.Errorf("%v: got %v, want the exactly-one error", fields, errs)
		}
	}
}

func TestRestoreRules(t *testing.T) {
	v := celValidator(t, "kbo.kubebench.io_restores.yaml")
	cases := []struct {
		name, spec, want string
	}{
		{"whole volumes", `volumes: {items: [{namespace: shop, claim: data}]}`, ""},
		{"paths", `volumes: {items: [{namespace: shop, claim: data, paths: [a.txt, /dir/b, dir/c/, "..x", "x..", ".hidden", "a b", "*"]}]}`, ""},
		{"target claim and path", `volumes: {items: [{namespace: shop, claim: data, targetClaim: compare, targetPath: restored/today}]}`, ""},
		{"one claim into two targets", `volumes: {items: [{namespace: shop, claim: data, paths: [a]}, {namespace: shop, claim: data, targetClaim: copy}]}`, ""},
		{"two claims into one target", `volumes: {items: [{namespace: shop, claim: data}, {namespace: shop, claim: logs, targetClaim: data}]}`, "two items restore into the same claim"},
		{"the same claim twice", `volumes: {items: [{namespace: shop, claim: data, paths: [a]}, {namespace: shop, claim: data, paths: [b]}]}`, "two items restore into the same claim"},
		{"the same claim in two namespaces", `volumes: {items: [{namespace: shop, claim: data}, {namespace: db, claim: data}]}`, ""},
		{"items without volumes", `volumes: {enabled: false, items: [{namespace: shop, claim: data}]}`, "items need volume restores enabled"},
		{"volumes off without items", `volumes: {enabled: false}`, ""},
		{"parent directory", `volumes: {items: [{namespace: shop, claim: data, paths: [../etc/passwd]}]}`, "no empty"},
		{"parent directory inside", `volumes: {items: [{namespace: shop, claim: data, paths: [a/../../b]}]}`, "no empty"},
		{"parent directory at the end", `volumes: {items: [{namespace: shop, claim: data, paths: [a/..]}]}`, "no empty"},
		{"dot", `volumes: {items: [{namespace: shop, claim: data, paths: [./a]}]}`, "no empty"},
		{"empty element", `volumes: {items: [{namespace: shop, claim: data, paths: [a//b]}]}`, "no empty"},
		{"the root", `volumes: {items: [{namespace: shop, claim: data, paths: [/]}]}`, "no empty"},
		{"target path outside", `volumes: {items: [{namespace: shop, claim: data, targetPath: ../x}]}`, "no empty"},
		{"objects", `manifests: {includedObjects: [{kind: Deployment, namespace: shop, name: web}, {group: core, kind: Namespace, name: shop}, {group: rbac.authorization.k8s.io, kind: ClusterRole, name: "system:x"}]}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			obj := "apiVersion: kbo.kubebench.io/v1alpha1\nkind: Restore\nmetadata: {name: r}\nspec:\n  backupRef: {name: b}\n  " + c.spec
			errs := validate(t, v, obj)
			switch {
			case c.want == "" && len(errs) > 0:
				t.Fatalf("refused: %v", errs)
			case c.want != "" && (len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), c.want)):
				t.Fatalf("got %v, want an error with %q", errs, c.want)
			}
		})
	}
}

// Bounds of the estimated cost of CEL rules the API server enforces when a
// CustomResourceDefinition is created (apiextensions validation): per rule,
// times the number of times it can run, and for all rules of a CRD.
const (
	ruleCostLimit = 10_000_000
	crdCostLimit  = 100_000_000
)

// TestRuleCosts checks every generated CRD against the API server's bounds
// of the estimated cost of its CEL rules: a CRD over them is refused when
// it is installed.
func TestRuleCosts(t *testing.T) {
	files, err := filepath.Glob("../../config/crd/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no CRDs: %v", err)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			s := structuralOf(t, file)
			var total uint64
			walkRules(t, s, 1, true, "", func(path string, cost uint64) {
				if cost > ruleCostLimit {
					t.Errorf("the rule at %s costs %d, more than %d", path, cost, ruleCostLimit)
				}
				total += cost
			})
			if total > crdCostLimit {
				t.Errorf("the rules cost %d together, more than %d", total, crdCostLimit)
			}
		})
	}
}

func structuralOf(t *testing.T, file string) *schema.Structural {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	var props apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &props, nil); err != nil {
		t.Fatal(err)
	}
	s, err := schema.NewStructural(&props)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// walkRules reports the estimated cost of each rule below s, times the
// number of times it can run: the product of the maxItems and
// maxProperties of the lists and maps around it.
func walkRules(t *testing.T, s *schema.Structural, cardinality uint64, root bool, path string, report func(string, uint64)) {
	t.Helper()
	if len(s.XValidations) > 0 {
		env := environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion())
		results, err := cel.Compile(s, model.SchemaDeclType(s, root), celconfig.PerCallLimit, env, cel.NewExpressionsEnvLoader())
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, r := range results {
			if r.Error != nil {
				t.Fatalf("%s: %v", path, r.Error)
			}
			report(path, r.MaxCost*cardinality)
		}
	}
	for name, p := range s.Properties {
		walkRules(t, &p, cardinality, false, path+"."+name, report)
	}
	limit := func(n *int64) uint64 {
		if s.ValueValidation == nil || n == nil {
			t.Fatalf("%s: a list or map without a bound has rules below it", path)
		}
		return cardinality * uint64(*n)
	}
	if s.Items != nil && hasRules(s.Items) {
		var n *int64
		if s.ValueValidation != nil {
			n = s.ValueValidation.MaxItems
		}
		walkRules(t, s.Items, limit(n), false, path+"[]", report)
	}
	if s.AdditionalProperties != nil && s.AdditionalProperties.Structural != nil && hasRules(s.AdditionalProperties.Structural) {
		var n *int64
		if s.ValueValidation != nil {
			n = s.ValueValidation.MaxProperties
		}
		walkRules(t, s.AdditionalProperties.Structural, limit(n), false, path+"{}", report)
	}
}

func hasRules(s *schema.Structural) bool {
	if len(s.XValidations) > 0 {
		return true
	}
	for _, p := range s.Properties {
		if hasRules(&p) {
			return true
		}
	}
	return (s.Items != nil && hasRules(s.Items)) ||
		(s.AdditionalProperties != nil && s.AdditionalProperties.Structural != nil && hasRules(s.AdditionalProperties.Structural))
}
