package clean

import "strings"

const (
	provisionerAnnotation     = "volume.kubernetes.io/storage-provisioner"
	betaProvisionerAnnotation = "volume.beta.kubernetes.io/storage-provisioner"

	serviceAccountTokenType = "kubernetes.io/service-account-token"
	serviceAccountUID       = "kubernetes.io/service-account.uid"
)

// cleanKind applies the rules of the object's kind to out, the copy the
// general rules already went over. original is the object as it was
// exported, for the rules that depend on what the general rules removed.
func cleanKind(out, original map[string]any) {
	apiVersion, _ := out["apiVersion"].(string)
	kind, _ := out["kind"].(string)
	group := ""
	if g, _, found := strings.Cut(apiVersion, "/"); found {
		group = g
	}
	switch {
	case group == "" && kind == "Service":
		cleanService(out)
	case group == "" && kind == "Pod":
		cleanPod(out)
	case group == "" && kind == "PersistentVolumeClaim":
		cleanClaim(out, original)
	case group == "" && kind == "PersistentVolume":
		cleanVolume(out)
	case group == "" && kind == "Secret":
		cleanSecret(out)
	case group == "" && kind == "ServiceAccount":
		// Legacy references to token Secrets, which are generated.
		delete(out, "secrets")
	case group == "" && kind == "Namespace":
		cleanNamespace(out)
	case group == "batch" && kind == "Job":
		cleanJob(out)
	}
}

// cleanService removes what the API server allocated: the cluster
// addresses, the health check port and the defaulted address family.
func cleanService(obj map[string]any) {
	spec := nestedMap(obj, "spec")
	if spec == nil {
		return
	}
	// "None" is not an allocation but the author's choice of a headless
	// Service; it stays, in both fields.
	if !isHeadless(spec) {
		delete(spec, "clusterIP")
		delete(spec, "clusterIPs")
	}
	delete(spec, "healthCheckNodePort")
	// A single-stack Service with one family is what the API server makes
	// of a Service that says nothing; keeping the family would pin the
	// Service to the address family of the cluster it came from.
	if families, ok := spec["ipFamilies"].([]any); ok && len(families) == 1 && spec["ipFamilyPolicy"] == "SingleStack" {
		delete(spec, "ipFamilies")
		delete(spec, "ipFamilyPolicy")
	}
}

func isHeadless(spec map[string]any) bool {
	if ip, found := spec["clusterIP"]; found {
		return ip == "None"
	}
	ips, ok := spec["clusterIPs"].([]any)
	return ok && len(ips) == 1 && ips[0] == "None"
}

// cleanClaim removes the binding of a dynamically provisioned claim, so
// that the restored claim is provisioned again instead of waiting for a
// volume that does not exist. A claim without a provisioner annotation was
// bound to a volume somebody made; its volumeName is part of the manifest.
func cleanClaim(obj, original map[string]any) {
	annotations := nestedMap(original, "metadata", "annotations")
	_, provisioned := annotations[provisionerAnnotation]
	_, provisionedBeta := annotations[betaProvisionerAnnotation]
	if !provisioned && !provisionedBeta {
		return
	}
	if spec := nestedMap(obj, "spec"); spec != nil {
		delete(spec, "volumeName")
	}
}

// cleanVolume removes the identity of the bound claim from a
// PersistentVolume: with them the volume binds only to the claim object
// that no longer exists, without them to the restored claim of that name.
func cleanVolume(obj map[string]any) {
	if claimRef := nestedMap(obj, "spec", "claimRef"); claimRef != nil {
		delete(claimRef, "uid")
		delete(claimRef, "resourceVersion")
	}
}

// cleanJob removes the selector the API server generated from the Job's
// uid and the matching labels of the pod template; a Job that carries them
// is refused. With manualSelector the author wrote both.
func cleanJob(obj map[string]any) {
	spec := nestedMap(obj, "spec")
	if spec == nil || spec["manualSelector"] == true {
		return
	}
	delete(spec, "selector")
	if meta := nestedMap(spec, "template", "metadata"); meta != nil {
		filterMap(meta, "labels", func(key string) bool {
			return key == "controller-uid" || key == "batch.kubernetes.io/controller-uid"
		})
	}
}

// cleanSecret removes the token of a service account token Secret and the
// uid of the account it was issued for: both are generated again for the
// restored ServiceAccount, and the old ones are worthless.
func cleanSecret(obj map[string]any) {
	if obj["type"] != serviceAccountTokenType {
		return
	}
	delete(obj, "data")
	if meta := nestedMap(obj, "metadata"); meta != nil {
		filterMap(meta, "annotations", func(key string) bool { return key == serviceAccountUID })
	}
}

// cleanNamespace removes spec.finalizers, which the API server sets on
// every Namespace.
func cleanNamespace(obj map[string]any) {
	spec := nestedMap(obj, "spec")
	if spec == nil {
		return
	}
	delete(spec, "finalizers")
	if len(spec) == 0 {
		delete(obj, "spec")
	}
}
