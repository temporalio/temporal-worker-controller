// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package v1alpha1

import (
	"context"
	"fmt"
	"time"

	"github.com/temporalio/temporal-worker-controller/internal/defaults"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func (r *WorkerDeployment) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return (&WorkerDeploymentValidator{}).SetupWebhookWithManager(mgr)
}

// WorkerDeploymentValidator validates WorkerDeployments with the controller's configuration.
// +kubebuilder:object:generate=false
type WorkerDeploymentValidator struct {
	// DefaultRollbackDetectionWindow is the controller-wide rollback detection window for
	// WorkerDeployments that don't set one. Nil means the built-in default.
	DefaultRollbackDetectionWindow *time.Duration
}

var _ webhook.CustomValidator = &WorkerDeploymentValidator{}

// SetupWebhookWithManager registers the WorkerDeployment defaulting and validating webhooks.
func (v *WorkerDeploymentValidator) SetupWebhookWithManager(mgr ctrl.Manager) error {
	dep := &WorkerDeployment{}
	return ctrl.NewWebhookManagedBy(mgr, dep).
		WithCustomDefaulter(dep).
		WithCustomValidator(v).
		Complete()
}

// ValidateCreate implements webhook.CustomValidator.
func (v *WorkerDeploymentValidator) ValidateCreate(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	return validateWorkerDeploymentObject(obj, v.DefaultRollbackDetectionWindow)
}

// ValidateUpdate implements webhook.CustomValidator.
func (v *WorkerDeploymentValidator) ValidateUpdate(_ context.Context, _ runtime.Object, newObj runtime.Object) (admission.Warnings, error) {
	return validateWorkerDeploymentObject(newObj, v.DefaultRollbackDetectionWindow)
}

