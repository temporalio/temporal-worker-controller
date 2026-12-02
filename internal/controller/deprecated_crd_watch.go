package controller

import (
	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// Deprecated kinds are watched opportunistically for legacy compatibility: only they may
// auto-skip when not served. Current kinds must fail loudly and never use this helper.
func DeprecatedKindServed(mgr ctrl.Manager, obj client.Object) bool {
	gvk, err := apiutil.GVKForObject(obj, mgr.GetScheme())
	if err != nil {
		// Without a GVK we cannot probe; wire the watch and let it fail loudly.
		return true
	}
	if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind()); err != nil {
		if meta.IsNoMatchError(err) {
			return false
		}
	}
	return true
}
