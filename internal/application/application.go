// Package application resolves the applications of a Backup
// (spec.applications) to their closures: the objects an application is
// made of and needs to run (docs/design.md §5.6).
//
// The closure is computed from what a Source can read. The manifest agent
// reads every resource type and gets the whole closure; the operator
// reads only workloads and claims and gets the claims of the closure,
// which are the same claims: they follow from workloads and claims alone.
package application

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// Annotations and labels of Helm 3.
const (
	AnnotationReleaseName      = "meta.helm.sh/release-name"
	AnnotationReleaseNamespace = "meta.helm.sh/release-namespace"
	// ReleaseSecretType is the type of the Secrets that store a release.
	ReleaseSecretType = "helm.sh/release.v1"
	// ReleaseSecretPrefix starts the name of every release Secret:
	// sh.helm.release.v1.<release>.v<revision>.
	ReleaseSecretPrefix = "sh.helm.release.v1."
)

// Resource is a resource type a Source serves, in the version it reads.
type Resource struct {
	Group      string
	Version    string
	Resource   string
	Kind       string
	Namespaced bool
}

// GVR returns the group, version and resource.
func (r Resource) GVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: r.Group, Version: r.Version, Resource: r.Resource}
}

// Ref names one object: its resource type (group and plural name), its
// namespace (empty for a cluster-scoped object) and its name.
type Ref struct {
	Group     string
	Resource  string
	Namespace string
	Name      string
}

// String returns "<resource>.<group> <namespace>/<name>".
func (r Ref) String() string {
	res := r.Resource
	if r.Group != "" {
		res += "." + r.Group
	}
	if r.Namespace == "" {
		return res + " " + r.Name
	}
	return res + " " + r.Namespace + "/" + r.Name
}

// Source reads the cluster for the resolution.
type Source interface {
	// Resources returns the resource types the source reads. A type it
	// does not return is treated as not served: the closure holds none of
	// its objects.
	Resources() []Resource
	// Get returns one object; nil without an error when it does not exist.
	Get(ctx context.Context, r Resource, namespace, name string) (*unstructured.Unstructured, error)
	// List calls visit for every object of the resource in the namespace
	// (every namespace when it is empty) that the label selector matches.
	List(ctx context.Context, r Resource, namespace, selector string, visit func(*unstructured.Unstructured)) error
}

// Options configure a resolution.
type Options struct {
	// ClusterResources adds the cluster-scoped objects of a closure:
	// ClusterRoles and ClusterRoleBindings bound to a workload's
	// ServiceAccount, the PersistentVolumes of its claims and the
	// cluster-scoped objects of a Helm release.
	ClusterResources bool
}

// Closure is what one application resolved to.
type Closure struct {
	Application kbov1.Application
	// Missing explains why the application was not found; empty when it was.
	Missing string
	// Objects are the objects of the closure. An object the application
	// refers to but that does not exist may be among them.
	Objects map[Ref]struct{}
}

// Claims returns the PersistentVolumeClaims of the closure, sorted.
func (c *Closure) Claims() []Ref {
	var claims []Ref
	for ref := range c.Objects {
		if ref.Group == "" && ref.Resource == "persistentvolumeclaims" {
			claims = append(claims, ref)
		}
	}
	slices.SortFunc(claims, compareRefs)
	return claims
}

// Resolution holds the closures of the applications of a Backup, in the
// order of the spec.
type Resolution struct {
	Closures []Closure
	// Warnings are resource types that could not be read while looking for
	// the objects of a Helm release: objects of these types may be missing
	// from its closure.
	Warnings []string
}

// Missing returns the messages of the applications that were not found.
func (r *Resolution) Missing() []string {
	var out []string
	for _, c := range r.Closures {
		if c.Missing != "" {
			out = append(out, c.Missing)
		}
	}
	return out
}

// Union returns every object of every closure, with the indexes of the
// closures that hold it.
func (r *Resolution) Union() map[Ref][]int {
	out := map[Ref][]int{}
	for i, c := range r.Closures {
		for ref := range c.Objects {
			out[ref] = append(out[ref], i)
		}
	}
	return out
}

