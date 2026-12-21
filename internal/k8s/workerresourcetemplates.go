package k8s

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
)

// RenderedHashLen is the number of hex characters used for rendered-object hashes stored in
// WorkerResourceTemplateVersionStatus.LastAppliedHash. 16 hex chars = 8 bytes = 64 bits,
// giving negligible collision probability across thousands of (WRT × BuildID) pairs.
const RenderedHashLen = 16

// FieldManager is the SSA field manager name used when applying
// WorkerResourceTemplate-rendered resources. A single constant per controller is the
// standard Kubernetes pattern (see e.g. the ResourceClaim controller).
// TODO: Use this when we apply SSA to all resources.
const FieldManager = "temporal-worker-controller"

const (
	// workerResourceTemplateMaxNameLen is the maximum length of a generated worker resource template name.
	// 47 is chosen to be safe for Deployment resources: a pod name is composed of
	// "{deployment-name}-{rs-hash}-{pod-hash}" where the hashes add ~17 characters,
	// and pod names must be ≤63 characters. Using 47 as the limit ensures that the
	// generated names work even if the user un-bans Deployment as a worker resource template
	// kind, avoiding special-casing per resource type.
	workerResourceTemplateMaxNameLen = 47

	// workerResourceTemplateHashLen is the number of hex characters used for the uniqueness suffix.
	// 8 hex chars = 4 bytes = 32 bits, giving negligible collision probability
	// (< 1 in 10^7 even across thousands of resources in a cluster).
	workerResourceTemplateHashLen = 8
)

// ComputeWorkerResourceTemplateName generates a deterministic, DNS-safe name for the worker resource template
// instance corresponding to a given (wdName, wrtName, buildID) triple.
//
// The name has the form:
//
//	{human-readable-prefix}-{8-char-hash}
//
// The 8-character hash is computed from the full untruncated triple BEFORE any length
// capping occurs. This guarantees that two different triples — including triples that
// differ only in the buildID — always produce different names, even if the human-readable
// prefix is truncated. The buildID is therefore always uniquely represented via the hash,
// regardless of how long wdName or wrtName are.
func ComputeWorkerResourceTemplateName(wdName, wrtName, buildID string) string {
	return hashSuffixedName(wdName+wrtName+buildID, wdName+ResourceNameSeparator+wrtName+ResourceNameSeparator+buildID)
}

// ComputeWorkerResourceTemplateGroupName names the copy of a worker resource template for one
// worker group's Deployment in a version. The default group keeps the name from
// ComputeWorkerResourceTemplateName, so templates of WorkerDeployments without groups keep
// their copies.
func ComputeWorkerResourceTemplateGroupName(wdName, wrtName, group, buildID string) string {
	if group == "" || group == temporaliov1alpha1.DefaultWorkerGroupName {
		return ComputeWorkerResourceTemplateName(wdName, wrtName, buildID)
	}
	return hashSuffixedName(
		wdName+WorkerDeploymentNameSeparator+wrtName+WorkerDeploymentNameSeparator+group+WorkerDeploymentNameSeparator+buildID,
		wdName+ResourceNameSeparator+wrtName+ResourceNameSeparator+group+ResourceNameSeparator+buildID,
	)
}

// WorkerResourceCopy identifies one rendered copy of a worker resource template: the Build ID
// of a version and the worker group of its Deployment.
type WorkerResourceCopy struct {
	BuildID     string
	WorkerGroup string
}

// WorkerResourceCopyOf returns the copy a status entry refers to. An entry without a group
// refers to the default group.
func WorkerResourceCopyOf(v temporaliov1alpha1.WorkerResourceTemplateVersionStatus) WorkerResourceCopy {
	group := v.WorkerGroup
	if group == "" {
		group = temporaliov1alpha1.DefaultWorkerGroupName
	}
	return WorkerResourceCopy{BuildID: v.BuildID, WorkerGroup: group}
}

// hashSuffixedName returns readable, made DNS-safe and cut to fit in 47 characters,
// followed by an 8-hex hash of hashInput taken before any truncation.
func hashSuffixedName(hashInput, readable string) string {
	suffix := ResourceNameSeparator + HashString(hashInput)[:workerResourceTemplateHashLen]
	prefix := TruncateString(CleanStringForDNS(readable), workerResourceTemplateMaxNameLen-len(suffix))
	// Trim any trailing separator that results from truncating mid-segment.
	return strings.TrimRight(prefix, ResourceNameSeparator) + suffix
}

