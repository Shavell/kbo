package v1alpha1_test

import (
	"context"
	"os"
	"strings"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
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
	var o map[string]any
	if err := yaml.Unmarshal([]byte(obj), &o); err != nil {
		t.Fatal(err)
	}
	errs, _ := v.Validate(context.Background(), field.NewPath(""), nil, o, nil, celconfig.RuntimeCELCostBudget)
	var out []string
	for _, e := range errs {
		out = append(out, e.Error())
	}
	return out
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
