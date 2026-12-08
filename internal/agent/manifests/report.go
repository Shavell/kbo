package manifests

import (
	"fmt"
	"log/slog"

	"github.com/Shavell/kbo/internal/layout"
)

// report collects what went wrong without failing the export: the
// warnings of the descriptor and the failed resource types of the index.
type report struct {
	log *slog.Logger

	// count is the number of warnings, texts the first of them.
	count int
	texts []string

	// failed holds one entry per resource type, in the order of the first
	// failure; position finds the entry of a type.
	failed   []failure
	position map[string]int
}

// failure is a resource type that could not be read: everywhere, or in
// some namespaces.
type failure struct {
	resource string
	message  string
	// others is the number of further namespaces the type failed in.
	others int
}

// warn records a problem that does not fail the export.
func (r *report) warn(text string) {
	r.log.Warn(text)
	r.count++
	if len(r.texts) < layout.MaxWarnings {
		r.texts = append(r.texts, text)
	}
}

// fail records a resource type (or, as "*.<group>", a group) that could
// not be read. It is a warning as well.
func (r *report) fail(resource, message string) {
	r.warn(resource + ": " + message)
	if i, known := r.position[resource]; known {
		r.failed[i].others++
		return
	}
	if r.position == nil {
		r.position = map[string]int{}
	}
	r.position[resource] = len(r.failed)
	r.failed = append(r.failed, failure{resource: resource, message: message})
}

// listFailed records a list call that failed: in one namespace, or for the
// whole resource type when namespace is empty.
func (r *report) listFailed(res resource, namespace string, err error) {
	message := err.Error()
	if namespace != "" {
		message = fmt.Sprintf("in namespace %q: %v", namespace, err)
	}
	r.fail(res.String(), message)
}

// failures returns the failed resource types for the index. A type that
// failed in several namespaces is one entry with the first error.
func (r *report) failures() []layout.ManifestFailure {
	var out []layout.ManifestFailure
	for _, f := range r.failed {
		message := f.message
		if f.others > 0 {
			message = fmt.Sprintf("%s (failures in other namespaces: %d)", message, f.others)
		}
		out = append(out, layout.ManifestFailure{Resource: f.resource, Message: message})
	}
	return out
}
