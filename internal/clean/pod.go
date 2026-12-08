package clean

import (
	"encoding/json"
	"strings"
)

const tokenVolumePrefix = "kube-api-access-"

// defaultTolerationKeys are the taints every Pod tolerates for five
// minutes unless it says otherwise; the API server adds the tolerations.
var defaultTolerationKeys = map[string]bool{
	"node.kubernetes.io/not-ready":   true,
	"node.kubernetes.io/unreachable": true,
}

// containerLists are the fields of a pod spec that hold containers.
var containerLists = []string{"containers", "initContainers", "ephemeralContainers"}

// cleanPod removes what scheduling and admission added to a Pod: the node,
// the injected service account token volume with its mounts and the
// default tolerations. It is for Pod objects only; a pod template never
// went through scheduling or admission.
func cleanPod(obj map[string]any) {
	spec := nestedMap(obj, "spec")
	if spec == nil {
		return
	}
	delete(spec, "nodeName")
	// serviceAccount is the deprecated twin the API server keeps in step
	// with serviceAccountName. Alone it is the only place the account is
	// named, so it goes only when the twin is there.
	if name, ok := spec["serviceAccountName"].(string); ok && name != "" {
		delete(spec, "serviceAccount")
	}
	removeTokenVolumes(spec)
	filterList(spec, "tolerations", isDefaultToleration)
}

// removeTokenVolumes removes the projected volumes named kube-api-access-*
// and every mount of them. Admission injects such a volume into each Pod,
// under a random name.
func removeTokenVolumes(spec map[string]any) {
	removed := map[string]bool{}
	filterList(spec, "volumes", func(item any) bool {
		volume, ok := item.(map[string]any)
		if !ok {
			return false
		}
		name, _ := volume["name"].(string)
		if _, projected := volume["projected"].(map[string]any); !projected || !strings.HasPrefix(name, tokenVolumePrefix) {
			return false
		}
		removed[name] = true
		return true
	})
	if len(removed) == 0 {
		return
	}
	for _, field := range containerLists {
		containers, _ := spec[field].([]any)
		for _, item := range containers {
			container, ok := item.(map[string]any)
			if !ok {
				continue
			}
			filterList(container, "volumeMounts", func(item any) bool {
				mount, ok := item.(map[string]any)
				if !ok {
					return false
				}
				name, _ := mount["name"].(string)
				return removed[name]
			})
		}
	}
}

// isDefaultToleration reports whether item is exactly a toleration the API
// server adds: one of the two keys, Exists, NoExecute, 300 seconds and
// nothing else. Any other value was written by the author.
func isDefaultToleration(item any) bool {
	toleration, ok := item.(map[string]any)
	if !ok || len(toleration) != 4 {
		return false
	}
	key, _ := toleration["key"].(string)
	return defaultTolerationKeys[key] &&
		toleration["operator"] == "Exists" &&
		toleration["effect"] == "NoExecute" &&
		isNumber(toleration["tolerationSeconds"], 300)
}

// isNumber reports whether value is the number want in one of the forms a
// decoded JSON document holds numbers in.
func isNumber(value any, want int64) bool {
	switch v := value.(type) {
	case int64:
		return v == want
	case int:
		return int64(v) == want
	case float64:
		return v == float64(want)
	case json.Number:
		n, err := v.Int64()
		return err == nil && n == want
	}
	return false
}
