package controller

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/application"
)

// claimResources are the types the operator reads to find the claims of
// the applications of a Backup: workloads and claims. The claims of a
// closure follow from them alone; the rest of a closure is the manifest
// agent's to read, with its own permissions.
var claimResources = []application.Resource{
	{Version: "v1", Resource: "persistentvolumeclaims", Kind: "PersistentVolumeClaim", Namespaced: true},
	{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment", Namespaced: true},
	{Group: "apps", Version: "v1", Resource: "statefulsets", Kind: "StatefulSet", Namespaced: true},
	{Group: "apps", Version: "v1", Resource: "daemonsets", Kind: "DaemonSet", Namespaced: true},
	{Group: "batch", Version: "v1", Resource: "jobs", Kind: "Job", Namespaced: true},
	{Group: "batch", Version: "v1", Resource: "cronjobs", Kind: "CronJob", Namespaced: true},
}

// readerSource reads the claim resources through a client.Reader.
type readerSource struct{ reader client.Reader }

func (s readerSource) Resources() []application.Resource { return claimResources }

func (s readerSource) Get(ctx context.Context, r application.Resource, namespace, name string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: r.Group, Version: r.Version, Kind: r.Kind})
	if err := s.reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return obj, nil
}

func (s readerSource) List(ctx context.Context, r application.Resource, namespace, selector string, visit func(*unstructured.Unstructured)) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: r.Group, Version: r.Version, Kind: r.Kind + "List"})
	var opts []client.ListOption
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	if selector != "" {
		sel, err := labels.Parse(selector)
		if err != nil {
			return err
		}
		opts = append(opts, client.MatchingLabelsSelector{Selector: sel})
	}
	if err := s.reader.List(ctx, list, opts...); err != nil {
		return err
	}
	for i := range list.Items {
		visit(&list.Items[i])
	}
	return nil
}

// applicationClaims resolves the applications of a Backup to the claims
// of their closures: for each application the set of its claims
// ("<namespace>/<name>"). failure is set when an application is missing
// or a workload or claim type could not be listed for a Helm release.
// A Helm release the operator finds no workload or claim of may still
// exist: its Secrets are for the manifest agent to look at, so such a
// release fails the volumes part only when the manifests part is off.
func (r *BackupReconciler) applicationClaims(ctx context.Context, backup *kbov1.Backup) (perApp []map[string]bool, failure string, err error) {
	res, err := application.Resolve(ctx, readerSource{r.Reader}, backup.Spec.Applications,
		application.Options{ClusterResources: backup.Spec.Manifests.IncludesClusterResources()})
	if err != nil {
		return nil, "", fmt.Errorf("resolve the applications: %w", err)
	}
	var missing []string
	for i := range res.Closures {
		c := &res.Closures[i]
		switch {
		case c.Missing == "":
		case c.Application.HelmRelease != nil && backup.Spec.ManifestsEnabled():
		case c.Application.HelmRelease != nil:
			missing = append(missing, fmt.Sprintf("%s: no workload or claim of the release found", c.Application))
		default:
			missing = append(missing, c.Missing)
		}
		claims := map[string]bool{}
		for _, ref := range c.Claims() {
			claims[ref.Namespace+"/"+ref.Name] = true
		}
		perApp = append(perApp, claims)
	}
	// The operator reads only workloads and claims: one of them that
	// cannot be listed while looking for a release's objects would leave
	// the release's claims out without a word.
	missing = append(missing, res.Warnings...)
	if len(missing) > 0 {
		return nil, clip(strings.Join(missing, "; ")), nil
	}
	return perApp, "", nil
}

// applicationStatus returns the status entries of the applications of a
// Backup, before anything is known of them.
func applicationStatus(spec *kbov1.BackupSpec) []kbov1.ApplicationStatus {
	if len(spec.Applications) == 0 {
		return nil
	}
	out := make([]kbov1.ApplicationStatus, len(spec.Applications))
	for i, app := range spec.Applications {
		out[i].Application = app.String()
	}
	return out
}