// RenderWorkerResourceTemplate produces the Unstructured object to apply via SSA for a given
// WorkerResourceTemplate and versioned Deployment.
//
// Processing order:
//  0. Replay the admission webhook's pure spec validation (allowed kinds + structural
//     checks) — rejected specs fail here, before any rendering or apply. This covers
//     deployments without the admission webhook, where an out-of-allow-list WRT can
//     exist on the cluster; it is surfaced as an applyError exactly like a render failure.
//  1. Unmarshal spec.template into an Unstructured
//  2. Substitute per-version metric tokens in string values
//  3. Auto-inject scaleTargetRef, matchLabels, and KEDA temporal trigger metadata
//  4. Set metadata (name, namespace, labels, owner reference)
//
// An empty allowedKinds list rejects every kind (deny-all), mirroring the webhook's
// fail-closed semantics.
func RenderWorkerResourceTemplate(
	wrt *temporaliov1alpha1.WorkerResourceTemplate,
	deployment *appsv1.Deployment,
	buildID string,
	temporalNamespace string,
	stripTemporalMetricLabelPrefix bool,
	allowedKinds []string,
) (*unstructured.Unstructured, error) {
	// Step 0: replay the webhook's pure spec validation before rendering anything.
	if err := temporaliov1alpha1.ValidateWorkerResourceTemplateSpecForApply(wrt.Spec, allowedKinds); err != nil {
		return nil, fmt.Errorf("spec validation failed: %w", err)
	}

	// Step 1: unmarshal the raw template directly into an Unstructured object.
	obj := &unstructured.Unstructured{}
	if err := json.Unmarshal(wrt.Spec.Template.Raw, &obj.Object); err != nil {
		return nil, fmt.Errorf("failed to unmarshal spec.template: %w", err)
	}

	// The name of the Worker Deployment Kubernetes resource
	wdName := wrt.Spec.EffectiveWorkerDeploymentName()

	// The name of the Worker Deployment in Temporal Server, prefixed by the Kubernetes namespace of the resource
	serverWDName := computeWorkerDeploymentName(wrt.Namespace, wdName)

	selectorLabels := ComputeSelectorLabels(wdName, buildID)
	if deployment.Spec.Selector != nil {
		if group, ok := deployment.Spec.Selector.MatchLabels[WorkerGroupLabel]; ok {
			selectorLabels = ComputeWorkerGroupSelectorLabels(wdName, buildID, group)
		}
	}

	// Labels the controller appends to every metrics[*] selector matchLabels that is
	// present in the template (HPA: external.metric.selector.matchLabels; WPA:
	// external.metricSelector.matchLabels). These identify the exact per-version Prometheus series.
	// Ordering is not a concern: matchLabels is a map; encoding/json serialises map keys in
	// sorted order, so ComputeRenderedObjectHash is deterministic regardless of insertion order.
	//
	// Temporal Cloud OpenMetrics keeps hyphens in these values, so only the '/' in
	// <namespace>/<name> is rewritten (Kubernetes label values disallow it).
	// Self-hosted Server metrics, selected by stripTemporalMetricLabelPrefix, are
	// emitted by tally's default Prometheus sanitizer: every rune outside
	// [A-Za-z0-9_] becomes '_'. Auto-generated build IDs always contain '-', and
	// deployment names often contain '-' or '.', so the raw values never match
	// approximate_backlog_count (#693).
	deploymentLabel := cleanDeploymentNameForK8sLabelValue(serverWDName)
	buildIDLabel := buildID
	namespaceLabel := temporalNamespace
	if stripTemporalMetricLabelPrefix {
		deploymentLabel = sanitizePrometheusMetricLabelValue(serverWDName)
		buildIDLabel = sanitizePrometheusMetricLabelValue(buildID)
		namespaceLabel = sanitizePrometheusMetricLabelValue(temporalNamespace)
	}
	metricSelectorLabels := map[string]string{
		"temporal_worker_deployment_name": deploymentLabel,
		"temporal_worker_build_id":        buildIDLabel,
		"temporal_namespace":              namespaceLabel,
	}
	if stripTemporalMetricLabelPrefix {
		metricSelectorLabels = stripMetricLabelPrefix(metricSelectorLabels, "temporal_")
	}

	// Step 2: per-version metric tokens. Values match metricSelectorLabels.
	substituteMetricTemplateVars(obj.Object, metricSelectorLabels)

	// Step 3: auto-inject scaleTargetRef, selector.matchLabels, metric selector labels,
	// and KEDA Temporal trigger metadata. NestedFieldNoCopy returns a live reference so
	// mutations are reflected in obj.Object directly.
	if specRaw, ok, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec"); ok {
		if spec, ok := specRaw.(map[string]interface{}); ok {
			autoInjectFields(spec, deployment.Name, serverWDName, buildID, temporalNamespace, selectorLabels, metricSelectorLabels)
		}
	}

	// Step 4: set metadata using Unstructured typed methods.
	resourceName := ComputeWorkerResourceTemplateGroupName(wrt.Spec.EffectiveWorkerDeploymentName(), wrt.Name, WorkerGroupName(deployment), buildID)
	obj.SetName(resourceName)
	obj.SetNamespace(wrt.Namespace)

	// Merge selector labels into any labels already present in the template.
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	for k, v := range selectorLabels {
		labels[k] = v
	}
	obj.SetLabels(labels)

	// Set owner reference pointing to the WRT so k8s GC cleans up all rendered
	// resource copies when the WRT is deleted.
	// Sunset cleanup (Deployment deleted) is handled explicitly by the controller
	// via plan.DeleteWorkerResources rather than relying on Deployment GC ownership.
	blockOwnerDeletion := true
	isController := true
	obj.SetOwnerReferences([]metav1.OwnerReference{
		{
			APIVersion:         temporaliov1alpha1.GroupVersion.String(),
			Kind:               "WorkerResourceTemplate",
			Name:               wrt.Name,
			UID:                wrt.UID,
			BlockOwnerDeletion: &blockOwnerDeletion,
			Controller:         &isController,
		},
	})

	return obj, nil
}

