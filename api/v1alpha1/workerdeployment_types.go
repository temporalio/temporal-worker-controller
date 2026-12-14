// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package v1alpha1

import (
	"slices"
	"sort"
	"time"

	"github.com/temporalio/temporal-worker-controller/internal/defaults"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

type WorkerOptions struct {
	// ConnectionRef selects the connection resource for this worker. By default
	// it names a Connection in the same namespace; set connectionRef.kind to
	// "ClusterConnection" to reference a cluster-scoped ClusterConnection.
	ConnectionRef ConnectionReference `json:"connectionRef"`
	// The Temporal namespace for the worker to connect to.
	// +kubebuilder:validation:MinLength=1
	TemporalNamespace string `json:"temporalNamespace"`
	// UnsafeCustomBuildID optionally overrides the auto-generated build ID for this worker deployment.
	// When set, the controller uses this value instead of computing a build ID from the
	// pod template hash. This enables rolling updates for non-workflow code changes
	// (bug fixes, config changes) while preserving the same build ID.
	//
	// WARNING: Using a custom build ID requires careful management. If workflow code changes
	// but UnsafeCustomBuildID stays the same, pinned workflows may execute on workers running incompatible
	// code. Only use this when you have a reliable way to detect changes in your workflow
	// definitions (e.g., hashing workflow source files in CI/CD).
	//
	// When the UnsafeCustomBuildID is stable but pod template spec changes, the controller triggers
	// a rolling update instead of creating a new deployment version. The controller uses
	// a hash of the user-provided pod template spec to detect ANY changes, including
	// container images, env vars, commands, volumes, resources, and all other fields.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	UnsafeCustomBuildID string `json:"unsafeCustomBuildID,omitempty"`
}

// WorkerDeploymentSpec defines the desired state of WorkerDeployment
// +kubebuilder:validation:XValidation:rule="has(self.deployment) || has(self.template) || has(self.workerGroups)",message="one of deployment, template or workerGroups must be set"
// +kubebuilder:validation:XValidation:rule="!(has(self.deployment) && has(self.template))",message="exactly one of deployment or template must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.workerGroups) || !(has(self.deployment) || has(self.template))",message="workerGroups cannot be combined with deployment or template"
// +kubebuilder:validation:XValidation:rule="!has(self.workerGroups) || !(has(self.drainingDeployment) || has(self.deploymentLabels))",message="with workerGroups, set drainingDeployment and deploymentLabels on each worker group"
// +kubebuilder:validation:XValidation:rule="has(self.workerGroups) == has(oldSelf.workerGroups) || !has(self.workerOptions.unsafeCustomBuildID) || !has(oldSelf.workerOptions.unsafeCustomBuildID) || self.workerOptions.unsafeCustomBuildID != oldSelf.workerOptions.unsafeCustomBuildID",message="adding or removing workerGroups requires a new workerOptions.unsafeCustomBuildID"
type WorkerDeploymentSpec struct {

	// Number of desired pods. When set, the controller manages replicas for all active
	// worker versions. When omitted (nil), the controller creates versioned Deployments
	// with nil replicas and never calls UpdateScale on active versions — following the
	// Kubernetes-recommended pattern for HPA and other external autoscalers
	// (https://kubernetes.io/docs/tasks/run-application/horizontal-pod-autoscale/#migrating-deployments-and-statefulsets-to-horizontal-autoscaling).
	// The controller still scales drained versions (and inactive versions that are not
	// the rollout target) to zero regardless.
	// This field makes WorkerDeploymentSpec implement the scale subresource, which is compatible with auto-scalers.
	// +optional
	// Deprecated: Use deployment.replicas instead
	Replicas *int32 `json:"replicas,omitempty" protobuf:"varint,1,opt,name=replicas"`

	// Template describes the pods that will be created.
	// The only allowed template.spec.restartPolicy value is "Always".
	// Deprecated: Use deployment.template instead
	// +optional
	Template *corev1.PodTemplateSpec `json:"template,omitempty"`

	// Minimum number of seconds for which a newly created pod should be ready
	// without any of its container crashing, for it to be considered available.
	// Defaults to 0 (pod will be considered available as soon as it is ready)
	// +optional
	// +kubebuilder:default=0
	// Deprecated: Use deployment.minReadySeconds instead
	MinReadySeconds int32 `json:"minReadySeconds,omitempty"`

	// The maximum time in seconds for a deployment to make progress before it
	// is considered to be failed. The deployment controller will continue to
	// process failed deployments and a condition with a ProgressDeadlineExceeded
	// reason will be surfaced in the deployment status. Note that progress will
	// not be estimated during the time a deployment is paused. Defaults to 600s.
	// +kubebuilder:default=600
	// Deprecated: Use deployment.progressDeadlineSeconds instead
	ProgressDeadlineSeconds *int32 `json:"progressDeadlineSeconds,omitempty" protobuf:"varint,9,opt,name=progressDeadlineSeconds"`

	// Deployment contains the desired configuration for the Kubernetes
	// Deployment that is created by Temporal Worker Controller for each
	// WorkerDeploymentVersion (BuildID) in the Temporal WorkerDeployment
	// described by this WorkerDeploymentSpec.
	//
	// When this field is not nil, the Replicas, MinReadySeconds, and
	// ProgressDeadlineSeconds fields are ignored and those same-named fields
	// on the Deployment field's struct are used instead.
	//
	// Selector is optional in the WorkerDeployment CRD because the controller
	// computes it for each versioned Deployment. controller-gen cannot override
	// the required marker on the imported appsv1.DeploymentSpec field, so
	// `make manifests` removes selector from this field's required schema list.
	// +optional
	Deployment *appsv1.DeploymentSpec `json:"deployment,omitempty"`

	// WorkerGroups runs several named worker groups in one Worker Deployment Version, in
	// place of Deployment. Each group gets its own Kubernetes Deployment in every
	// version, with the same deployment name and build ID, so groups roll out
	// together while each one scales on its own.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	WorkerGroups []WorkerGroup `json:"workerGroups,omitempty"`

	// DrainingDeployment overrides settings on the Kubernetes Deployments of
	// draining versions. Unset fields keep the behavior that applies without
	// this field.
	// +optional
	DrainingDeployment *DrainingDeploymentSpec `json:"drainingDeployment,omitempty"`

	// DeploymentLabels are added to the metadata of each versioned Kubernetes
	// Deployment that the controller creates. Pod labels belong in the pod
	// template instead. Use this for tools that act on the Deployment object
	// itself, such as admission webhooks that opt workloads in or out by label.
	// Changes are applied in place to the Deployments of existing versions,
	// without restarting their pods.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!('temporal.io/build-id' in self) && !('temporal.io/deployment-name' in self)",message="temporal.io/build-id and temporal.io/deployment-name are managed by the controller"
	DeploymentLabels map[string]string `json:"deploymentLabels,omitempty"`

	// How to rollout new workflow executions to the target version.
	RolloutStrategy RolloutStrategy `json:"rollout"`

	// How to manage sunsetting drained versions.
	SunsetStrategy SunsetStrategy `json:"sunset"`

	// How to handle a return to a previously current version.
	// +optional
	Rollback *RollbackConfig `json:"rollback,omitempty"`

	// WorkerOptions configures the worker's connection to Temporal.
	WorkerOptions WorkerOptions `json:"workerOptions"`
}

// WorkerGroup is a named group of workers with its own Kubernetes Deployment in
// every version of a WorkerDeployment.
type WorkerGroup struct {
	// Name identifies the group. "default" is reserved for WorkerDeployments without groups.
	// It is at most 24 characters so that the group's Deployment name, which is cut to 47
	// characters, keeps room for the WorkerDeployment name and Build ID.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=24
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self != 'default'",message="group name default is reserved"
	Name string `json:"name"`

	// Deployment configures this group's Kubernetes Deployment in each version.
	// Selector is computed by the controller.
	Deployment appsv1.DeploymentSpec `json:"deployment"`

	// DrainingDeployment overrides settings on this group's Kubernetes Deployments
	// of draining versions, like spec.drainingDeployment does without groups.
	// +optional
	DrainingDeployment *DrainingDeploymentSpec `json:"drainingDeployment,omitempty"`

	// DeploymentLabels are added to the metadata of this group's versioned
	// Kubernetes Deployments, like spec.deploymentLabels does without groups.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!('temporal.io/build-id' in self) && !('temporal.io/deployment-name' in self) && !('temporal.io/worker-group' in self)",message="temporal.io/build-id, temporal.io/deployment-name and temporal.io/worker-group are managed by the controller"
	DeploymentLabels map[string]string `json:"deploymentLabels,omitempty"`
}

// DefaultWorkerGroupName names the single group of a WorkerDeployment without groups, described
// by spec.deployment (or the deprecated spec.template fields).
const DefaultWorkerGroupName = "default"

// HasWorkerGroups reports whether the spec declares worker groups.
func (s WorkerDeploymentSpec) HasWorkerGroups() bool {
	return len(s.WorkerGroups) > 0
}

// HasWorkerGroup reports whether the spec has a group with the given name.
func (s WorkerDeploymentSpec) HasWorkerGroup(name string) bool {
	if !s.HasWorkerGroups() {
		return name == DefaultWorkerGroupName
	}
	return slices.ContainsFunc(s.WorkerGroups, func(p WorkerGroup) bool { return p.Name == name })
}

// WorkerGroupNames returns the group names, sorted, or the default group alone when the spec
// has no groups.
func (s WorkerDeploymentSpec) WorkerGroupNames() []string {
	if !s.HasWorkerGroups() {
		return []string{DefaultWorkerGroupName}
	}
	names := make([]string, 0, len(s.WorkerGroups))
	for _, p := range s.WorkerGroups {
		names = append(names, p.Name)
	}
	sort.Strings(names)
	return names
}

// WorkerGroupDeploymentSpec returns the DeploymentSpec of the named group, with the
// default rolling update strategy applied, and whether the group exists.
func (s WorkerDeploymentSpec) WorkerGroupDeploymentSpec(name string) (appsv1.DeploymentSpec, bool) {
	if !s.HasWorkerGroups() {
		return s.DeploymentSpec(), name == DefaultWorkerGroupName
	}
	for _, p := range s.WorkerGroups {
		if p.Name == name {
			depSpec := *p.Deployment.DeepCopy()
			if depSpec.Strategy.Type == "" {
				depSpec.Strategy = DefaultDeploymentStrategy()
			}
			return depSpec, true
		}
	}
	return appsv1.DeploymentSpec{}, false
}

// DeploymentSpec returns the appsv1.DeploymentSpec struct constructed by
// examining the WorkerDeploymentSpec. If WorkerDeploymentSpec.deployment is
// non-nil, we return that. Otherwise, we construct an appsv1.DeploymentSpec
// with the older, deprecated Replicas, Template, MinReadySeconds and
// ProgressDeadlineSeconds fields.
func (s WorkerDeploymentSpec) DeploymentSpec() appsv1.DeploymentSpec {
	depSpec := appsv1.DeploymentSpec{}
	if s.Deployment != nil {
		ds := s.Deployment.DeepCopy()
		depSpec = *ds
	} else {
		if s.Template != nil {
			depSpec.Template = *s.Template
		}
		depSpec.Replicas = s.Replicas
		depSpec.MinReadySeconds = s.MinReadySeconds
		depSpec.ProgressDeadlineSeconds = s.ProgressDeadlineSeconds
	}
	if depSpec.Strategy.Type == "" {
		depSpec.Strategy = DefaultDeploymentStrategy()
	}
	return depSpec
}

// workerGroup returns the named group of a spec with groups, or nil.
func (s WorkerDeploymentSpec) workerGroup(name string) *WorkerGroup {
	for i := range s.WorkerGroups {
		if s.WorkerGroups[i].Name == name {
			return &s.WorkerGroups[i]
		}
	}
	return nil
}

// WorkerGroupDrainingDeploymentSpec returns the draining overrides of the named group: its own
// in a spec with groups, or spec.drainingDeployment for the default group of a spec without.
func (s WorkerDeploymentSpec) WorkerGroupDrainingDeploymentSpec(name string) *DrainingDeploymentSpec {
	if !s.HasWorkerGroups() {
		if name != DefaultWorkerGroupName {
			return nil
		}
		return s.DrainingDeployment
	}
	if g := s.workerGroup(name); g != nil {
		return g.DrainingDeployment
	}
	return nil
}

// WorkerGroupDeploymentLabels returns the Deployment labels of the named group: its own in a
// spec with groups, or spec.deploymentLabels for the default group of a spec without.
func (s WorkerDeploymentSpec) WorkerGroupDeploymentLabels(name string) map[string]string {
	if !s.HasWorkerGroups() {
		if name != DefaultWorkerGroupName {
			return nil
		}
		return s.DeploymentLabels
	}
	if g := s.workerGroup(name); g != nil {
		return g.DeploymentLabels
	}
	return nil
}

// WorkerGroupDrainingReplicas returns the replica count the controller keeps the named group's
// draining Deployments at. ok is false when the group's drainingDeployment.replicas is unset or
// when the controller does not manage the group's replicas because an autoscaler owns them.
func (s WorkerDeploymentSpec) WorkerGroupDrainingReplicas(name string) (replicas int32, ok bool) {
	draining := s.WorkerGroupDrainingDeploymentSpec(name)
	if draining == nil || draining.Replicas == nil {
		return 0, false
	}
	if depSpec, inSpec := s.WorkerGroupDeploymentSpec(name); !inSpec || depSpec.Replicas == nil {
		return 0, false
	}
	return *draining.Replicas, true
}

// DrainingDeploymentSpec overrides settings on the Kubernetes Deployments of
// draining versions.
type DrainingDeploymentSpec struct {
	// Replicas is the number of pods for each draining version's Deployment.
	// A draining version only serves its pinned executions, so it often needs
	// fewer pods than the current version.
	//
	// Applies only when the controller manages replicas (deployment.replicas
	// is set). When unset, the controller leaves draining versions at their
	// current count.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Replicas *int32 `json:"replicas,omitempty"`
}

// DefaultDeploymentStrategy returns the default appsv1.DeploymentStrategy
// using RollingUpdate deployment strategy type and the default values for
// MaxUnavailable and MaxSurge.
func DefaultDeploymentStrategy() appsv1.DeploymentStrategy {
	defaultMaxUnavailable := intstr.FromString(defaults.DeploymentMaxUnavailable)
	defaultMaxSurge := intstr.FromString(defaults.DeploymentMaxSurge)
	return appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{
			MaxUnavailable: &defaultMaxUnavailable,
			MaxSurge:       &defaultMaxSurge,
		},
	}

}