// workloadResources maps the kinds of workload applications to their
// resource types.
var workloadResources = map[kbov1.WorkloadKind]schema.GroupResource{
	kbov1.WorkloadDeployment:  {Group: "apps", Resource: "deployments"},
	kbov1.WorkloadStatefulSet: {Group: "apps", Resource: "statefulsets"},
	kbov1.WorkloadDaemonSet:   {Group: "apps", Resource: "daemonsets"},
	kbov1.WorkloadJob:         {Group: "batch", Resource: "jobs"},
	kbov1.WorkloadCronJob:     {Group: "batch", Resource: "cronjobs"},
}

// neverInClosure are types a closure never holds: what the cluster makes
// from the objects of an application while it runs.
var neverInClosure = map[schema.GroupResource]bool{
	{Resource: "pods"}:                                      true,
	{Resource: "endpoints"}:                                 true,
	{Resource: "events"}:                                    true,
	{Group: "events.k8s.io", Resource: "events"}:            true,
	{Group: "discovery.k8s.io", Resource: "endpointslices"}: true,
	{Group: "apps", Resource: "replicasets"}:                true,
	{Group: "apps", Resource: "controllerrevisions"}:        true,
	{Group: "coordination.k8s.io", Resource: "leases"}:      true,
	{Group: kbov1.GroupName, Resource: "backups"}:           true,
	{Group: kbov1.GroupName, Resource: "restores"}:          true,
}

// Resource types the closure of a workload looks at.
var (
	grConfigMaps          = schema.GroupResource{Resource: "configmaps"}
	grSecrets             = schema.GroupResource{Resource: "secrets"}
	grServiceAccounts     = schema.GroupResource{Resource: "serviceaccounts"}
	grClaims              = schema.GroupResource{Resource: "persistentvolumeclaims"}
	grVolumes             = schema.GroupResource{Resource: "persistentvolumes"}
	grServices            = schema.GroupResource{Resource: "services"}
	grRoles               = schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "roles"}
	grRoleBindings        = schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "rolebindings"}
	grClusterRoles        = schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "clusterroles"}
	grClusterRoleBindings = schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "clusterrolebindings"}
	grIngresses           = schema.GroupResource{Group: "networking.k8s.io", Resource: "ingresses"}
	grNetworkPolicies     = schema.GroupResource{Group: "networking.k8s.io", Resource: "networkpolicies"}
	grHTTPRoutes          = schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "httproutes"}
	grAutoscalers         = schema.GroupResource{Group: "autoscaling", Resource: "horizontalpodautoscalers"}
	grDisruptionBudgets   = schema.GroupResource{Group: "policy", Resource: "poddisruptionbudgets"}
	grNamespaces          = schema.GroupResource{Resource: "namespaces"}
	grPriorityClasses     = schema.GroupResource{Group: "scheduling.k8s.io", Resource: "priorityclasses"}
	grRuntimeClasses      = schema.GroupResource{Group: "node.k8s.io", Resource: "runtimeclasses"}
)

// Objects every cluster makes by itself are shared by every application
// and never part of a closure: a restored copy of one would overwrite what
// the cluster maintains for all of them.
const (
	// labelBootstrapping marks the roles and bindings the API server makes.
	labelBootstrapping = "kubernetes.io/bootstrapping"
	// reservedPriorityClassPrefix starts the names of the PriorityClasses
	// the API server makes; no other PriorityClass may use it.
	reservedPriorityClassPrefix = "system-"
)

// Resolve computes the closure of every application. An error means the
// cluster could not be read; a missing application is not an error but a
// closure with Missing set.
func Resolve(ctx context.Context, src Source, apps []kbov1.Application, opts Options) (*Resolution, error) {
	r := &resolver{
		src:       src,
		opts:      opts,
		resources: map[schema.GroupResource]Resource{},
		lists:     map[listKey][]*unstructured.Unstructured{},
	}
	for _, res := range src.Resources() {
		r.resources[schema.GroupResource{Group: res.Group, Resource: res.Resource}] = res
	}
	out := &Resolution{}
	var releases []kbov1.HelmReleaseReference
	for _, app := range apps {
		if app.HelmRelease != nil {
			releases = append(releases, *app.HelmRelease)
		}
	}
	var annotated map[kbov1.HelmReleaseReference][]releaseObject
	if len(releases) > 0 {
		var err error
		if annotated, err = r.scanReleases(ctx, releases, out); err != nil {
			return nil, err
		}
	}
	for _, app := range apps {
		c := Closure{Application: app, Objects: map[Ref]struct{}{}}
		var err error
		if app.HelmRelease != nil {
			err = r.release(ctx, &c, *app.HelmRelease, annotated[*app.HelmRelease])
		} else {
			err = r.workloadApplication(ctx, &c, app)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", app, err)
		}
		if opts.ClusterResources {
			// The Namespace objects carry what the objects in them depend
			// on, such as the Pod Security level in their labels; without
			// them a restore creates the namespaces bare.
			for ref := range c.Objects {
				r.add(&c, grNamespaces, "", ref.Namespace)
			}
		}
		out.Closures = append(out.Closures, c)
	}
	return out, nil
}

