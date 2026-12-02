// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package config

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/temporalio/temporal-worker-controller/internal/defaults"
)

const (
	IdentityEnvKey                                   = "CONTROLLER_IDENTITY"
	IdentitySuffixEnvKey                             = "CONTROLLER_IDENTITY_SUFFIX"
	MaxDeploymentVersionsIneligibleForDeletionEnvKey = "CONTROLLER_MAX_DEPLOYMENT_VERSIONS_INELIGIBLE_FOR_DELETION"
	WRTHPAMatchLabelsStripTemporalPrefixEnvKey       = "WRT_HPA_MATCH_LABELS_STRIP_TEMPORAL_PREFIX"
	DefaultRollbackDetectionWindowEnvKey             = "CONTROLLER_DEFAULT_ROLLBACK_DETECTION_WINDOW"
)

// GetDeprecatedControllerIdentity is used for smooth identity reclamation when rolling
// forward to the new identity format.
func GetDeprecatedControllerIdentity() string {
	if identity := os.Getenv(IdentityEnvKey); identity != "" {
		return identity
	}
	return defaults.DeprecatedDefaultControllerIdentity
}

// GetControllerIdentity returns the identity with controller env var and namespace uid suffix.
// Presence of both are ensured by main() and in Reconcile() for users of the controller as a library.
func GetControllerIdentity() string {
	id := os.Getenv(IdentityEnvKey)
	suffix := os.Getenv(IdentitySuffixEnvKey)
	if id != "" && suffix != "" {
		return id + "/" + suffix
	}
	return ""
}

func GetControllerMaxDeploymentVersionsIneligibleForDeletion() int32 {
	if maxStr := os.Getenv(MaxDeploymentVersionsIneligibleForDeletionEnvKey); maxStr != "" {
		i, err := strconv.Atoi(maxStr)
		if err == nil {
			return int32(i)
		}
	}
	return defaults.MaxVersionsIneligibleForDeletion
}

func GetWRTHPAMatchLabelsStripTemporalPrefix() bool {
	stripPrefix, err := strconv.ParseBool(os.Getenv(WRTHPAMatchLabelsStripTemporalPrefixEnvKey))
	return err == nil && stripPrefix
}

// ParseDefaultRollbackDetectionWindow parses a controller-wide rollback detection window given as a
// Go duration (e.g. "168h"). An empty value returns nil, so the built-in default applies. The manager
// reads it from the --default-rollback-detection-window flag, which defaults to the
// CONTROLLER_DEFAULT_ROLLBACK_DETECTION_WINDOW environment variable.
func ParseDefaultRollbackDetectionWindow(value string) (*time.Duration, error) {
	if value == "" {
		return nil, nil
	}
	window, err := time.ParseDuration(value)
	if err != nil {
		return nil, err
	}
	if window < 0 {
		return nil, fmt.Errorf("%q must not be negative", value)
	}
	return &window, nil
}