// Condition reason constants for WorkerDeployment.
//
// These strings appear in status.conditions[].reason and are part of the CRD's
// status API. Operators, monitoring rules, and scripts may depend on them.
// They should be treated as stable within an API version and renamed only with
// a corresponding version bump.
const (
	// ReasonRolloutComplete is set on ConditionReady=True and ConditionProgressing=False
	// when the target version has been successfully registered as the current version.
	ReasonRolloutComplete = "RolloutComplete"

	// ReasonReconcileSucceeded is set on ConditionStalled=False after any reconcile
	// that completed without a blocking error, whatever stage the rollout is at.
	// It is what allows a WorkerDeployment that recovers from a blocking error to
	// stop reporting Failed to kstatus consumers.
	ReasonReconcileSucceeded = "ReconcileSucceeded"

	// ReasonWaitingForPollers is set on ConditionProgressing=True when workers are
	// not yet (or are no longer) actively polling Temporal. This covers both:
	// (1) the target version's Kubernetes Deployment has been created but the
	// version is not yet registered with Temporal, and (2) the target version has
	// become current but one or more of its task queues have no active poller.
	ReasonWaitingForPollers = "WaitingForPollers"

	// ReasonWaitingForPromotion is set on ConditionProgressing=True when the target
	// version is registered with Temporal (Inactive) but has not yet been promoted
	// to current or ramping.
	ReasonWaitingForPromotion = "WaitingForPromotion"

	// ReasonRamping is set on ConditionProgressing=True when the target version is
	// the ramping version and is receiving a configured percentage of new workflows.
	ReasonRamping = "Ramping"

	// ReasonConnectionNotFound is set on ConditionProgressing=False when the
	// referenced Connection resource cannot be found.
	ReasonConnectionNotFound = "ConnectionNotFound"

	// ReasonClusterConnectionUnsupported is set on ConditionProgressing=False when a
	// WorkerDeployment references a ClusterConnection but the controller is namespace-scoped.
	// ClusterConnection is cluster-scoped, so such a controller can never read it.
	ReasonClusterConnectionUnsupported = "ClusterConnectionUnsupported"

	// ReasonAuthSecretInvalid is set on ConditionProgressing=False when the Connection
	// credentials are misconfigured. This covers:
	// (1) the secret reference has an empty name, (2) the named Kubernetes Secret
	// cannot be fetched or has an unexpected type, (3) the mTLS certificate in
	// the secret is expired or about to expire, and (4) a serviceAccountToken
	// audience is missing or the controller's token file is missing or empty.
	ReasonAuthSecretInvalid = "AuthSecretInvalid"

	// ReasonTemporalClientCreationFailed is set on ConditionProgressing=False when the
	// Temporal SDK client cannot connect to the server (dial failure or failed health
	// check). The credentials were valid; the server itself is unreachable.
	ReasonTemporalClientCreationFailed = "TemporalClientCreationFailed"

	// ReasonTemporalStateFetchFailed is set on ConditionProgressing=False when the
	// controller cannot query the current worker deployment state from Temporal.
	ReasonTemporalStateFetchFailed = "TemporalStateFetchFailed"

	// ReasonInvalidSpec is set on ConditionReady=False and ConditionProgressing=False
	// when the spec fails validation that the CRD schema cannot enforce (e.g. rampPercentage
	// ordering, gate input/inputFrom exclusivity). Reconciliation resumes automatically
	// when the user corrects the spec and applies it.
	ReasonInvalidSpec = "InvalidSpec"

	// Deprecated: Use ReasonRolloutComplete on ConditionReady instead.
	ReasonConnectionHealthy = "ConnectionHealthy"

	// ReasonActivePollers is set on ConditionProgressing=False when the target
	// version has become current and all known task queues have at least one
	// active poller. This mirrors ReasonWaitingForPollers on
	// ConditionProgressing=True: it reports only that workers are actively
	// polling the server, not that the pollers themselves are otherwise healthy.
	// Also used as the reason on the Normal Event emitted when a version
	// transitions from having no active pollers (or unknown status) back to
	// actively polling every known task queue.
	ReasonActivePollers = "ActivePollers"

	// ReasonPollerStatusUnknown is set on ConditionProgressing=False when poller
	// status could not be determined for the current version (e.g. a transient
	// DescribeTaskQueue error). This must NOT be treated as "no pollers" -- it
	// means "don't know", not "broken".
	ReasonPollerStatusUnknown = "PollerStatusUnknown"
)

