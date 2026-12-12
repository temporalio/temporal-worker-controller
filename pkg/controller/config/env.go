// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package config

import (
	"fmt"
	"os"
	"regexp"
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
	WorkerEnvVarPrefixEnvKey                         = "WORKER_ENV_VAR_PREFIX"
)

var envVarPrefixPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseWorkerEnvVarPrefix checks a prefix for the names of the environment variables the
// controller injects into worker pods. An empty value keeps the default names. Otherwise
// the prefix must start with a letter or underscore and contain only letters, digits and
// underscores, so that every prefixed name is still a valid environment variable name.
func ParseWorkerEnvVarPrefix(value string) (string, error) {
	if value == "" || envVarPrefixPattern.MatchString(value) {
		return value, nil
	}
	return "", fmt.Errorf("%q is not a valid environment variable name prefix: use letters, digits and "+
		"underscores, starting with a letter or underscore", value)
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
