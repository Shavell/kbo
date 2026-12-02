// Package filter implements the namespace and resource type selections of
// the kbo API (NamespaceFilter and ResourceFilter).
package filter

import (
	"path"
	"strings"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// Namespaces returns a function that reports whether a namespace is
// selected: it matches an inclusion (or there is none) and no exclusion.
// Entries are names or patterns in which "*" stands for any run of
// characters.
func Namespaces(f kbov1.NamespaceFilter) func(namespace string) bool {
	return func(namespace string) bool {
		if matchAny(f.ExcludedNamespaces, namespace) {
			return false
		}
		return len(f.IncludedNamespaces) == 0 || matchAny(f.IncludedNamespaces, namespace)
	}
}

// NamesNamespace reports whether the inclusions name the namespace itself,
// not merely match it with a pattern. System namespaces are restored only
// when they are named.
func NamesNamespace(f kbov1.NamespaceFilter, namespace string) bool {
	for _, entry := range f.IncludedNamespaces {
		if entry == namespace {
			return true
		}
	}
	return false
}

func matchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if p == name {
			return true
		}
		// A pattern is only its stars: every other character is literal,
		// also the ones path.Match would read as syntax.
		if strings.Contains(p, "*") && matchStar(p, name) {
			return true
		}
	}
	return false
}

// matchStar matches name against a pattern whose only special character is
// "*".
func matchStar(pattern, name string) bool {
	escaped := strings.NewReplacer(`\`, `\\`, `?`, `\?`, `[`, `\[`).Replace(pattern)
	ok, err := path.Match(escaped, name)
	return err == nil && ok
}

// Resource identifies a resource type: its plural name and its API group
// (empty for the core group).
type Resource struct {
	Group    string
	Resource string
}

// String returns "<resource>.<group>", or "<resource>" for the core group.
func (r Resource) String() string {
	if r.Group == "" {
		return r.Resource
	}
	return r.Resource + "." + r.Group
}

// Resources returns a function that reports whether a resource type is
// selected: it matches an inclusion (or there is none) and no exclusion.
// An entry is "<resource>.<group>", "<resource>" (that plural name in any
// group), "*.<group>" (every resource of the group) or "*".
func Resources(f kbov1.ResourceFilter) func(Resource) bool {
	return func(r Resource) bool {
		if matchAnyResource(f.ExcludedResources, r) {
			return false
		}
		return len(f.IncludedResources) == 0 || matchAnyResource(f.IncludedResources, r)
	}
}

// NamesResource reports whether the inclusions name the resource type
// itself ("<resource>.<group>", or "<resource>"), not merely match it with
// a wildcard. Resource types that are left out by default are exported
// only when they are named.
func NamesResource(f kbov1.ResourceFilter, r Resource) bool {
	for _, entry := range f.IncludedResources {
		if !strings.Contains(entry, "*") && matchResource(entry, r) {
			return true
		}
	}
	return false
}

func matchAnyResource(entries []string, r Resource) bool {
	for _, entry := range entries {
		if matchResource(entry, r) {
			return true
		}
	}
	return false
}

func matchResource(entry string, r Resource) bool {
	entry = strings.ToLower(entry)
	switch {
	case entry == "*":
		return true
	case strings.HasPrefix(entry, "*."):
		return r.Group == entry[2:]
	}
	name, group, hasGroup := strings.Cut(entry, ".")
	if !hasGroup {
		return r.Resource == name
	}
	return r.Resource == name && r.Group == group
}