type listKey struct {
	gr        schema.GroupResource
	namespace string
}

type resolver struct {
	src       Source
	opts      Options
	resources map[schema.GroupResource]Resource
	// lists caches the objects of a type in a namespace ("" for every
	// namespace), so that applications of the same namespace read it once.
	lists map[listKey][]*unstructured.Unstructured
}

// list returns the objects of a type in a namespace; none when the type is
// not served.
func (r *resolver) list(ctx context.Context, gr schema.GroupResource, namespace string) ([]*unstructured.Unstructured, error) {
	res, ok := r.resources[gr]
	if !ok {
		return nil, nil
	}
	key := listKey{gr, namespace}
	if objs, ok := r.lists[key]; ok {
		return objs, nil
	}
	var objs []*unstructured.Unstructured
	if err := r.src.List(ctx, res, namespace, "", func(obj *unstructured.Unstructured) {
		objs = append(objs, obj.DeepCopy())
	}); err != nil {
		return nil, fmt.Errorf("list %s: %w", gr, err)
	}
	slices.SortFunc(objs, func(a, b *unstructured.Unstructured) int {
		return strings.Compare(a.GetNamespace()+"/"+a.GetName(), b.GetNamespace()+"/"+b.GetName())
	})
	r.lists[key] = objs
	return objs, nil
}

func (r *resolver) add(c *Closure, gr schema.GroupResource, namespace, name string) {
	if name == "" || neverInClosure[gr] {
		return
	}
	c.Objects[Ref{Group: gr.Group, Resource: gr.Resource, Namespace: namespace, Name: name}] = struct{}{}
}

// workloadApplication resolves a workload named by kind, namespace and name.
func (r *resolver) workloadApplication(ctx context.Context, c *Closure, app kbov1.Application) error {
	gr, ok := workloadResources[app.Kind]
	if !ok {
		c.Missing = fmt.Sprintf("%s: %q is not a kind of workload", app, app.Kind)
		return nil
	}
	res, ok := r.resources[gr]
	if !ok {
		c.Missing = fmt.Sprintf("%s: the cluster does not serve %s", app, gr)
		return nil
	}
	obj, err := r.src.Get(ctx, res, app.Namespace, app.Name)
	if err != nil {
		return err
	}
	if obj == nil {
		c.Missing = fmt.Sprintf("%s does not exist", app)
		return nil
	}
	return r.workload(ctx, c, app.Kind, obj)
}

// podTemplatePaths are the fields of each kind of workload that hold its
// pod template.
var podTemplatePaths = map[kbov1.WorkloadKind][]string{
	kbov1.WorkloadDeployment:  {"spec", "template"},
	kbov1.WorkloadStatefulSet: {"spec", "template"},
	kbov1.WorkloadDaemonSet:   {"spec", "template"},
	kbov1.WorkloadJob:         {"spec", "template"},
	kbov1.WorkloadCronJob:     {"spec", "jobTemplate", "spec", "template"},
}

