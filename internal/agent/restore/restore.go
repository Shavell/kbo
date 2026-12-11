// Package restore implements the manifests-restore agent: it reads the
// manifest archive of a backup and applies the selected objects to the
// cluster it runs in.
//
// The archive is a stream whose index comes last and whose files are sorted
// by path, while objects have to be applied in dependency order (namespaces
// first, workloads late). The agent therefore reads the artifact several
// times: once for the index, from which it plans what to restore, and then
// once per group of resource types that has objects, applying each object
// as it streams by. Only one object is held in memory at a time, so the
// memory a run needs grows with the index, not with the manifests.
//
// What is restored is decided in two places. From the index alone: the
// stage, the namespace filter, the resource filter and the policy for
// cluster-scoped objects. From the object itself, when it streams by: the
// label selector and whether a PersistentVolume was provisioned statically.
// What selected objects cannot exist without (their Namespace, the
// CustomResourceDefinition of a custom resource, the PersistentVolume of a
// claim) is restored with them even when the inclusions or the label
// selector do not name it; only an exclusion leaves it out.
package restore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/store"
)

// Stage names the part of the manifests one run applies. The operator runs
// pre-volumes, then restores the volume contents, then runs post-volumes,
// so that workloads start on restored data.
type Stage string

const (
	// StagePreVolumes applies what volumes need to exist: Namespaces,
	// CustomResourceDefinitions, StorageClasses, PersistentVolumes and
	// PersistentVolumeClaims.
	StagePreVolumes Stage = "pre-volumes"
	// StagePostVolumes applies everything else.
	StagePostVolumes Stage = "post-volumes"
	// StageAll applies both, in order.
	StageAll Stage = "all"
)

// Options configure a run.
type Options struct {
	// Restore is the name of the Restore object: the value of the label
	// every restored object gets and the name of the report.
	Restore string
	// Backup is the name of the Backup, for the report.
	Backup string
	// Spec holds the filters, the namespace mapping and the policies.
	Spec kbov1.RestoreSpec
	// Stage selects the part of the manifests to apply.
	Stage Stage
	// OperatorNamespace is restored only when includedNamespaces names it,
	// like the system namespaces.
	OperatorNamespace string
	// Clean prepares an object for being applied again (it removes what
	// the cluster it was read from added). Nil leaves objects as stored.
	Clean func(map[string]any) map[string]any
	// Log receives progress and warnings. Nil discards them.
	Log *slog.Logger
}

const (
	// establishTimeout bounds the wait for one CustomResourceDefinition to
	// be served after it was created.
	establishTimeout = 60 * time.Second
	// establishInterval is the pause between two looks at its conditions.
	establishInterval = 500 * time.Millisecond
	// discoveryTimeout bounds the wait for discovery to list the resources
	// of the definitions that were established; it follows them with a
	// short delay.
	discoveryTimeout = 30 * time.Second
	// discoveryInterval is the pause between two discovery requests.
	discoveryInterval = time.Second
	// reportTimeout bounds writing the report. The report is written even
	// when the run was cancelled, so it does not use the run's context.
	reportTimeout = time.Minute
)

// Run reads the manifests artifact in the directory srcPrefix of src and
// applies the selected objects of the stage through dyn. It writes a
// layout.Report to layout.ReportKey(opts.Restore, string(opts.Stage)) in
// report.
//
// The Result carries Created, Updated, SkippedObjects, Failed and Warnings.
// An error means the stage could not run, or could not run to its end (an
// unreadable artifact, a cluster without discovery, a cancelled context);
// the Result then still counts what was applied before. An object the API
// server refuses is counted as failed and listed in the report, and the run
// goes on.
func Run(ctx context.Context, disco discovery.DiscoveryInterface, dyn dynamic.Interface, src store.Store, srcPrefix string, report store.Store, opts Options) (agent.Result, error) {
	r, err := newRunner(disco, dyn, src, srcPrefix, report, opts)
	if err != nil {
		return agent.Failure(err), err
	}
	return r.run(ctx)
}

// runner is the state of one run.
type runner struct {
	dyn       dynamic.Interface
	src       store.Store
	srcPrefix string
	report    store.Store
	opts      Options
	log       *slog.Logger

	sel      selection
	mapping  namespaceMapping
	resolver *resolver
	plan     *plan
	outcomes outcomes
	warnings int

	// definitions are the CustomResourceDefinitions this run created or
	// updated; their resources are awaited before anything else is applied.
	definitions []definition
	// rewritten remembers the resource types whose objects are applied in
	// another version than the backup holds, to warn once per type.
	rewritten map[string]struct{}
	// unavailable remembers the API group versions discovery failed for,
	// to warn once about each however often discovery is read.
	unavailable map[string]struct{}

	establishTimeout, establishInterval time.Duration
	discoveryTimeout, discoveryInterval time.Duration
}

