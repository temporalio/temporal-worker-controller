package controller

import (
	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// Deprecated kinds are watched purely for legacy compatibility, so their watches are
// opportunistic — "watch it if it's there": when the cluster does not serve the kind,
// the watch is skipped and logged instead of failing startup. Current kinds
// (WorkerDeployment, Connection, ClusterConnection, WorkerResourceTemplate) must keep
// failing loudly when their CRDs are absent and deliberately do NOT use this helper.

// DeprecatedKindServed reports whether the manager's RESTMapper serves the kind of obj.
// Only NoKindMatchError is treated as "not served"; any other outcome keeps the caller
// wiring the watch so that real failures surface loudly.
func DeprecatedKindServed(mgr ctrl.Manager, obj client.Object) bool {
	gvk, err := apiutil.GVKForObject(obj, mgr.GetScheme())
	if err != nil {
		// Without a GVK we cannot probe; wire the watch and let it fail loudly.
		mgr.GetLogger().Error(err, "cannot determine GVK for deprecated kind; wiring its watch", "object", obj)
		return true
	}
	if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind()); err != nil {
		if meta.IsNoMatchError(err) {
			mgr.GetLogger().Info("skipping deprecated watch: kind not served by the cluster", "groupKind", gvk.GroupKind().String())
			return false
		}
		// Unexpected mapper errors are not "absent"; keep the watch wired so failures
		// surface loudly rather than silently skipping a kind that may exist.
	}
	return true
}