// workload adds the closure of one workload object of a kind.
func (r *resolver) workload(ctx context.Context, c *Closure, kind kbov1.WorkloadKind, obj *unstructured.Unstructured) error {
	ns := obj.GetNamespace()
	r.add(c, workloadResources[kind], ns, obj.GetName())

	var template corev1.PodTemplateSpec
	if raw, found, _ := unstructured.NestedMap(obj.Object, podTemplatePaths[kind]...); found {
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &template); err != nil {
			return fmt.Errorf("read the pod template of %s %s/%s: %w", kind, ns, obj.GetName(), err)
		}
	}
	spec := &template.Spec
	r.podReferences(c, ns, spec)

	// The ServiceAccount, the pull Secrets it adds to the pod, and what
	// binds it to roles.
	account := cmp.Or(spec.ServiceAccountName, spec.DeprecatedServiceAccount, "default")
	r.add(c, grServiceAccounts, ns, account)
	if res, ok := r.resources[grServiceAccounts]; ok {
		sa, err := r.src.Get(ctx, res, ns, account)
		if err != nil {
			return err
		}
		if sa != nil {
			pulls, _, _ := unstructured.NestedSlice(sa.Object, "imagePullSecrets")
			for _, p := range pulls {
				if m, ok := p.(map[string]any); ok {
					name, _ := m["name"].(string)
					r.add(c, grSecrets, ns, name)
				}
			}
		}
	}
	if err := r.bindings(ctx, c, ns, account); err != nil {
		return err
	}
	if r.opts.ClusterResources {
		if name := spec.PriorityClassName; !strings.HasPrefix(name, reservedPriorityClassPrefix) {
			r.add(c, grPriorityClasses, "", name)
		}
		if spec.RuntimeClassName != nil {
			r.add(c, grRuntimeClasses, "", *spec.RuntimeClassName)
		}
	}

	// Claims: the ones the pods mount, and for a StatefulSet the ones its
	// claim templates made.
	claims, err := r.list(ctx, grClaims, ns)
	if err != nil {
		return err
	}
	mounted := map[string]bool{}
	for _, v := range spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			mounted[v.PersistentVolumeClaim.ClaimName] = true
		}
	}
	if kind == kbov1.WorkloadStatefulSet {
		templates, _, _ := unstructured.NestedSlice(obj.Object, "spec", "volumeClaimTemplates")
		for _, t := range templates {
			m, _ := t.(map[string]any)
			name, _, _ := unstructured.NestedString(m, "metadata", "name")
			if name == "" {
				continue
			}
			pattern := regexp.MustCompile("^" + regexp.QuoteMeta(name+"-"+obj.GetName()+"-") + "[0-9]+$")
			for _, claim := range claims {
				if pattern.MatchString(claim.GetName()) {
					mounted[claim.GetName()] = true
				}
			}
		}
	}
	for name := range mounted {
		r.add(c, grClaims, ns, name)
	}
	if r.opts.ClusterResources {
		for _, claim := range claims {
			if mounted[claim.GetName()] {
				volume, _, _ := unstructured.NestedString(claim.Object, "spec", "volumeName")
				r.add(c, grVolumes, "", volume)
			}
		}
	}

	return r.traffic(ctx, c, kind, obj, template.Labels)
}

// podReferences adds the ConfigMaps, Secrets and claims a pod spec names.
func (r *resolver) podReferences(c *Closure, ns string, spec *corev1.PodSpec) {
	for _, p := range spec.ImagePullSecrets {
		r.add(c, grSecrets, ns, p.Name)
	}
	for _, v := range spec.Volumes {
		switch {
		case v.ConfigMap != nil:
			r.add(c, grConfigMaps, ns, v.ConfigMap.Name)
		case v.Secret != nil:
			r.add(c, grSecrets, ns, v.Secret.SecretName)
		case v.Projected != nil:
			for _, s := range v.Projected.Sources {
				if s.ConfigMap != nil {
					r.add(c, grConfigMaps, ns, s.ConfigMap.Name)
				}
				if s.Secret != nil {
					r.add(c, grSecrets, ns, s.Secret.Name)
				}
			}
		case v.CSI != nil && v.CSI.NodePublishSecretRef != nil:
			r.add(c, grSecrets, ns, v.CSI.NodePublishSecretRef.Name)
		}
	}
	var containers []corev1.Container
	containers = append(containers, spec.InitContainers...)
	containers = append(containers, spec.Containers...)
	for _, e := range spec.EphemeralContainers {
		containers = append(containers, corev1.Container{Env: e.Env, EnvFrom: e.EnvFrom})
	}
	for _, ctr := range containers {
		for _, from := range ctr.EnvFrom {
			if from.ConfigMapRef != nil {
				r.add(c, grConfigMaps, ns, from.ConfigMapRef.Name)
			}
			if from.SecretRef != nil {
				r.add(c, grSecrets, ns, from.SecretRef.Name)
			}
		}
		for _, env := range ctr.Env {
			if env.ValueFrom == nil {
				continue
			}
			if ref := env.ValueFrom.ConfigMapKeyRef; ref != nil {
				r.add(c, grConfigMaps, ns, ref.Name)
			}
			if ref := env.ValueFrom.SecretKeyRef; ref != nil {
				r.add(c, grSecrets, ns, ref.Name)
			}
		}
	}
}