// ValidateDelete implements webhook.CustomValidator.
func (v *WorkerDeploymentValidator) ValidateDelete(context.Context, runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

// +kubebuilder:webhook:path=/mutate-temporal-io-v1alpha1-workerdeployment,mutating=true,failurePolicy=fail,sideEffects=None,groups=temporal.io,resources=workerdeployments,verbs=create;update,versions=v1alpha1,name=mworkerdeployment.kb.io,admissionReviewVersions=v1

var _ webhook.CustomDefaulter = &WorkerDeployment{}
var _ webhook.CustomValidator = &WorkerDeployment{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the type
func (r *WorkerDeployment) Default(ctx context.Context, obj runtime.Object) error {
	dep, ok := obj.(*WorkerDeployment)
	if !ok {
		return apierrors.NewBadRequest("expected a WorkerDeployment")
	}

	if err := dep.Spec.Default(ctx); err != nil {
		return err
	}

	return nil
}

func (s *WorkerDeploymentSpec) Default(ctx context.Context) error {
	if s.SunsetStrategy.ScaledownDelay == nil {
		s.SunsetStrategy.ScaledownDelay = &v1.Duration{Duration: defaults.ScaledownDelay}
	}

	if s.SunsetStrategy.DeleteDelay == nil {
		s.SunsetStrategy.DeleteDelay = &v1.Duration{Duration: defaults.DeleteDelay}
	}

	return nil
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type
func (r *WorkerDeployment) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	return r.validateForUpdateOrCreate(ctx, obj)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type
func (r *WorkerDeployment) ValidateUpdate(ctx context.Context, oldObj runtime.Object, newObj runtime.Object) (admission.Warnings, error) {
	return r.validateForUpdateOrCreate(ctx, newObj)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type
func (r *WorkerDeployment) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

func (r *WorkerDeployment) validateForUpdateOrCreate(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	return validateWorkerDeploymentObject(obj, nil)
}

func validateWorkerDeploymentObject(obj runtime.Object, defaultRollbackWindow *time.Duration) (admission.Warnings, error) {
	dep, ok := obj.(*WorkerDeployment)
	if !ok {
		return nil, apierrors.NewBadRequest("expected a WorkerDeployment")
	}

	return validateForUpdateOrCreate(dep, defaultRollbackWindow)
}

func validateForUpdateOrCreate(dep *WorkerDeployment, defaultRollbackWindow *time.Duration) (admission.Warnings, error) {
	allErrs := validateRolloutStrategy(dep.Spec.RolloutStrategy)
	allErrs = append(allErrs, metav1validation.ValidateLabels(dep.Spec.DeploymentLabels, field.NewPath("spec.deploymentLabels"))...)
	for i, group := range dep.Spec.WorkerGroups {
		allErrs = append(allErrs, metav1validation.ValidateLabels(group.DeploymentLabels, field.NewPath("spec.workerGroups").Index(i).Child("deploymentLabels"))...)
	}
	if len(allErrs) > 0 {
		return nil, newInvalidErr(dep, allErrs)
	}
	return validateDeploymentSpec(dep.Spec, defaultRollbackWindow), nil
}

// validateRolloutStrategy checks constraints that the CRD schema cannot enforce:
// rampPercentage must be strictly increasing across steps, and the rules involving
// gate.input, which is an unstructured JSON field invisible to CEL — a rule naming it
// fails to compile and the CRD is rejected at install time. That covers gate.input and
// gate.inputFrom being mutually exclusive, and the binary encodings requiring
// gate.inputFrom. All other rollout constraints are enforced by the CRD CEL rules.
func validateRolloutStrategy(s RolloutStrategy) []*field.Error {
	var allErrs []*field.Error

	if s.Strategy == UpdateProgressive {
		var lastRamp int
		for i, step := range s.Steps {
			if step.RampPercentage <= lastRamp {
				allErrs = append(allErrs,
					field.Invalid(field.NewPath(fmt.Sprintf("spec.rollout.steps[%d].rampPercentage", i)), step.RampPercentage, "rampPercentage must increase between each step"),
				)
			}
			lastRamp = step.RampPercentage
		}
	}

	if s.Gate != nil && s.Gate.Input != nil && s.Gate.InputFrom != nil {
		allErrs = append(allErrs,
			field.Invalid(field.NewPath("spec.rollout.gate"), "input & inputFrom",
				"only one of input or inputFrom may be set"),
		)
	}

	if s.Gate != nil {
		isProtoEncoding := s.Gate.Encoding == PayloadMetadataEncodingTypeProtoJSON ||
			s.Gate.Encoding == PayloadMetadataEncodingTypeProto
		switch {
		case s.Gate.Encoding == PayloadMetadataEncodingTypeProto && s.Gate.MessageType == "":
			allErrs = append(allErrs,
				field.Invalid(field.NewPath("spec.rollout.gate.messageType"), s.Gate.MessageType,
					"messageType is required when encoding is binary/protobuf"),
			)
		case s.Gate.MessageType != "" && !isProtoEncoding:
			allErrs = append(allErrs,
				field.Invalid(field.NewPath("spec.rollout.gate.messageType"), s.Gate.MessageType,
					"messageType may only be set when encoding is json/protobuf or binary/protobuf"),
			)
		}

		// The binary encodings describe raw bytes, which inline input cannot carry: it is
		// written as JSON in the resource itself. The bytes have to come from a Secret or a
		// ConfigMap binaryData key instead. Declaring one of these encodings with no input at
		// all is rejected too, since the encoding would then describe a payload that is never
		// sent. This reports encoding as the offending value rather than the input.
		isBinaryEncoding := s.Gate.Encoding == PayloadMetadataEncodingTypeBinary ||
			s.Gate.Encoding == PayloadMetadataEncodingTypeProto
		switch {
		case isBinaryEncoding && s.Gate.Input != nil:
			allErrs = append(allErrs,
				field.Invalid(field.NewPath("spec.rollout.gate.encoding"), s.Gate.Encoding,
					"encoding binary/plain and binary/protobuf cannot be used with inline input, which cannot carry raw bytes; use inputFrom with a Secret or a ConfigMap binaryData key"),
			)
		case isBinaryEncoding && s.Gate.InputFrom == nil:
			allErrs = append(allErrs,
				field.Invalid(field.NewPath("spec.rollout.gate.encoding"), s.Gate.Encoding,
					"encoding binary/plain and binary/protobuf require inputFrom with a Secret or a ConfigMap binaryData key"),
			)
		}
	}

	return allErrs
}

// validateDeploymentSpec examines the supplied WorkerDeploymentSpec structs
// and returns any warnings about using the deprecated replicas,
// minReadySeconds and ProgressDeadlineSeconds fields instead of the
// WorkerDeploymentSpec.Deployment struct field, or alongside worker groups,
// which ignore them, about group selectors the controller ignores, about
// drainingDeployment.replicas being ignored while an autoscaler manages
// replicas, and about a rollback detection window that outlasts the sunset
// delays.
func validateDeploymentSpec(spec WorkerDeploymentSpec, defaultRollbackWindow *time.Duration) admission.Warnings {
	var warns admission.Warnings
	if window, retention := spec.Rollback.DetectionWindow(defaultRollbackWindow), drainedVersionRetention(spec); window > retention {
		source := "spec.rollback.detectionWindowDuration"
		if spec.Rollback == nil || spec.Rollback.DetectionWindowDuration == nil {
			source = "the default rollback detection window"
		}
		warns = append(warns, fmt.Sprintf("%s (%s) is longer than spec.sunset.scaledownDelay + spec.sunset.deleteDelay (%s); a version that drains quickly may be deleted before the window ends, and a return to it is then not detected as a rollback", source, window, retention))
	}
	if !spec.HasWorkerGroups() && spec.DrainingDeployment != nil && spec.DrainingDeployment.Replicas != nil && spec.DeploymentSpec().Replicas == nil {
		warns = append(warns, "spec.drainingDeployment.replicas is ignored because spec.deployment.replicas is not set; an autoscaler manages replicas")
	}
	if spec.HasWorkerGroups() {
		// progressDeadlineSeconds isn't checked: the CRD defaults it on every spec.
		if spec.MinReadySeconds > 0 {
			warns = append(warns, "spec.minReadySeconds is ignored with spec.workerGroups; set deployment.minReadySeconds on each worker group instead")
		}
		if spec.Replicas != nil {
			warns = append(warns, "spec.replicas is ignored with spec.workerGroups; set deployment.replicas on each worker group instead")
		}
	} else if spec.Deployment == nil {
		if spec.MinReadySeconds > 0 {
			warns = append(warns, "spec.minReadySeconds is deprecated; use spec.deployment.minReadySeconds instead")
		}
		if spec.ProgressDeadlineSeconds != nil {
			warns = append(warns, "spec.progressDeadlineSeconds is deprecated; use spec.deployment.progressDeadlineSeconds instead")
		}
		if spec.Replicas != nil {
			warns = append(warns, "spec.replicas is deprecated; use spec.deployment.replicas instead")
		}
	}
	for i, group := range spec.WorkerGroups {
		if group.Deployment.Selector != nil {
			warns = append(warns, fmt.Sprintf("spec.workerGroups[%d].deployment.selector is ignored; the controller computes each group's selector", i))
		}
		if group.DrainingDeployment != nil && group.DrainingDeployment.Replicas != nil && group.Deployment.Replicas == nil {
			warns = append(warns, fmt.Sprintf("spec.workerGroups[%d].drainingDeployment.replicas is ignored because spec.workerGroups[%d].deployment.replicas is not set; an autoscaler manages replicas", i, i))
		}
	}
	return warns
}

// drainedVersionRetention returns how long a drained version is kept before it is deleted,
// using the default sunset delays for unset fields.
func drainedVersionRetention(spec WorkerDeploymentSpec) time.Duration {
	scaledown, del := defaults.ScaledownDelay, defaults.DeleteDelay
	if spec.SunsetStrategy.ScaledownDelay != nil {
		scaledown = spec.SunsetStrategy.ScaledownDelay.Duration
	}
	if spec.SunsetStrategy.DeleteDelay != nil {
		del = spec.SunsetStrategy.DeleteDelay.Duration
	}
	return scaledown + del
}

func newInvalidErr(dep *WorkerDeployment, errs field.ErrorList) *apierrors.StatusError {
	return apierrors.NewInvalid(dep.GroupVersionKind().GroupKind(), dep.GetName(), errs)
}
