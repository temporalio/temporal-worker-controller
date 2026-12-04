// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package config_test

import (
	"testing"

	"github.com/temporalio/temporal-worker-controller/pkg/controller/config"
)

func TestConfigFromEnvIdentity(t *testing.T) {
	t.Setenv(config.IdentityEnvKey, "prefix-from-env")
	t.Setenv(config.IdentitySuffixEnvKey, "suffix-from-env")

	cfg := config.ConfigFromEnv()

	if cfg.ControllerIdentity != "prefix-from-env" {
		t.Fatalf("ConfigFromEnv().ControllerIdentity = %q, want %q", cfg.ControllerIdentity, "prefix-from-env")
	}
	if cfg.ControllerIdentitySuffix != "suffix-from-env" {
		t.Fatalf("ConfigFromEnv().ControllerIdentitySuffix = %q, want %q", cfg.ControllerIdentitySuffix, "suffix-from-env")
	}
}

func TestConfigGetControllerIdentity(t *testing.T) {
	tests := map[string]struct {
		cfg  config.Config
		want string
	}{
		"both parts set joins with slash": {
			cfg:  config.Config{ControllerIdentity: "prefix", ControllerIdentitySuffix: "suffix"},
			want: "prefix/suffix",
		},
		"missing prefix returns empty": {
			cfg:  config.Config{ControllerIdentitySuffix: "suffix"},
			want: "",
		},
		"missing suffix returns empty": {
			cfg:  config.Config{ControllerIdentity: "prefix"},
			want: "",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := tc.cfg.GetControllerIdentity(); got != tc.want {
				t.Fatalf("GetControllerIdentity() = %q, want %q", got, tc.want)
			}
		})
	}
}
