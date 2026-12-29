package cmdb

// ConfirmedLogNamespace resolves only the namespaced identity recorded by
// Kubernetes discovery. Labels and attributes are not evidence of resource scope.
func (r Resource) ConfirmedLogNamespace(environment string, clusterID int64) (string, bool) {
	if environment == "" || clusterID <= 0 || r.Env != environment || r.RefID != clusterID ||
		r.Status != "confirmed" || r.RefModule != "k8s" || r.Type != "namespace" {
		return "", false
	}
	key, _, ok := kubernetesKey(clusterID, KubernetesObject{Kind: "Namespace", Name: r.Name})
	if !ok || key != r.MergeKey {
		return "", false
	}
	return r.Name, true
}