// bindings adds the RoleBindings of every namespace that bind the
// ServiceAccount, with their Roles, and with ClusterResources the
// ClusterRoleBindings that bind it, with their ClusterRoles. Roles and
// bindings the API server makes itself are left out.
func (r *resolver) bindings(ctx context.Context, c *Closure, ns, account string) error {
	bound := func(obj *unstructured.Unstructured) bool {
		subjects, _, _ := unstructured.NestedSlice(obj.Object, "subjects")
		for _, s := range subjects {
			m, _ := s.(map[string]any)
			kind, _ := m["kind"].(string)
			name, _ := m["name"].(string)
			namespace, _ := m["namespace"].(string)
			if namespace == "" {
				namespace = obj.GetNamespace()
			}
			if kind == "ServiceAccount" && name == account && namespace == ns {
				return true
			}
		}
		return false
	}
	// A RoleBinding in another namespace may grant the ServiceAccount
	// access there.
	roleBindings, err := r.list(ctx, grRoleBindings, "")
	if err != nil {
		return err
	}
	for _, b := range roleBindings {
		if !bound(b) || isBootstrap(b) {
			continue
		}
		r.add(c, grRoleBindings, b.GetNamespace(), b.GetName())
		kind, _, _ := unstructured.NestedString(b.Object, "roleRef", "kind")
		name, _, _ := unstructured.NestedString(b.Object, "roleRef", "name")
		switch {
		case kind == "Role":
			r.add(c, grRoles, b.GetNamespace(), name)
		case kind == "ClusterRole" && r.opts.ClusterResources:
			if err := r.clusterRole(ctx, c, name); err != nil {
				return err
			}
		}
	}
	if !r.opts.ClusterResources {
		return nil
	}
	clusterBindings, err := r.list(ctx, grClusterRoleBindings, "")
	if err != nil {
		return err
	}
	for _, b := range clusterBindings {
		if !bound(b) || isBootstrap(b) {
			continue
		}
		r.add(c, grClusterRoleBindings, "", b.GetName())
		if name, _, _ := unstructured.NestedString(b.Object, "roleRef", "name"); name != "" {
			if err := r.clusterRole(ctx, c, name); err != nil {
				return err
			}
		}
	}
	return nil
}

// clusterRole adds the ClusterRole a binding refers to, unless the API
// server made it (cluster-admin, admin, edit, view, system:*).
func (r *resolver) clusterRole(ctx context.Context, c *Closure, name string) error {
	if res, ok := r.resources[grClusterRoles]; ok {
		role, err := r.src.Get(ctx, res, "", name)
		if err != nil {
			return err
		}
		if role != nil && isBootstrap(role) {
			return nil
		}
	}
	r.add(c, grClusterRoles, "", name)
	return nil
}

// isBootstrap reports whether the API server made a role or binding.
func isBootstrap(obj *unstructured.Unstructured) bool {
	return obj.GetLabels()[labelBootstrapping] == "rbac-defaults"
}