// substituteMetricTemplateVars replaces {{<key>}} in every string under v for each
// key in vars. vars are the metric selector labels for this render, so the tokens
// match the injected matchLabels, including the unprefixed names when prefix
// stripping is enabled. Only the exact token is replaced.
func substituteMetricTemplateVars(v interface{}, vars map[string]string) {
	switch typed := v.(type) {
	case map[string]interface{}:
		for key, child := range typed {
			if s, ok := child.(string); ok {
				typed[key] = substituteMetricTemplateString(s, vars)
				continue
			}
			substituteMetricTemplateVars(child, vars)
		}
	case []interface{}:
		for i, child := range typed {
			if s, ok := child.(string); ok {
				typed[i] = substituteMetricTemplateString(s, vars)
				continue
			}
			substituteMetricTemplateVars(child, vars)
		}
	}
}

func substituteMetricTemplateString(s string, vars map[string]string) string {
	if !strings.Contains(s, "{{") {
		return s
	}
	for key, value := range vars {
		token := "{{" + key + "}}"
		if !strings.Contains(s, token) {
			continue
		}
		s = strings.ReplaceAll(s, token, value)
	}
	return s
}

// autoInjectFields applies the controller-owned injections to the top-level spec map:
//
//   - spec.selector.matchLabels: injected ONLY at this exact path when {} (empty).
//     Opt-in sentinel: absent = no injection; {} = inject pod selector labels.
//
//   - spec.metrics[*].external.metric.selector.matchLabels (HPA) and
//     spec.metrics[*].external.metricSelector.matchLabels (Watermark Pod Autoscaler,
//     datadoghq.com/v1alpha1): temporal metric labels
//     (temporal_worker_deployment_name, build_id, temporal_namespace) are merged in whenever
//     matchLabels is present (including {}). User labels like task_type coexist.
//     If matchLabels is absent, no injection occurs for that metric entry. Both shapes
//     may coexist in the same metrics list.
//
//   - spec.triggers[*].metadata (KEDA ScaledObject): for triggers of type "temporal",
//     workerDeploymentName, workerDeploymentBuildId, and namespace are set whenever
//     the key is present with the empty-string opt-in sentinel. The webhook rejects
//     non-empty values for these keys. Required by KEDA's Temporal scaler
//     (kedacore/keda#7672) for per-version backlog scaling against Worker Deployment
//     Versioning. serverWDName must be the fully-qualified Temporal-server name
//     (namespace/wdName, as returned by ComputeWorkerDeploymentName).
//
//   - scaleTargetRef: injected anywhere in the spec tree when {} (empty), via
//     injectScaleTargetRefRecursive. Unambiguous across all supported resource types.
//
//   - spec.targetRef: injected ONLY at this exact path when {} (empty),
//     with the same value as scaleTargetRef. Unlike scaleTargetRef, "targetRef" is a common key
//     in other CRDs, so it is not injected recursively.
func autoInjectFields(spec map[string]interface{}, deploymentName, serverWDName, buildID, temporalNamespace string, podSelectorLabels map[string]string, metricSelectorLabels map[string]string) {
	// spec.selector.matchLabels: {} opt-in sentinel.
	if sel, ok := spec["selector"].(map[string]interface{}); ok {
		if isEmptyMap(sel["matchLabels"]) {
			_ = unstructured.SetNestedStringMap(sel, podSelectorLabels, "matchLabels")
		}
	}

	// metrics[*].external.metric.selector.matchLabels: merge temporal labels whenever present.
	if len(metricSelectorLabels) > 0 {
		appendMetricsMatchLabelSelector(spec, metricSelectorLabels)
	}

	// triggers[*].metadata: inject KEDA Temporal scaler version identifiers when present.
	appendKEDATriggerMetadata(spec, serverWDName, buildID, temporalNamespace)

	// scaleTargetRef: inject anywhere in the spec tree.
	injectScaleTargetRefRecursive(spec, deploymentName)

	// spec.targetRef: {} opt-in sentinel, this exact path only.
	if isEmptyMap(spec["targetRef"]) {
		_ = unstructured.SetNestedMap(spec, buildScaleTargetRef(deploymentName), "targetRef")
	}
}