func newRunner(disco discovery.DiscoveryInterface, dyn dynamic.Interface, src store.Store, srcPrefix string, report store.Store, opts Options) (*runner, error) {
	if opts.Restore == "" {
		return nil, errors.New("the name of the Restore is not set")
	}
	switch opts.Stage {
	case StagePreVolumes, StagePostVolumes, StageAll:
	default:
		return nil, fmt.Errorf("unknown stage %q", opts.Stage)
	}
	// A nil selector in the API means "no restriction", while the
	// conversion below reads nil as "match nothing".
	selector := labels.Everything()
	if opts.Spec.Manifests.LabelSelector != nil {
		var err error
		selector, err = metav1.LabelSelectorAsSelector(opts.Spec.Manifests.LabelSelector)
		if err != nil {
			return nil, fmt.Errorf("label selector: %w", err)
		}
	}
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	log = log.With("restore", opts.Restore, "stage", string(opts.Stage))
	return &runner{
		dyn:       dyn,
		src:       src,
		srcPrefix: srcPrefix,
		report:    report,
		opts:      opts,
		log:       log,

		sel:         newSelection(opts, selector),
		mapping:     opts.Spec.NamespaceMapping,
		resolver:    &resolver{disco: disco},
		rewritten:   map[string]struct{}{},
		unavailable: map[string]struct{}{},

		establishTimeout:  establishTimeout,
		establishInterval: establishInterval,
		discoveryTimeout:  discoveryTimeout,
		discoveryInterval: discoveryInterval,
	}, nil
}

func (r *runner) run(ctx context.Context) (agent.Result, error) {
	index, err := readIndex(ctx, r.src, r.srcPrefix)
	if err != nil {
		return agent.Failure(err), err
	}
	if err := checkReleaseMapping(index, r.sel, r.mapping); err != nil {
		return agent.Failure(err), err
	}
	r.plan = newPlan(index, r.sel)
	r.log.Info("planned the restore", "archived", len(index.Objects), "candidates", len(r.plan.items),
		"namespacesWithoutObject", len(r.plan.bareNamespaces), "named", len(r.opts.Spec.Manifests.IncludedObjects))
	r.recordNamed()

	unavailable, err := r.resolver.refresh(ctx)
	if err != nil {
		err = fmt.Errorf("discover the resources of the cluster: %w", err)
		return agent.Failure(err), err
	}
	r.warnUnavailable(unavailable)

	runErr := r.applyAll(ctx)
	if runErr == nil {
		r.failMissing()
	}

	result := r.result()
	if err := r.writeReport(ctx); err != nil {
		r.warn("the report could not be written", "error", err)
		result.Warnings = int32(r.warnings)
		// The warning's reason goes to the Restore's status with the
		// result; the log of the agent's pod is gone with its Job.
		note := "the report could not be written: " + err.Error()
		if errors.Is(err, store.ErrReadOnly) {
			note = "the report could not be written: the storage is read-only"
		}
		result.Message = strings.TrimPrefix(result.Message+"; "+note, "; ")
	}
	if runErr != nil {
		result.OK = false
		result.Message = agent.Failure(runErr).Message
		return result, runErr
	}
	r.log.Info("restore stage finished", "created", result.Created, "updated", result.Updated,
		"skipped", result.SkippedObjects, "failed", result.Failed, "warnings", result.Warnings)
	return result, nil
}

// applyAll applies the planned objects group by group, in the order that
// lets each object find what it depends on.
func (r *runner) applyAll(ctx context.Context) error {
	for b := range bucketCount {
		if b == bucketNamespaces {
			if err := r.createBareNamespaces(ctx); err != nil {
				return err
			}
		}
		if r.plan.pending[b] > 0 {
			if err := r.pass(ctx, b); err != nil {
				return err
			}
		}
		if b == bucketDefinitions && len(r.definitions) > 0 {
			if err := r.awaitDefinitions(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// warn counts and logs a problem that does not fail an object.
func (r *runner) warn(msg string, args ...any) {
	r.warnings++
	r.log.Warn(msg, args...)
}

// warnUnavailable reports the API group versions whose resources discovery
// could not list. Their objects fail later, each with its own message.
func (r *runner) warnUnavailable(groupVersions []string) {
	for _, gv := range groupVersions {
		if _, known := r.unavailable[gv]; known {
			continue
		}
		r.unavailable[gv] = struct{}{}
		r.warn("the resources of an API group could not be discovered", "groupVersion", gv)
	}
}
