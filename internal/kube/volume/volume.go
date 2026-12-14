// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

// Package volume provides helpers for managing the Volumes of a Pod spec.
package volume

import (
	"slices"

	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

const (
	// TemporalTLSName is the mTLS client cert/key secret volume mounted into worker
	// pods when Connection.mutualTLSSecretRef is set.
	TemporalTLSName = "temporal-tls"

	// TemporalTLSCAName is the private-CA secret volume mounted into worker pods when
	// Connection.tls.caCertSecretRef is set. See ConnectionTLSConfig.CACertSecretRef.
	TemporalTLSCAName = "temporal-tls-ca"

	// TemporalSATokenName is the projected ServiceAccount token volume mounted into
	// worker pods when Connection.serviceAccountToken is set.
	TemporalSATokenName = "temporal-sa-token"
	// TemporalSATokenFileName is the file the token is projected to within TemporalSATokenName.
	TemporalSATokenFileName = "token"
)

// TemporalTLS is the mTLS client cert/key secret volume.
func TemporalTLS(secretName string) corev1.Volume {
	return secret(TemporalTLSName, secretName)
}

// TemporalTLSCA is the private-CA secret volume.
func TemporalTLSCA(secretName string) corev1.Volume {
	return secret(TemporalTLSCAName, secretName)
}

// TemporalServiceAccountToken is the projected token kubelet refreshes for worker pods.
func TemporalServiceAccountToken(auth *temporaliov1alpha1.ServiceAccountTokenAuth) corev1.Volume {
	expiration := TemporalServiceAccountTokenExpirationSeconds(auth)
	return corev1.Volume{
		Name: TemporalSATokenName,
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{
					ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
						Audience:          auth.Audience,
						ExpirationSeconds: &expiration,
						Path:              TemporalSATokenFileName,
					},
				}},
			},
		},
	}
}

// TemporalServiceAccountTokenExpirationSeconds is the lifetime requested for a worker
// token. An unset spec uses the one-hour default.
func TemporalServiceAccountTokenExpirationSeconds(auth *temporaliov1alpha1.ServiceAccountTokenAuth) int64 {
	if auth == nil || auth.ExpirationSeconds == nil {
		return temporaliov1alpha1.DefaultServiceAccountTokenExpirationSeconds
	}
	return *auth.ExpirationSeconds
}

func secret(name, secretName string) corev1.Volume {
	return corev1.Volume{
		Name:         name,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secretName}},
	}
}

// Upsert replaces the volume in spec that has desired's name, or appends
// desired if spec has no volume with that name.
func Upsert(spec *corev1.PodSpec, desired corev1.Volume) {
	if i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == desired.Name }); i >= 0 {
		spec.Volumes[i] = desired
		return
	}
	spec.Volumes = append(spec.Volumes, desired)
}

// RemoveByName removes the volume with the given name from spec, if present.
func RemoveByName(spec *corev1.PodSpec, name string) {
	spec.Volumes = slices.DeleteFunc(
		spec.Volumes,
		func(v corev1.Volume) bool {
			return v.Name == name
		},
	)
}