// traffic adds the Services that select the workload's pods, the Ingresses
// and HTTPRoutes that route to them, and the autoscalers, disruption
// budgets and network policies of the workload.
func (r *resolver) traffic(ctx context.Context, c *Closure, kind kbov1.WorkloadKind, obj *unstructured.Unstructured, podLabels map[string]string) error {
	ns := obj.GetNamespace()
	set := labels.Set(podLabels)

	services, err := r.list(ctx, grServices, ns)
	if err != nil {
		return err
	}
	selected := map[string]bool{}
	for _, s := range services {
		selector, _, _ := unstructured.NestedStringMap(s.Object, "spec", "selector")
		if len(selector) > 0 && labels.SelectorFromSet(selector).Matches(set) {
			selected[s.GetName()] = true
			r.add(c, grServices, ns, s.GetName())
		}
	}

	if len(selected) > 0 {
		ingresses, err := r.list(ctx, grIngresses, ns)
		if err != nil {
			return err
		}
		for _, ing := range ingresses {
			if !routesTo(ing, selected) {
				continue
			}
			r.add(c, grIngresses, ns, ing.GetName())
			tls, _, _ := unstructured.NestedSlice(ing.Object, "spec", "tls")
			for _, t := range tls {
				m, _ := t.(map[string]any)
				name, _ := m["secretName"].(string)
				r.add(c, grSecrets, ns, name)
			}
		}
		routes, err := r.list(ctx, grHTTPRoutes, "")
		if err != nil {
			return err
		}
		for _, route := range routes {
			if httpRouteTo(route, ns, selected) {
				r.add(c, grHTTPRoutes, route.GetNamespace(), route.GetName())
			}
		}
	}

	autoscalers, err := r.list(ctx, grAutoscalers, ns)
	if err != nil {
		return err
	}
	for _, hpa := range autoscalers {
		target, _, _ := unstructured.NestedStringMap(hpa.Object, "spec", "scaleTargetRef")
		if target["kind"] == string(kind) && target["name"] == obj.GetName() &&
			groupOf(target["apiVersion"]) == workloadResources[kind].Group {
			r.add(c, grAutoscalers, ns, hpa.GetName())
		}
	}

	budgets, err := r.list(ctx, grDisruptionBudgets, ns)
	if err != nil {
		return err
	}
	for _, pdb := range budgets {
		if selects(pdb, set, "spec", "selector") {
			r.add(c, grDisruptionBudgets, ns, pdb.GetName())
		}
	}
	policies, err := r.list(ctx, grNetworkPolicies, ns)
	if err != nil {
		return err
	}
	for _, np := range policies {
		if selects(np, set, "spec", "podSelector") {
			r.add(c, grNetworkPolicies, ns, np.GetName())
		}
	}
	return nil
}

// selects reports whether the label selector at path selects pods with
// the labels set. A missing selector selects nothing, an empty one every
// pod.
func selects(obj *unstructured.Unstructured, set labels.Set, path ...string) bool {
	raw, found, _ := unstructured.NestedMap(obj.Object, path...)
	if !found {
		return false
	}
	var ls metav1.LabelSelector
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &ls); err != nil {
		return false
	}
	selector, err := metav1.LabelSelectorAsSelector(&ls)
	return err == nil && selector.Matches(set)
}

// routesTo reports whether an Ingress sends traffic to one of the Services.
func routesTo(ing *unstructured.Unstructured, services map[string]bool) bool {
	if name, _, _ := unstructured.NestedString(ing.Object, "spec", "defaultBackend", "service", "name"); services[name] {
		return true
	}
	rules, _, _ := unstructured.NestedSlice(ing.Object, "spec", "rules")
	for _, rule := range rules {
		m, _ := rule.(map[string]any)
		paths, _, _ := unstructured.NestedSlice(m, "http", "paths")
		for _, p := range paths {
			pm, _ := p.(map[string]any)
			if name, _, _ := unstructured.NestedString(pm, "backend", "service", "name"); services[name] {
				return true
			}
		}
	}
	return false
}

// httpRouteTo reports whether an HTTPRoute sends traffic to one of the
// Services of the namespace.
func httpRouteTo(route *unstructured.Unstructured, ns string, services map[string]bool) bool {
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	for _, rule := range rules {
		m, _ := rule.(map[string]any)
		refs, _, _ := unstructured.NestedSlice(m, "backendRefs")
		for _, ref := range refs {
			b, _ := ref.(map[string]any)
			group, _ := b["group"].(string)
			kind, _ := b["kind"].(string)
			name, _ := b["name"].(string)
			namespace, _ := b["namespace"].(string)
			if namespace == "" {
				namespace = route.GetNamespace()
			}
			if group == "" && (kind == "" || kind == "Service") && namespace == ns && services[name] {
				return true
			}
		}
	}
	return false
}

// groupOf returns the group of an apiVersion ("apps/v1" → "apps", "v1" → "").
func groupOf(apiVersion string) string {
	group, _, found := strings.Cut(apiVersion, "/")
	if !found {
		return ""
	}
	return group
}

