// Package manifests implements the manifests agent: it exports the objects
// of the cluster, cleaned for re-applying, as one YAML file per object in a
// tar archive that is stored as the manifests artifact of a backup.
//
// The archive is written while the cluster is read. Cluster-scoped
// resources are listed one after the other, namespaced resources namespace
// by namespace, so that the entries leave in the order of their paths and
// only the objects of one resource (in one namespace) are in memory at a
// time.
package manifests

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/application"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/clean"
	"github.com/Shavell/kbo/internal/filter"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// Options configure an export.
type Options struct {
	// Spec holds the filters and the cleanup settings.
	Spec kbov1.ManifestsBackupSpec
	// Applications limit the export to their closures (spec.applications
	// of the Backup); the filters of Spec still apply.
	Applications []kbov1.Application
	// Version is the kbo version, for the descriptor.
	Version string
	// Artifact tunes the artifact writer.
	Artifact artifact.Options
	// Log receives the progress and the warnings; nil discards them.
	Log *slog.Logger
}

// Export lists the cluster's objects through disco and dyn, cleans them and
// stores them as the manifests artifact in the directory prefix of s. The
// returned Result carries Objects, Namespaces, ResourceTypes, StoredBytes,
// Bytes and Warnings. A resource type that cannot be read is a warning and
// an entry of the archive index, not a failure. An error means nothing
// usable was stored: the artifact has no descriptor.
func Export(ctx context.Context, disco discovery.DiscoveryInterface, dyn dynamic.Interface, s store.Store, prefix string, opts Options) (agent.Result, error) {
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	// The writer comes first: it clears the directory, so that whatever
	// goes wrong from here on, no descriptor of an earlier attempt is left.
	w, err := artifact.NewWriter(ctx, s, prefix, layout.ManifestsName, opts.Artifact)
	if err != nil {
		err = fmt.Errorf("start the manifests artifact: %w", err)
		return agent.Failure(err), err
	}
	descriptor, apps, err := export(ctx, disco, dyn, w, opts, log)
	if err != nil {
		w.Abort()
		return agent.Failure(err), err
	}

	details := descriptor.Manifests
	log.Info("manifests exported", "objects", details.Objects, "namespaces", details.Namespaces,
		"resourceTypes", details.ResourceTypes, "warnings", descriptor.WarningCount, "storedBytes", descriptor.StoredBytes)
	return agent.Result{
		OK:            true,
		Warnings:      int32(descriptor.WarningCount),
		StoredBytes:   descriptor.StoredBytes,
		Bytes:         descriptor.Bytes,
		Objects:       int32(details.Objects),
		Namespaces:    int32(details.Namespaces),
		ResourceTypes: int32(details.ResourceTypes),
		Applications:  apps,
	}, nil
}

// exporter is the state of one export.
type exporter struct {
	dyn dynamic.Interface
	// selector is the label selector of every list call.
	selector string
	// inNamespace is the namespace filter.
	inNamespace  func(namespace string) bool
	cleaned      bool
	cleanOptions clean.Options

	archive *archive
	report  *report

	// closure holds the objects of the applications' closures and the
	// indexes of the applications each belongs to; nil without
	// applications. kinds counts the stored objects of each application
	// per kind.
	closure map[application.Ref][]int
	kinds   []map[string]int
	// closureNamespaces are the namespaces of the closures' objects.
	closureNamespaces map[string]bool
}

// inClosure reports whether an object may be exported: every object
// without applications, else only the objects of their closures.
func (e *exporter) inClosure(r resource, namespace, name string) bool {
	if e.closure == nil {
		return true
	}
	_, ok := e.closure[application.Ref{Group: r.Group, Resource: r.Resource.Resource, Namespace: namespace, Name: name}]
	return ok
}

// counted records a stored object in the counts of its applications.
func (e *exporter) counted(f file) {
	if e.closure == nil {
		return
	}
	ref := application.Ref{Group: f.entry.Group, Resource: f.entry.Resource, Namespace: f.entry.Namespace, Name: f.entry.Name}
	for _, i := range e.closure[ref] {
		e.kinds[i][f.entry.Kind]++
	}
}