func stripMetricLabelPrefix(labels map[string]string, prefix string) map[string]string {
	stripped := make(map[string]string, len(labels))
	for key, value := range labels {
		stripped[strings.TrimPrefix(key, prefix)] = value
	}
	return stripped
}

// sanitizePrometheusMetricLabelValue matches Temporal Server's default Prometheus
// reporter (tally SanitizeOptions: alphanumeric plus '_', replacement '_').
// Each rune outside [A-Za-z0-9_] becomes '_'. Consecutive separators stay
// consecutive, so "--" becomes "__", the same way the server emits them.
func sanitizePrometheusMetricLabelValue(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			return r
		default:
			return '_'
		}
	}, s)
}

// appendMetricsMatchLabelSelector appends temporal metric labels to the matchLabels map
// of every metrics entry, preserving user labels. Two autoscaler shapes are supported,
// and both may coexist in the same metrics list:
//
//   - HPA (autoscaling/v2): metrics[*].external.metric.selector.matchLabels
//   - Watermark Pod Autoscaler (datadoghq.com/v1alpha1):
//     metrics[*].external.metricSelector.matchLabels
func appendMetricsMatchLabelSelector(spec map[string]interface{}, metricSelectorLabels map[string]string) {
	metrics, ok := spec["metrics"].([]interface{})
	if !ok {
		return
	}
	for _, m := range metrics {
		if entry, ok := m.(map[string]interface{}); ok {
			appendMetricEntryMatchLabels(entry, metricSelectorLabels)
		}
	}
}

// appendMetricEntryMatchLabels merges temporal metric labels into a single metrics entry
// wherever that entry opts in (matchLabels key present, including the {} sentinel), via
// either the HPA (external.metric.selector.matchLabels) or the Watermark Pod Autoscaler
// (external.metricSelector.matchLabels) path. User labels are preserved on both paths.
func appendMetricEntryMatchLabels(entry map[string]interface{}, metricSelectorLabels map[string]string) {
	ext, ok := entry["external"].(map[string]interface{})
	if !ok {
		return
	}
	// HPA shape: external.metric.selector.matchLabels.
	if metricSpec, ok := ext["metric"].(map[string]interface{}); ok {
		if sel, ok := metricSpec["selector"].(map[string]interface{}); ok {
			mergeSelectorMatchLabels(sel, metricSelectorLabels)
		}
	}
	// WPA shape: external.metricSelector.matchLabels.
	if sel, ok := ext["metricSelector"].(map[string]interface{}); ok {
		mergeSelectorMatchLabels(sel, metricSelectorLabels)
	}
}

// mergeSelectorMatchLabels merge-injects temporal labels into sel.matchLabels whenever
// the matchLabels key is present (including the {} opt-in sentinel), preserving user labels.
func mergeSelectorMatchLabels(sel map[string]interface{}, metricSelectorLabels map[string]string) {
	if _, exists := sel["matchLabels"]; !exists {
		return
	}
	existing, _, _ := unstructured.NestedStringMap(sel, "matchLabels")
	if existing == nil {
		existing = make(map[string]string)
	}
	for k, v := range metricSelectorLabels {
		existing[k] = v
	}
	_ = unstructured.SetNestedStringMap(sel, existing, "matchLabels")
}

