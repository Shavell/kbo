package restore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/layout"
)

// Actions of a layout.ReportObject.
const (
	actionCreated = "created"
	actionUpdated = "updated"
	actionSkipped = "skipped"
	actionFailed  = "failed"
)

// reportOrder is the order of the actions in a report: what needs
// attention first.
var reportOrder = [...]string{actionFailed, actionUpdated, actionCreated, actionSkipped}

// outcomes collects what happened to the objects. It counts all of them
// and keeps, per action, as many as a report can list.
type outcomes struct {
	counts  map[string]int
	objects map[string][]layout.ReportObject
}

func (o *outcomes) add(obj layout.ReportObject) {
	if o.counts == nil {
		o.counts = map[string]int{}
		o.objects = map[string][]layout.ReportObject{}
	}
	o.counts[obj.Action]++
	if len(o.objects[obj.Action]) < layout.MaxReportObjects {
		o.objects[obj.Action] = append(o.objects[obj.Action], obj)
	}
}

// listed returns the objects of a report: ordered by action, failures
// first, and cut at the size of a report.
func (o *outcomes) listed() []layout.ReportObject {
	var listed []layout.ReportObject
	for _, action := range reportOrder {
		room := layout.MaxReportObjects - len(listed)
		objects := o.objects[action]
		listed = append(listed, objects[:min(room, len(objects))]...)
	}
	return listed
}

// record notes the outcome for the object of an index record.
func (r *runner) record(e layout.ManifestEntry, action, message string) {
	obj := r.identity(e)
	obj.Action, obj.Message = action, message
	r.outcomes.add(obj)
	level := slog.LevelDebug
	if action == actionFailed {
		level = slog.LevelError
	}
	r.log.Log(context.Background(), level, "object "+action,
		"resource", obj.Resource, "namespace", obj.Namespace, "name", obj.Name, "message", message)
}

// fail notes that an object could not be restored and why.
func (r *runner) fail(e layout.ManifestEntry, message string) {
	r.record(e, actionFailed, message)
}

// recordNamed notes what becomes of the objects includedObjects names that
// the plan already knows: one the backup does not hold fails (in the first
// stage of the run only, so that it counts once), one the filters leave
// out is skipped with the reason (in the stage of its bucket).
func (r *runner) recordNamed() {
	if r.opts.Stage != StagePostVolumes {
		for _, ref := range r.plan.missing {
			namespace := ref.Namespace
			if namespace != "" {
				namespace = r.mapping.target(namespace)
			}
			kind := ref.Kind
			if ref.Group != "" {
				kind += "." + ref.Group
			}
			obj := layout.ReportObject{Resource: kind, Namespace: namespace, Name: ref.Name, Action: actionFailed,
				Message: "the backup holds no such object"}
			r.outcomes.add(obj)
			r.log.Error("object "+actionFailed, "resource", obj.Resource, "namespace", obj.Namespace, "name", obj.Name, "message", obj.Message)
		}
	}
	for _, o := range r.plan.leftOut {
		r.record(o.entry, actionSkipped, o.reason)
	}
}

// result summarises the run for the operator.
func (r *runner) result() agent.Result {
	counts := r.outcomes.counts
	result := agent.Result{
		OK:             true,
		Created:        int32(counts[actionCreated]),
		Updated:        int32(counts[actionUpdated]),
		SkippedObjects: int32(counts[actionSkipped]),
		Failed:         int32(counts[actionFailed]),
		Warnings:       int32(r.warnings),
	}
	if failed := r.outcomes.objects[actionFailed]; len(failed) > 0 {
		first := failed[0]
		name := first.Name
		if first.Namespace != "" {
			name = first.Namespace + "/" + name
		}
		total := counts[actionCreated] + counts[actionUpdated] + counts[actionSkipped] + counts[actionFailed]
		// The message ends up in a status field: one line, whatever the
		// server put into its own.
		result.Message = strings.Join(strings.Fields(fmt.Sprintf("%d of %d objects failed; the first: %s %s: %s",
			counts[actionFailed], total, first.Resource, name, first.Message)), " ")
	}
	return result
}

// writeReport stores the report of the stage. The run's context may be
// cancelled by now; the report of what was done until then is still
// wanted, so it is written with a deadline of its own.
func (r *runner) writeReport(ctx context.Context) error {
	counts := r.outcomes.counts
	report := layout.Report{
		FormatVersion: layout.BaseFormatVersion,
		Restore:       r.opts.Restore,
		Stage:         string(r.opts.Stage),
		Backup:        r.opts.Backup,
		Created:       counts[actionCreated],
		Updated:       counts[actionUpdated],
		Skipped:       counts[actionSkipped],
		Failed:        counts[actionFailed],
		Objects:       r.outcomes.listed(),
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportTimeout)
	defer cancel()
	_, err = r.report.Put(ctx, layout.ReportKey(r.opts.Restore, string(r.opts.Stage)), bytes.NewReader(append(data, '\n')))
	return err
}
