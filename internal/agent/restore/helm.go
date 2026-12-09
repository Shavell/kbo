package restore

import (
	"fmt"
	"strings"

	"github.com/Shavell/kbo/internal/application"
	"github.com/Shavell/kbo/internal/filter"
	"github.com/Shavell/kbo/internal/layout"
)

// checkReleaseMapping refuses a restore whose namespace mapping would move
// the storage of a Helm release (its sh.helm.release.v1.* Secrets or
// ConfigMaps) to another namespace. Helm keeps the namespace of a release
// inside that storage and in the manifests of every revision, so a moved
// release would be listed in the new namespace but upgraded, rolled back
// and uninstalled in the old one. The check looks at every object the
// namespace and resource filters select, whatever the stage, so that a
// refused restore changes nothing.
func checkReleaseMapping(index layout.ManifestIndex, sel selection, mapping namespaceMapping) error {
	if len(mapping) == 0 {
		return nil
	}
	var moved []string
	for _, e := range index.Objects {
		res := filter.Resource{Group: e.Group, Resource: e.Resource}
		if e.Namespace == "" || e.Group != "" || (e.Resource != "secrets" && e.Resource != "configmaps") ||
			!strings.HasPrefix(e.Name, application.ReleaseSecretPrefix) {
			continue
		}
		if to := mapping.target(e.Namespace); to != e.Namespace && sel.namespace(e.Namespace) && sel.resource(res) {
			moved = append(moved, fmt.Sprintf("%s/%s to %s", e.Namespace, e.Name, to))
		}
	}
	if len(moved) == 0 {
		return nil
	}
	if len(moved) > 3 {
		moved = append(moved[:3], fmt.Sprintf("and %d more", len(moved)-3))
	}
	return fmt.Errorf("the namespace mapping would move the storage of Helm releases (%s): Helm keeps a release's namespace inside it, "+
		"so the release would not work in the new namespace; restore these namespaces without a mapping", strings.Join(moved, ", "))
}