// VersionStatus indicates the status of a version.
// +enum
type VersionStatus string

const (
	// VersionStatusNotRegistered indicates that the version is not registered
	// with Temporal for any worker deployment. It may be not yet created, or
	// may have been deleted.
	VersionStatusNotRegistered VersionStatus = "NotRegistered"

	// VersionStatusCreated indicates that the version has been created explicitly.
	// When the first poll requests for this version come in, the version status
	// will change to Inactive.
	VersionStatusCreated VersionStatus = "Created"

	// VersionStatusInactive indicates that the version is registered in a Temporal
	// worker deployment, but has not been set to current or ramping.
	// A version is registered in a worker deployment after a poller with appropriate
	// DeploymentOptions starts polling.
	VersionStatusInactive VersionStatus = "Inactive"

	// VersionStatusRamping indicates that the version is the ramping version of its
	// worker deployment. It is accepting some percentage of new workflow executions.
	VersionStatusRamping VersionStatus = "Ramping"

	// VersionStatusCurrent indicates that the version is the current version of its
	// worker deployment. It is accepting all new workflow executions except for the
	// percent that are sent to the ramping version, if one exists.
	VersionStatusCurrent VersionStatus = "Current"

	// VersionStatusDraining indicates that the version has stopped accepting new workflows
	// (is no longer ramping or current) and DOES have open workflows pinned to it.
	VersionStatusDraining VersionStatus = "Draining"

	// VersionStatusDrained indicates that the version has stopped accepting new workflows
	// (is no longer ramping or current) and does NOT have open workflows pinned to it.
	// This version MAY still receive query tasks associated with closed workflows.
	VersionStatusDrained VersionStatus = "Drained"
)