// export writes the archive into w and commits the artifact. Every error
// it returns is fatal; what merely costs a part of the export goes to the
// report.
func export(ctx context.Context, disco discovery.DiscoveryInterface, dyn dynamic.Interface, w *artifact.Writer, opts Options, log *slog.Logger) (layout.Artifact, []string, error) {
	// One time for every entry, cut to what a tar header holds without an
	// extended record.
	start := time.Now().UTC().Truncate(time.Second)
	selector, err := selectorString(opts.Spec.LabelSelector)
	if err != nil {
		return layout.Artifact{}, nil, err
	}
	cleanup := opts.Spec.Cleanup
	e := &exporter{
		dyn:         dyn,
		selector:    selector,
		inNamespace: filter.Namespaces(opts.Spec.NamespaceFilter),
		cleaned:     cleanup.Enabled == nil || *cleanup.Enabled,
		cleanOptions: clean.Options{
			KeepStatus:        cleanup.KeepStatus,
			RemoveAnnotations: cleanup.RemoveAnnotations,
			RemoveLabels:      cleanup.RemoveLabels,
		},
		archive: newArchive(w, start),
		report:  &report{log: log},
	}

	// The form of the interface that takes a context, so that a cancelled
	// export does not wait for discovery.
	server := discovery.ToDiscoveryInterfaceWithContext(disco)
	index := layout.ManifestIndex{Cleaned: e.cleaned}
	if info, err := server.ServerVersionWithContext(ctx); err != nil {
		e.report.warn(fmt.Sprintf("the version of the cluster is unknown: %v", err))
	} else {
		index.KubernetesVersion = info.GitVersion
	}
	resources, readable, err := discover(ctx, server, opts.Spec, e.report)
	if err != nil {
		return layout.Artifact{}, nil, err
	}
	if len(opts.Applications) > 0 {
		if resources, err = e.resolve(ctx, opts, resources, readable, log); err != nil {
			return layout.Artifact{}, nil, err
		}
	}
	log.Info("exporting manifests", "resourceTypes", len(resources), "cleaned", e.cleaned,
		"kubernetesVersion", index.KubernetesVersion)

	var clusterScoped, namespaced []resource
	for _, r := range resources {
		if r.namespaced {
			namespaced = append(namespaced, r)
		} else {
			clusterScoped = append(clusterScoped, r)
		}
	}
	// "cluster/..." sorts before "namespaces/...".
	for _, r := range clusterScoped {
		if err := e.exportResource(ctx, r, ""); err != nil {
			return layout.Artifact{}, nil, err
		}
	}
	if len(namespaced) > 0 {
		if err := e.exportNamespaces(ctx, namespaced); err != nil {
			return layout.Artifact{}, nil, err
		}
	}
	apps, err := e.applicationCounts(opts.Applications)
	if err != nil {
		return layout.Artifact{}, nil, err
	}

	index.Failed = e.report.failures()
	details, err := e.archive.close(index)
	if err != nil {
		return layout.Artifact{}, nil, fmt.Errorf("write the manifest archive: %w", err)
	}
	descriptor, err := w.Commit(layout.Artifact{
		Kind:         layout.KindManifests,
		Encoding:     layout.EncodingTarZstd,
		Version:      opts.Version,
		WarningCount: e.report.count,
		Warnings:     e.report.texts,
		Manifests:    &details,
	})
	if err != nil {
		return layout.Artifact{}, nil, fmt.Errorf("store the manifests artifact: %w", err)
	}
	return descriptor, apps, nil
}

// exportNamespaces exports the namespaced resources, namespace by
// namespace. An object's path starts with its namespace, so this is the
// order of the archive, and listing in that order is what keeps the export
// from holding the cluster in memory to sort it.
func (e *exporter) exportNamespaces(ctx context.Context, resources []resource) error {
	namespaces, err := e.selectedNamespaces(ctx)
	if err != nil {
		return err
	}
	if e.closure != nil {
		// Only the namespaces of the closures, and every type of their
		// objects is listed there: no need to ask which have objects.
		namespaces = slices.DeleteFunc(namespaces, func(ns string) bool { return !e.closureNamespaces[ns] })
		for _, namespace := range namespaces {
			for _, r := range resources {
				if err := e.exportResource(ctx, r, namespace); err != nil {
					return err
				}
			}
		}
		return nil
	}
	// Each resource type is listed once per namespace. With more than one
	// namespace it pays to ask first which types have objects at all: most
	// clusters serve many types nobody uses. With many namespaces it pays
	// to ask in which namespaces: most types are used in a few of them.
	var occupied map[resource]map[string]struct{}
	switch {
	case len(namespaces) > occupancyThreshold:
		if resources, occupied, err = e.occupancy(ctx, resources); err != nil {
			return err
		}
	case len(namespaces) > 1:
		if resources, err = e.withObjects(ctx, resources); err != nil {
			return err
		}
	}
	for _, namespace := range namespaces {
		for _, r := range resources {
			if _, in := occupied[r][namespace]; occupied != nil && !in {
				continue
			}
			if err := e.exportResource(ctx, r, namespace); err != nil {
				return err
			}
		}
	}
	return nil
}

// exportResource writes the objects of one cluster-scoped resource, or of
// one namespaced resource in one namespace, sorted by path. A list that
// fails costs these objects and is reported; only a cancelled context or a
// failing storage is an error.
func (e *exporter) exportResource(ctx context.Context, r resource, namespace string) error {
	var files []file
	err := e.list(ctx, r, namespace, e.selector, func(obj *unstructured.Unstructured) {
		if !e.inClosure(r, namespace, obj.GetName()) {
			return
		}
		if f, ok := e.render(r, namespace, obj); ok {
			files = append(files, f)
		}
	})
	if ctx.Err() != nil {
		return fmt.Errorf("export interrupted: %w", ctx.Err())
	}
	if err != nil {
		// Nothing of a list that broke off is stored: half the objects
		// of a resource would look like all of them.
		e.report.listFailed(r, namespace, err)
		return nil
	}
	slices.SortFunc(files, func(a, b file) int { return strings.Compare(a.entry.Path, b.entry.Path) })
	for _, f := range files {
		if !e.archive.follows(f.entry.Path) {
			e.report.warn(fmt.Sprintf("%s is left out: the archive already holds an entry at or after its path", f.entry.Path))
			continue
		}
		if err := e.archive.add(f); err != nil {
			return fmt.Errorf("write the manifest archive: %w", err)
		}
		e.counted(f)
	}
	return nil
}

// selectorString returns the label selector in the form a list call takes;
// empty selects everything.
func selectorString(selector *metav1.LabelSelector) (string, error) {
	if selector == nil {
		return "", nil
	}
	s, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return "", fmt.Errorf("label selector: %w", err)
	}
	return s.String(), nil
}
