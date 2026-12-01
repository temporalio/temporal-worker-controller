package controller

import (
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// Deprecated kinds are watched opportunistically for legacy compatibility: only they may
// auto-skip when not served. Current kinds must fail loudly and never use this helper.

// DeprecatedKindServed reports whether the cluster serves the kind, logging the single
// authoritative skip line when it does not. Use kindServed when another call site already
// logs for the kind.
func DeprecatedKindServed(mgr ctrl.Manager, obj client.Object) bool {
	if kindServed(mgr, obj) {
		return true
	}
	// Cannot fail here since kindServed returned false; guarded for future changes.
	gvk, err := apiutil.GVKForObject(obj, mgr.GetScheme())
	if err != nil {
		gvk = schema.GroupVersionKind{}
	}
	mgr.GetLogger().Info("skipping deprecated watch: kind not served by the cluster", "groupKind", gvk.GroupKind().String())
	return false
}

// kindServed is the silent form of DeprecatedKindServed. Only NoKindMatchError counts as
// not served; other errors keep the watch wired so failures stay loud.
func kindServed(mgr ctrl.Manager, obj client.Object) bool {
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