// WorkerDeploymentStatus defines the observed state of WorkerDeployment
// A reconciled status (observedGeneration > 0) must set targetVersion.
// +kubebuilder:validation:XValidation:rule="!has(self.observedGeneration) || self.observedGeneration == 0 || has(self.targetVersion)",message="targetVersion must be set once observedGeneration is not 0"
type WorkerDeploymentStatus struct {
	// Remember, status should be able to be reconstituted from the state of the world,
	// so it's generally not a good idea to read from the status of the root object.
	// Instead, you should reconstruct it every run.

	// TargetVersion is the desired next version. If TargetVersion.Deployment is nil,
	// then the controller should create it. If not nil, the controller should
	// wait for it to become healthy and then move it to the CurrentVersion.
	// Optional: written by the controller, so it is absent until the first
	// reconcile.
	// +optional
	TargetVersion TargetWorkerDeploymentVersion `json:"targetVersion,omitempty"`

	// CurrentVersion is the version that is currently registered with
	// Temporal as the current version of its worker deployment. This will be nil
	// during initial bootstrap until a version is registered and set as current.
	CurrentVersion *CurrentWorkerDeploymentVersion `json:"currentVersion,omitempty"`

	// DeprecatedVersions are deployment versions that are no longer the default. Any
	// deployment versions that are unreachable should be deleted by the controller.
	DeprecatedVersions []*DeprecatedWorkerDeploymentVersion `json:"deprecatedVersions,omitempty"`

	// VersionConflictToken prevents concurrent modifications to the deployment status.
	// It ensures reconciliation operations don't inadvertently override changes made
	// by external systems while processing is underway.
	VersionConflictToken []byte `json:"versionConflictToken,omitempty"`

	// LastModifierIdentity is the identity of the client that most recently modified the worker deployment.
	// +optional
	LastModifierIdentity string `json:"lastModifierIdentity,omitempty"`

	// ManagerIdentity is the identity that has exclusive rights to modify this Worker Deployment's routing config.
	// When set, clients whose identity does not match will be blocked from making routing changes.
	// Empty by default. Use `temporal worker deployment manager-identity set/unset` to change.
	// +optional
	ManagerIdentity string `json:"managerIdentity,omitempty"`

	// VersionCount is the total number of versions currently known by the worker deployment.
	// This includes current, target, ramping, and deprecated versions.
	// +optional
	// +kubebuilder:validation:Minimum=0
	VersionCount int32 `json:"versionCount,omitempty"`

	// Conditions represent the latest available observations of the WorkerDeployment's current state.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedConnectionRef records the connectionRef the controller last
	// finalized, so the reconciler can detect when connectionRef changes
	// (name or kind) and release the finalizer from the previously-referenced
	// connection.
	ObservedConnectionRef *ConnectionReference `json:"observedConnectionRef,omitempty"`

	// ObservedGeneration is the .metadata.generation the controller last
	// reconciled. Compare against .metadata.generation to tell whether the
	// controller has caught up with the latest spec change.
	// Defaults to 0 at admission so generic kstatus waiters read a fresh
	// WorkerDeployment as in progress.
	// +optional
	// +kubebuilder:default=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// WorkflowExecutionStatus describes the current state of a workflow.
// +enum
type WorkflowExecutionStatus string

const (
	// WorkflowExecutionStatusRunning indicates that the workflow is currently running.
	WorkflowExecutionStatusRunning WorkflowExecutionStatus = "Running"
	// WorkflowExecutionStatusCompleted indicates that the workflow has completed successfully.
	WorkflowExecutionStatusCompleted WorkflowExecutionStatus = "Completed"
	// WorkflowExecutionStatusFailed indicates that the workflow has failed.
	WorkflowExecutionStatusFailed WorkflowExecutionStatus = "Failed"
	// WorkflowExecutionStatusCanceled indicates that the workflow has been canceled.
	WorkflowExecutionStatusCanceled WorkflowExecutionStatus = "Canceled"
	// WorkflowExecutionStatusTerminated indicates that the workflow has been terminated.
	WorkflowExecutionStatusTerminated WorkflowExecutionStatus = "Terminated"
	// WorkflowExecutionStatusTimedOut indicates that the workflow has timed out.
	WorkflowExecutionStatusTimedOut WorkflowExecutionStatus = "TimedOut"
)

type WorkflowExecution struct {
	WorkflowID string                  `json:"workflowID"`
	RunID      string                  `json:"runID"`
	Status     WorkflowExecutionStatus `json:"status"`
	TaskQueue  string                  `json:"taskQueue"`
}

type TaskQueue struct {
	// Name is the name of the task queue.
	Name string `json:"name"`
}

// BaseWorkerDeploymentVersion contains fields common to all worker deployment version types
type BaseWorkerDeploymentVersion struct {
	// BuildID is the unique identifier for this version of the worker deployment.
	BuildID string `json:"buildID"`

	// Status indicates whether workers in this version may
	// be eligible to receive tasks from the Temporal server.
	Status VersionStatus `json:"status"`

	// HealthySince is when the version's Deployment became available. In a version
	// with worker groups, it is when the last group's Deployment became available.
	// +optional
	HealthySince *metav1.Time `json:"healthySince,omitempty"`

	// A pointer to the version's managed k8s deployment. Unset in a version with
	// worker groups, which lists each group's Deployment in workerGroups instead.
	// +optional
	Deployment *corev1.ObjectReference `json:"deployment,omitempty"`

	// TaskQueues is a list of task queues that are associated with this version.
	TaskQueues []TaskQueue `json:"taskQueues,omitempty"`

	// WorkerGroups lists each worker group's Deployment in a version that uses groups.
	// +optional
	// +listType=map
	// +listMapKey=name
	WorkerGroups []WorkerGroupStatus `json:"workerGroups,omitempty"`

	// ManagedBy is the identity of the client that is managing the rollout of this version.
	// +optional
	ManagedBy string `json:"managedBy,omitempty"`
}

// WorkerGroupStatus describes one worker group's Deployment in a version.
type WorkerGroupStatus struct {
	// Name of the group.
	Name string `json:"name"`

	// A pointer to the group's managed k8s deployment.
	// +optional
	Deployment *corev1.ObjectReference `json:"deployment,omitempty"`

	// HealthySince is when the group's deployment became available.
	// +optional
	HealthySince *metav1.Time `json:"healthySince,omitempty"`
}

// CurrentWorkerDeploymentVersion represents a worker deployment version that is currently
// the default version for new workflow executions.
type CurrentWorkerDeploymentVersion struct {
	BaseWorkerDeploymentVersion `json:",inline"`
	// No additional fields - current versions are already validated and promoted
}

// TargetWorkerDeploymentVersion represents a worker deployment version that is the desired
// next version. It may be in various states during its lifecycle.
type TargetWorkerDeploymentVersion struct {
	BaseWorkerDeploymentVersion `json:",inline"`

	// A TestWorkflow is used to validate the deployment version before making it the default.
	// +optional
	TestWorkflows []WorkflowExecution `json:"testWorkflows,omitempty"`

	// RampPercentage is the percentage of new workflow executions that are
	// configured to start on this version. For example, 1.5 means 1.5%.
	// Only set when Status is VersionStatusRamping.
	//
	// Acceptable range is [0.0,100.0] (0% to 100%).
	// +kubebuilder:validation:Minimum=0.0
	// +kubebuilder:validation:Maximum=100.0
	RampPercentage *float32 `json:"rampPercentage,omitempty"`

	// RampingSince is time when the version first started ramping.
	// Only set when Status is VersionStatusRamping.
	// +optional
	RampingSince *metav1.Time `json:"rampingSince,omitempty"`

	// RampLastModifiedAt is the time when the ramp percentage was last changed for the target version.
	// +optional
	RampLastModifiedAt *metav1.Time `json:"rampLastModifiedAt,omitempty"`
}

// DeprecatedWorkerDeploymentVersion represents a worker deployment version that is no longer
// the default and is being phased out.
type DeprecatedWorkerDeploymentVersion struct {
	BaseWorkerDeploymentVersion `json:",inline"`

	// DrainedSince is the time at which the version became drained.
	// Only set when Status is VersionStatusDrained.
	// +optional
	DrainedSince *metav1.Time `json:"drainedSince,omitempty"`

	// A Version is considered eligible for deletion if it is drained and has no
	// controller-managed workers with active replicas polling on its task queues.
	// The server automatically deletes eligible versions when it needs to make room for new ones.
	// If this version has pollers that are not managed by the controller, the server
	// will not be able to delete the version. `EligibleForDeletion=true` does not consider
	// that scenario, because it is rare and it is too expensive to cover (requires describing
	// every drained version without controller-managed pollers and all task queues in
	// that version).
	// +optional
	EligibleForDeletion bool `json:"eligibleForDeletion,omitempty"`
}

// DefaultVersionUpdateStrategy describes how to cut over new workflow executions
// to the target worker deployment version.
// +kubebuilder:validation:Enum=Manual;AllAtOnce;Progressive
type DefaultVersionUpdateStrategy string

const (
	// UpdateManual scales worker resources up or down, but does not update the current or ramping worker deployment version.
	UpdateManual DefaultVersionUpdateStrategy = "Manual"

	// UpdateAllAtOnce starts 100% of new workflow executions on the new worker deployment version as soon as it's healthy.
	UpdateAllAtOnce DefaultVersionUpdateStrategy = "AllAtOnce"

	// UpdateProgressive ramps up the percentage of new workflow executions targeting the new worker deployment version over time.
	//
	// Note: If the Current Version of a Worker Deployment is nil and the controller cannot confirm that all Task Queues
	// in the Target Version have at least one unversioned poller, the controller will immediately set the new worker
	// deployment version to be Current and ignore the Progressive rollout steps.
	// Sending a percentage of traffic to a "nil" version means that traffic will be sent to unversioned workers. If
	// there are no unversioned workers, those tasks will get stuck. This behavior ensures that all traffic on the task
	// queues in this worker deployment can be handled by an active poller.
	UpdateProgressive DefaultVersionUpdateStrategy = "Progressive"
)

// PayloadMetadataEncodingType is the payload encoding the controller sets in the
// "encoding" metadata key when starting a gate workflow. These values mirror the MetadataEncoding* constants in
// go.temporal.io/sdk/converter/metadata.go.
// The SDK's "binary/null" is deliberately omitted: it declares an empty payload, so it
// would either be inert (no gate input to begin with) or discard an input the user went
// to the trouble of configuring. Omit the input instead.
// +enum
// +kubebuilder:validation:Enum=binary/plain;json/plain;json/protobuf;binary/protobuf
type PayloadMetadataEncodingType string

const (
	// PayloadMetadataEncodingTypeBinary is "binary/plain", for raw bytes passed
	// through unmodified. Requires a byte-valued input source: a ConfigMap
	// binaryData key or a Secret.
	PayloadMetadataEncodingTypeBinary PayloadMetadataEncodingType = "binary/plain"

	// PayloadMetadataEncodingTypeJSON is "json/plain", for a plain JSON message.
	// This is the encoding the controller produces when Encoding is unset.
	PayloadMetadataEncodingTypeJSON PayloadMetadataEncodingType = "json/plain"

	// PayloadMetadataEncodingTypeProtoJSON is "json/protobuf", for a protobuf
	// message serialized as JSON.
	PayloadMetadataEncodingTypeProtoJSON PayloadMetadataEncodingType = "json/protobuf"

	// PayloadMetadataEncodingTypeProto is "binary/protobuf", for a protobuf message
	// in binary wire format. Requires a byte-valued input source: inline Input is
	// JSON and cannot carry wire-format bytes.
	PayloadMetadataEncodingTypeProto PayloadMetadataEncodingType = "binary/protobuf"
)

type GateWorkflowConfig struct {
	WorkflowType string `json:"workflowType"`
	// Input is an arbitrary JSON object passed as the first parameter to the gate workflow.
	// For inputs with secrets use SecretKeyRef in InputFrom to omit from logs.
	// +optional
	Input *apiextensionsv1.JSON `json:"input,omitempty"`
	// InputFrom references a key in a ConfigMap or Secret whose contents are passed
	// as the first parameter to the gate workflow. The referenced value should be a JSON document.
	// For inputs with secrets use SecretKeyRef to omit from logs.
	// +optional
	InputFrom *GateInputSource `json:"inputFrom,omitempty"`
	// Encoding is the encoding type of the gate input. If unset, then the controller will use json/plain encoding.
	// The binary encoding types require a byte-valued input source instead of inline input.
	// +optional
	Encoding PayloadMetadataEncodingType `json:"encoding,omitempty"`
	// MessageType is the fully-qualified protobuf message name of the gate input, for example
	// "my.package.DeployRequest". Workers resolve the message type from the gate workflow's own
	// signature, so this is recorded for tools that only see the payload, such as the Temporal UI.
	// Required when Encoding is binary/protobuf, optional for json/protobuf, rejected otherwise.
	// +optional
	MessageType string `json:"messageType,omitempty"`
}

// GateInputSource references a value from a ConfigMap or a Secret
type GateInputSource struct {
	// Select a key of a ConfigMap in the same namespace
	// +optional
	ConfigMapKeyRef *corev1.ConfigMapKeySelector `json:"configMapKeyRef,omitempty"`
	// Select a key of a Secret in the same namespace
	// +optional
	SecretKeyRef *corev1.SecretKeySelector `json:"secretKeyRef,omitempty"`
}

// RolloutStrategy defines the strategy Temporal Worker Controller uses to
// promote the Temporal WorkerDeployment's target version (build ID).
//
// This struct does *not* influence the shape of the Kubernetes Deployment that
// is created by Temporal Worker Controller for an individual
// WorkerDeploymentVersion (build ID). Use WorkerDeploymentSpec.deployment to
// control the shape of the Kubernetes Deployment associated with a
// WorkerDeploymentVersion.
//
// +kubebuilder:validation:XValidation:rule="self.strategy != 'Progressive' || (has(self.steps) && size(self.steps) > 0)",message="steps are required for Progressive rollout"
// +kubebuilder:validation:XValidation:rule="!has(self.gate) || !has(self.gate.inputFrom) || (has(self.gate.inputFrom.configMapKeyRef) != has(self.gate.inputFrom.secretKeyRef))",message="exactly one of configMapKeyRef or secretKeyRef must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.gate) || !has(self.gate.encoding) || self.gate.encoding != 'binary/protobuf' || has(self.gate.messageType)",message="gate.messageType is required when gate.encoding is binary/protobuf"
// +kubebuilder:validation:XValidation:rule="!has(self.gate) || !has(self.gate.messageType) || (has(self.gate.encoding) && (self.gate.encoding == 'json/protobuf' || self.gate.encoding == 'binary/protobuf'))",message="gate.messageType may only be set when gate.encoding is json/protobuf or binary/protobuf"
type RolloutStrategy struct {
	// Specifies how to treat concurrent executions of a Job.
	// Valid values are:
	// - "Manual"
	// - "AllAtOnce"
	// - "Progressive"
	Strategy DefaultVersionUpdateStrategy `json:"strategy"`

	// Gate specifies a workflow type that must run once to completion on the new worker deployment version before
	// any traffic is directed to the new version.
	Gate *GateWorkflowConfig `json:"gate,omitempty"`

	// Steps to execute progressive rollouts. Only required when strategy is "Progressive".
	// +optional
	// +kubebuilder:validation:MaxItems=20
	Steps []RolloutStep `json:"steps,omitempty" protobuf:"bytes,3,rep,name=steps"`
}

// RollbackConfig describes desired configuration for rollback operations on the
// WorkerDeployment. Rollback operations occur when the controller detects a new
// target version that *previously* was the WorkerDeployment's current version.
type RollbackConfig struct {
	// DetectionWindowDuration is how recently a previously-current version must have stopped
	// being current for a return to it to be treated as a rollback. A rollback routes all traffic
	// to that version at once, without following the rollout steps or waiting for the gate.
	// Set to 0s to disable rollback detection.
	// Defaults to the controller-wide default rollback detection window, which is 1 hour unless the
	// controller is configured otherwise. The default is applied by the controller rather than
	// stored in the resource.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="detectionWindowDuration must not be negative"
	DetectionWindowDuration *metav1.Duration `json:"detectionWindowDuration,omitempty"`
}

// DetectionWindow returns the effective rollback detection window: the configured window, or
// else controllerDefault when it is set, or else the built-in default.
func (c *RollbackConfig) DetectionWindow(controllerDefault *time.Duration) time.Duration {
	if c != nil && c.DetectionWindowDuration != nil {
		return c.DetectionWindowDuration.Duration
	}
	if controllerDefault != nil {
		return *controllerDefault
	}
	return defaults.RollbackDetectionWindow
}

// SunsetStrategy defines strategy to apply when sunsetting k8s deployments of drained versions.
type SunsetStrategy struct {
	// ScaledownDelay specifies how long to wait after a version is drained before scaling its Deployment to zero.
	// Defaults to 1 hour.
	// +optional
	// +kubebuilder:default="1h"
	ScaledownDelay *metav1.Duration `json:"scaledownDelay"`

	// DeleteDelay specifies how long to wait after a version is drained before deleting its Deployment.
	// Defaults to 24 hours.
	// +optional
	// +kubebuilder:default="24h"
	DeleteDelay *metav1.Duration `json:"deleteDelay"`
}

type AllAtOnceRolloutStrategy struct{}

// +kubebuilder:validation:XValidation:rule="duration(self.pauseDuration) >= duration('30s')",message="pause duration must be at least 30s"
type RolloutStep struct {
	// RampPercentage indicates what percentage of new workflow executions should be
	// routed to the new worker deployment version while this step is active.
	// For example, 15 means 15%.
	//
	// Acceptable range is [1,99] (1% to 99%).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=99
	RampPercentage int `json:"rampPercentage"`

	// PauseDuration indicates how long to pause before progressing to the next step.
	PauseDuration metav1.Duration `json:"pauseDuration"`
}

type ManualRolloutStrategy struct{}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
// +kubebuilder:resource:shortName=wd;wdeployment
//+kubebuilder:printcolumn:name="Current",type="string",JSONPath=".status.currentVersion.buildID",description="Current build ID"
//+kubebuilder:printcolumn:name="Target",type="string",JSONPath=".status.targetVersion.buildID",description="Target build ID"
//+kubebuilder:printcolumn:name="Ramp %",type="number",JSONPath=".status.targetVersion.rampPercentage",description="Ramp percentage"
//+kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Age"
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="name cannot be more than 63 characters"

// WorkerDeployment is the Schema for the workerdeployments API
type WorkerDeployment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec WorkerDeploymentSpec `json:"spec,omitempty"`

	// Defaulted to {} at admission so generic kstatus waiters read a
	// not-yet-reconciled WorkerDeployment as in progress.
	// +kubebuilder:default={}
	Status WorkerDeploymentStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// WorkerDeploymentList contains a list of WorkerDeployment
type WorkerDeploymentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WorkerDeployment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&WorkerDeployment{}, &WorkerDeploymentList{})
}
