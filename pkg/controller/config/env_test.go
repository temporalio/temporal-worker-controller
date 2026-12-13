// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package config_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/temporalio/temporal-worker-controller/pkg/controller/config"
)

func TestGetWRTHPAMatchLabelsStripTemporalPrefix(t *testing.T) {
	tests := map[string]struct {
		value string
		want  bool
	}{
		"unset":          {"", false},
		"false":          {"false", false},
		"true":           {"true", true},
		"uppercase true": {"TRUE", true},
		"invalid":        {"not-a-bool", false},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv(config.WRTHPAMatchLabelsStripTemporalPrefixEnvKey, tc.value)
			if got := config.GetWRTHPAMatchLabelsStripTemporalPrefix(); got != tc.want {
				t.Fatalf("GetWRTHPAMatchLabelsStripTemporalPrefix() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestConfigFromEnvWRTAllowedKinds(t *testing.T) {
	tests := map[string]struct {
		value string
		want  []string
	}{
		"empty rejects all kinds":        {"", nil},
		"single kind":                    {"HorizontalPodAutoscaler", []string{"HorizontalPodAutoscaler"}},
		"comma-separated kinds":          {"HorizontalPodAutoscaler,PodDisruptionBudget", []string{"HorizontalPodAutoscaler", "PodDisruptionBudget"}},
		"surrounding spaces are trimmed": {" PodDisruptionBudget , HorizontalPodAutoscaler ", []string{"PodDisruptionBudget", "HorizontalPodAutoscaler"}},
		"empty entries are dropped":      {",,PodDisruptionBudget,,", []string{"PodDisruptionBudget"}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("ALLOWED_KINDS", tc.value)
			got := config.ConfigFromEnv().WRTAllowedKinds
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ConfigFromEnv().WRTAllowedKinds = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseDefaultRollbackDetectionWindow(t *testing.T) {
	tests := map[string]struct {
		value   string
		want    *time.Duration
		wantErr bool
	}{
		"empty":    {value: ""},
		"duration": {value: "168h", want: durationPtr(168 * time.Hour)},
		"zero":     {value: "0s", want: durationPtr(0)},
		"invalid":  {value: "7d", wantErr: true},
		"negative": {value: "-1h", wantErr: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := config.ParseDefaultRollbackDetectionWindow(tc.value)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseDefaultRollbackDetectionWindow(%q) error = %v, wantErr %t", tc.value, err, tc.wantErr)
			}
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("ParseDefaultRollbackDetectionWindow(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestWithDefaultRollbackDetectionWindow(t *testing.T) {
	var cfg config.Config
	config.WithDefaultRollbackDetectionWindow(0)(&cfg)
	if cfg.DefaultRollbackDetectionWindow == nil || *cfg.DefaultRollbackDetectionWindow != 0 {
		t.Fatalf("DefaultRollbackDetectionWindow = %v, want 0s", cfg.DefaultRollbackDetectionWindow)
	}
}

func durationPtr(d time.Duration) *time.Duration { return &d }

func TestParseWorkerEnvVarPrefix(t *testing.T) {
	for _, valid := range []string{"", "ACME_", "acme_", "_X", "MY_APP2_", "A"} {
		got, err := config.ParseWorkerEnvVarPrefix(valid)
		if err != nil || got != valid {
			t.Errorf("ParseWorkerEnvVarPrefix(%q) = %q, %v; want %q, nil", valid, got, err, valid)
		}
	}
	for _, invalid := range []string{"1ACME_", "ACME-", "ACME ", "AC=ME_", "ÄCME_"} {
		if got, err := config.ParseWorkerEnvVarPrefix(invalid); err == nil {
			t.Errorf("ParseWorkerEnvVarPrefix(%q) = %q, nil; want an error", invalid, got)
		}
	}
}