// releaseObject is an object a release's annotations name: its type, and
// the object itself for a workload, else only its name and namespace.
type releaseObject struct {
	gr  schema.GroupResource
	obj *unstructured.Unstructured
}

// scanReleases finds the objects every release's annotations name, in
// every resource type the source serves. A type that cannot be listed is a
// warning.
func (r *resolver) scanReleases(ctx context.Context, releases []kbov1.HelmReleaseReference, out *Resolution) (map[kbov1.HelmReleaseReference][]releaseObject, error) {
	wanted := map[kbov1.HelmReleaseReference]bool{}
	for _, rel := range releases {
		wanted[rel] = true
	}
	found := map[kbov1.HelmReleaseReference][]releaseObject{}
	resources := slices.SortedFunc(maps.Values(r.resources), func(a, b Resource) int {
		return strings.Compare(a.Group+"/"+a.Resource, b.Group+"/"+b.Resource)
	})
	for _, res := range resources {
		gr := schema.GroupResource{Group: res.Group, Resource: res.Resource}
		if neverInClosure[gr] || (!res.Namespaced && !r.opts.ClusterResources) {
			continue
		}
		err := r.src.List(ctx, res, "", "", func(obj *unstructured.Unstructured) {
			annotations := obj.GetAnnotations()
			rel := kbov1.HelmReleaseReference{Namespace: annotations[AnnotationReleaseNamespace], Name: annotations[AnnotationReleaseName]}
			if !wanted[rel] {
				return
			}
			keep := &unstructured.Unstructured{Object: map[string]any{}}
			if isWorkload(gr) {
				keep = obj.DeepCopy()
			}
			keep.SetNamespace(obj.GetNamespace())
			keep.SetName(obj.GetName())
			found[rel] = append(found[rel], releaseObject{gr: gr, obj: keep})
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s could not be listed while looking for the objects of Helm releases: %v", gr, err))
		}
	}
	return found, nil
}

// workloadKinds are the kinds of workloads in a fixed order.
var workloadKinds = []kbov1.WorkloadKind{
	kbov1.WorkloadCronJob, kbov1.WorkloadDaemonSet, kbov1.WorkloadDeployment, kbov1.WorkloadJob, kbov1.WorkloadStatefulSet,
}

func isWorkload(gr schema.GroupResource) bool {
	for _, w := range workloadResources {
		if w == gr {
			return true
		}
	}
	return false
}

// release adds the closure of a Helm release: its storage, every object
// its annotations name and the closure of each of its workloads.
func (r *resolver) release(ctx context.Context, c *Closure, rel kbov1.HelmReleaseReference, objects []releaseObject) error {
	selector := "owner=helm,name=" + rel.Name
	stored := false
	for _, gr := range []schema.GroupResource{grSecrets, grConfigMaps} {
		res, ok := r.resources[gr]
		if !ok {
			continue
		}
		err := r.src.List(ctx, res, rel.Namespace, selector, func(obj *unstructured.Unstructured) {
			if gr == grSecrets {
				if t, _, _ := unstructured.NestedString(obj.Object, "type"); t != ReleaseSecretType {
					return
				}
			}
			stored = true
			r.add(c, gr, rel.Namespace, obj.GetName())
		})
		if err != nil {
			return fmt.Errorf("list the storage of the release: %w", err)
		}
	}
	for _, o := range objects {
		r.add(c, o.gr, o.obj.GetNamespace(), o.obj.GetName())
	}
	if !stored && len(objects) == 0 {
		c.Missing = fmt.Sprintf("%s does not exist: no release Secret and no object of the release found", c.Application)
		return nil
	}
	for _, o := range objects {
		for _, kind := range workloadKinds {
			if workloadResources[kind] == o.gr {
				if err := r.workload(ctx, c, kind, o.obj); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func compareRefs(a, b Ref) int {
	return strings.Compare(a.Group+"\x00"+a.Resource+"\x00"+a.Namespace+"\x00"+a.Name,
		b.Group+"\x00"+b.Resource+"\x00"+b.Namespace+"\x00"+b.Name)
}

// SortedRefs returns the refs of a set, sorted.
func SortedRefs(set map[Ref]struct{}) []Ref {
	refs := slices.Collect(maps.Keys(set))
	slices.SortFunc(refs, compareRefs)
	return refs
}