// appendKEDATriggerMetadata walks spec.triggers[*] and, for any KEDA trigger
// of type "temporal", sets workerDeploymentName, workerDeploymentBuildId, and namespace
// in its metadata map. Injection is opt-in via the empty-string sentinel, mirroring
// the scaleTargetRef {} sentinel pattern: absent = no injection; present-and-empty
// = inject; present-and-non-empty is rejected by the WorkerResourceTemplate validating
// webhook (defense in depth — if a non-empty value reaches the runtime, it is left
// untouched rather than silently overwritten).
//
// serverWDName must be the fully-qualified Temporal-server Worker Deployment name
// (computeWorkerDeploymentName(k8sNamespace, wdName)) — that's what workers register
// with at Temporal Cloud and what KEDA's scaler needs to query backlog for a specific
// version. temporalNamespace is the Temporal Cloud namespace from the connection.
//
// Required by KEDA's Temporal scaler (kedacore/keda#7672) for per-version backlog
// scaling against Temporal's Worker Deployment Versioning model. Non-temporal
// triggers in the same ScaledObject are untouched.
func appendKEDATriggerMetadata(spec map[string]interface{}, serverWDName, buildID, temporalNamespace string) {
	triggers, ok := spec["triggers"].([]interface{})
	if !ok {
		return
	}
	for _, t := range triggers {
		trigger, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		triggerType, ok := trigger["type"].(string)
		if !ok || triggerType != "temporal" {
			continue
		}
		metadata, ok := trigger["metadata"].(map[string]interface{})
		if !ok {
			continue
		}
		if isEmptyString(metadata["workerDeploymentName"]) {
			metadata["workerDeploymentName"] = serverWDName
		}
		if isEmptyString(metadata["workerDeploymentBuildId"]) {
			metadata["workerDeploymentBuildId"] = buildID
		}
		if isEmptyString(metadata["namespace"]) {
			metadata["namespace"] = temporalNamespace
		}
	}
}

// isEmptyString returns true if v is a string with no characters. The trigger-metadata
// injection mirrors scaleTargetRef's isEmptyMap sentinel pattern but for string fields,
// since KEDA's trigger metadata is a map of strings.
func isEmptyString(v interface{}) bool {
	s, ok := v.(string)
	return ok && s == ""
}

// injectScaleTargetRefRecursive recursively traverses obj and injects scaleTargetRef
// wherever the key is present with an empty-object value (user opted in with {}).
// scaleTargetRef is unambiguous across all supported resource types, so recursive
// injection is safe here.
func injectScaleTargetRefRecursive(obj map[string]interface{}, deploymentName string) {
	for k, v := range obj {
		if k == "scaleTargetRef" {
			if isEmptyMap(v) {
				_ = unstructured.SetNestedMap(obj, buildScaleTargetRef(deploymentName), k)
			}
			continue
		}
		if nested, ok := v.(map[string]interface{}); ok {
			injectScaleTargetRefRecursive(nested, deploymentName)
		} else if arr, ok := v.([]interface{}); ok {
			for _, item := range arr {
				if nestedItem, ok := item.(map[string]interface{}); ok {
					injectScaleTargetRefRecursive(nestedItem, deploymentName)
				}
			}
		}
	}
}

// isEmptyMap returns true if v is a map[string]interface{} with no entries.
func isEmptyMap(v interface{}) bool {
	m, ok := v.(map[string]interface{})
	return ok && len(m) == 0
}

// targetRefReplicaAutoscalerKinds lists the API group and kind of resources that name their
// target in spec.targetRef, like a VerticalPodAutoscaler, but also drive the Deployment's
// replica count, so they count as a scale target. Datadog's DatadogPodAutoscaler scales both
// horizontally and vertically.
var targetRefReplicaAutoscalerKinds = map[schema.GroupKind]bool{
	{Group: "datadoghq.com", Kind: "DatadogPodAutoscaler"}: true,
}

