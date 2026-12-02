package filter

import (
	"testing"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

func TestNamespaces(t *testing.T) {
	cases := []struct {
		name      string
		filter    kbov1.NamespaceFilter
		namespace string
		want      bool
	}{
		{"an empty filter selects every namespace", kbov1.NamespaceFilter{}, "shop", true},
		{"an inclusion selects the named namespace", kbov1.NamespaceFilter{IncludedNamespaces: []string{"shop"}}, "shop", true},
		{"an inclusion leaves out the others", kbov1.NamespaceFilter{IncludedNamespaces: []string{"shop"}}, "blog", false},
		{"a star alone selects every namespace", kbov1.NamespaceFilter{IncludedNamespaces: []string{"*"}}, "blog", true},
		{"a pattern matches by prefix", kbov1.NamespaceFilter{IncludedNamespaces: []string{"team-*"}}, "team-a", true},
		{"a pattern does not match another prefix", kbov1.NamespaceFilter{IncludedNamespaces: []string{"team-*"}}, "steam-a", false},
		{"a pattern matches in the middle", kbov1.NamespaceFilter{IncludedNamespaces: []string{"*-prod-*"}}, "eu-prod-1", true},
		{"an exclusion wins over an inclusion", kbov1.NamespaceFilter{IncludedNamespaces: []string{"*"}, ExcludedNamespaces: []string{"kube-system"}}, "kube-system", false},
		{"an exclusion pattern wins over a named inclusion", kbov1.NamespaceFilter{IncludedNamespaces: []string{"kube-system"}, ExcludedNamespaces: []string{"kube-*"}}, "kube-system", false},
		{"an exclusion alone selects the rest", kbov1.NamespaceFilter{ExcludedNamespaces: []string{"kube-*"}}, "shop", true},
		{"a question mark is not a wildcard", kbov1.NamespaceFilter{IncludedNamespaces: []string{"sho?*"}}, "shop", false},
		{"a bracket is not a character class", kbov1.NamespaceFilter{IncludedNamespaces: []string{"[a-z]*"}}, "shop", false},
	}
	for _, tc := range cases {
		if got := Namespaces(tc.filter)(tc.namespace); got != tc.want {
			t.Errorf("%s: selected = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNamesNamespace(t *testing.T) {
	f := kbov1.NamespaceFilter{IncludedNamespaces: []string{"kube-system", "team-*"}}
	if !NamesNamespace(f, "kube-system") {
		t.Error("a namespace listed by name is not reported as named")
	}
	if NamesNamespace(f, "team-a") {
		t.Error("a namespace matched by a pattern is reported as named")
	}
	if NamesNamespace(kbov1.NamespaceFilter{IncludedNamespaces: []string{"*"}}, "kube-system") {
		t.Error("the star names a namespace")
	}
	if NamesNamespace(kbov1.NamespaceFilter{}, "kube-system") {
		t.Error("an empty filter names a namespace")
	}
}

func TestResources(t *testing.T) {
	deployments := Resource{Group: "apps", Resource: "deployments"}
	secrets := Resource{Resource: "secrets"}
	certificates := Resource{Group: "cert-manager.io", Resource: "certificates"}
	csrs := Resource{Group: "certificates.k8s.io", Resource: "certificatesigningrequests"}

	cases := []struct {
		name     string
		filter   kbov1.ResourceFilter
		resource Resource
		want     bool
	}{
		{"an empty filter selects every resource", kbov1.ResourceFilter{}, deployments, true},
		{"resource.group selects that resource", kbov1.ResourceFilter{IncludedResources: []string{"deployments.apps"}}, deployments, true},
		{"resource.group leaves out another group", kbov1.ResourceFilter{IncludedResources: []string{"deployments.extensions"}}, deployments, false},
		{"a bare name selects the core resource", kbov1.ResourceFilter{IncludedResources: []string{"secrets"}}, secrets, true},
		{"a bare name selects that name in any group", kbov1.ResourceFilter{IncludedResources: []string{"deployments"}}, deployments, true},
		{"a bare name leaves out other names", kbov1.ResourceFilter{IncludedResources: []string{"secrets"}}, deployments, false},
		{"a group wildcard selects the group", kbov1.ResourceFilter{IncludedResources: []string{"*.cert-manager.io"}}, certificates, true},
		{"a group wildcard leaves out other groups", kbov1.ResourceFilter{IncludedResources: []string{"*.cert-manager.io"}}, csrs, false},
		{"a group with dots is matched as a whole", kbov1.ResourceFilter{IncludedResources: []string{"certificatesigningrequests.certificates.k8s.io"}}, csrs, true},
		{"the star selects everything", kbov1.ResourceFilter{IncludedResources: []string{"*"}}, certificates, true},
		{"an exclusion wins over an inclusion", kbov1.ResourceFilter{IncludedResources: []string{"*"}, ExcludedResources: []string{"secrets"}}, secrets, false},
		{"an exclusion alone selects the rest", kbov1.ResourceFilter{ExcludedResources: []string{"secrets"}}, deployments, true},
		{"entries are matched without regard to case", kbov1.ResourceFilter{IncludedResources: []string{"Deployments.Apps"}}, deployments, true},
	}
	for _, tc := range cases {
		if got := Resources(tc.filter)(tc.resource); got != tc.want {
			t.Errorf("%s: selected = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNamesResource(t *testing.T) {
	nodes := Resource{Resource: "nodes"}
	events := Resource{Group: "events.k8s.io", Resource: "events"}
	cases := []struct {
		name     string
		included []string
		resource Resource
		want     bool
	}{
		{"a bare name names the resource", []string{"nodes"}, nodes, true},
		{"resource.group names the resource", []string{"events.events.k8s.io"}, events, true},
		{"the star does not name a resource", []string{"*"}, nodes, false},
		{"a group wildcard does not name a resource", []string{"*.events.k8s.io"}, events, false},
		{"another resource does not name it", []string{"pods"}, nodes, false},
		{"an empty list names nothing", nil, nodes, false},
	}
	for _, tc := range cases {
		if got := NamesResource(kbov1.ResourceFilter{IncludedResources: tc.included}, tc.resource); got != tc.want {
			t.Errorf("%s: named = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestResourceString(t *testing.T) {
	if got := (Resource{Group: "apps", Resource: "deployments"}).String(); got != "deployments.apps" {
		t.Errorf("String = %q, want deployments.apps", got)
	}
	if got := (Resource{Resource: "secrets"}).String(); got != "secrets" {
		t.Errorf("String = %q, want secrets", got)
	}
}