// HasScaleTarget reports whether a WRT's raw template drives the versioned Deployment's replica
// count. The kind-agnostic signal is a scaleTargetRef, searched in the same spec subtree
// injectScaleTargetRefRecursive injects into. Kinds in targetRefReplicaAutoscalerKinds take their
// target in spec.targetRef instead, and count when it is present, the same opt-in as scaleTargetRef.
func HasScaleTarget(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var obj map[string]interface{}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}
	spec, ok := obj["spec"].(map[string]interface{})
	if !ok {
		return false
	}
	if hasScaleTargetRef(spec) {
		return true
	}
	if _, hasTargetRef := spec["targetRef"]; !hasTargetRef {
		return false
	}
	apiVersion, ok := obj["apiVersion"].(string)
	if !ok {
		return false
	}
	kind, ok := obj["kind"].(string)
	if !ok {
		return false
	}
	return targetRefReplicaAutoscalerKinds[schema.FromAPIVersionAndKind(apiVersion, kind).GroupKind()]
}

// ScalesFromZero reports whether a WRT's raw template is a scaler that brings
// a versioned Deployment up from 0 replicas by itself. If so, the controller
// does not attempt to scale it up from 0. This applies to the following scenarios.
//   - a KEDA ScaledObject with minReplicaCount set to 0 or unset.
//   - an HPA with minReplicas explicitly set to 0.
func ScalesFromZero(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var obj struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Spec       struct {
			MinReplicaCount *int32 `json:"minReplicaCount"`
			MinReplicas     *int32 `json:"minReplicas"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}
	var (
		kedaScaledObject        = schema.GroupKind{Group: "keda.sh", Kind: "ScaledObject"}
		horizontalPodAutoscaler = schema.GroupKind{Group: "autoscaling", Kind: "HorizontalPodAutoscaler"}
	)
	switch schema.FromAPIVersionAndKind(obj.APIVersion, obj.Kind).GroupKind() {
	case kedaScaledObject:
		return ptr.Deref(obj.Spec.MinReplicaCount, 0) == 0
	case horizontalPodAutoscaler:
		return ptr.Deref(obj.Spec.MinReplicas, 1) == 0
	}
	return false
}

// hasScaleTargetRef walks and reports whether a scaleTargetRef key
// exists anywhere in the tree
func hasScaleTargetRef(obj map[string]interface{}) bool {
	for k, v := range obj {
		if k == "scaleTargetRef" {
			return true
		}
		switch nested := v.(type) {
		case map[string]interface{}:
			if hasScaleTargetRef(nested) {
				return true
			}
		case []interface{}:
			for _, item := range nested {
				if nestedItem, ok := item.(map[string]interface{}); ok {
					if hasScaleTargetRef(nestedItem) {
						return true
					}
				}
			}
		}
	}
	return false
}

// buildScaleTargetRef constructs the scaleTargetRef map pointing at the versioned Deployment.
func buildScaleTargetRef(deploymentName string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": appsv1.SchemeGroupVersion.String(),
		"kind":       "Deployment",
		"name":       deploymentName,
	}
}

// ComputeRenderedObjectHash returns a stable, deterministic hash of a rendered Unstructured
// object. The hash is computed from the JSON representation of the object; encoding/json
// serialises map keys in sorted order, so the result is deterministic regardless of map
// iteration order. Returns an empty string (not an error) if marshalling fails — callers
// treat an empty hash as "always apply". When the returned hash is empty, the stored
// LastAppliedHash remains "" in status after a successful apply, so the "always apply"
// behaviour persists across reconcile cycles until marshalling succeeds.
func ComputeRenderedObjectHash(resource *unstructured.Unstructured) string {
	b, err := json.Marshal(resource.Object)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:RenderedHashLen/2]) // 8 bytes → 16 hex chars
}

// WorkerResourceTemplateVersionStatusForBuildID builds a status entry for the copy of one
// version's Deployment of group; "" or the default group leaves the entry without a group.
// generation is the WRT metadata.generation at the time of the apply; pass 0 on error
// to preserve the last-known-good generation. hash is the controller-internal rendered-object
// hash used for the SSA skip optimisation (pass "" on error).
func WorkerResourceTemplateVersionStatusForBuildID(buildID, group, resourceName string, generation int64, hash, applyError string) temporaliov1alpha1.WorkerResourceTemplateVersionStatus {
	if group == temporaliov1alpha1.DefaultWorkerGroupName {
		group = ""
	}
	return temporaliov1alpha1.WorkerResourceTemplateVersionStatus{
		BuildID:               buildID,
		WorkerGroup:           group,
		ResourceName:          resourceName,
		LastAppliedGeneration: generation,
		ApplyError:            applyError,
		LastAppliedHash:       hash,
		LastTransitionTime:    metav1.Now(),
	}
}
