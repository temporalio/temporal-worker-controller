// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

// Package volumemount provides helpers for managing the VolumeMounts of a Container.
package volumemount

import (
	"slices"

	"github.com/temporalio/temporal-worker-controller/internal/kube/volume"
	corev1 "k8s.io/api/core/v1"
)

const (
	// TemporalTLSMountPath is where volume.TemporalTLSName is mounted in worker containers.
	TemporalTLSMountPath      = "/etc/temporal/tls"
	TemporalTLSClientKeyPath  = TemporalTLSMountPath + "/tls.key"
	TemporalTLSClientCertPath = TemporalTLSMountPath + "/tls.crt"

	// TemporalTLSCAMountPath is where volume.TemporalTLSCAName is mounted in worker containers.
	TemporalTLSCAMountPath = "/etc/temporal/tls-ca"
	TemporalTLSCACertPath  = TemporalTLSCAMountPath + "/ca.crt"

	// TemporalSATokenMountPath is where volume.TemporalSATokenName is mounted in worker containers.
	TemporalSATokenMountPath = "/var/run/secrets/temporal.io/serviceaccount"
	TemporalSATokenPath      = TemporalSATokenMountPath + "/" + volume.TemporalSATokenFileName
)

// TemporalTLS mounts volume.TemporalTLS into a worker container.
func TemporalTLS() corev1.VolumeMount {
	return corev1.VolumeMount{Name: volume.TemporalTLSName, MountPath: TemporalTLSMountPath}
}

// TemporalTLSCA mounts volume.TemporalTLSCA into a worker container.
func TemporalTLSCA() corev1.VolumeMount {
	return corev1.VolumeMount{Name: volume.TemporalTLSCAName, MountPath: TemporalTLSCAMountPath}
}

// TemporalSAToken mounts volume.TemporalServiceAccountToken into a worker container.
func TemporalSAToken() corev1.VolumeMount {
	return corev1.VolumeMount{Name: volume.TemporalSATokenName, MountPath: TemporalSATokenMountPath, ReadOnly: true}
}

// Upsert replaces the mount in ctr that has desired's name, or appends
// desired if ctr has no mount with that name.
func Upsert(ctr *corev1.Container, desired corev1.VolumeMount) {
	if i := slices.IndexFunc(ctr.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == desired.Name }); i >= 0 {
		ctr.VolumeMounts[i] = desired
		return
	}
	ctr.VolumeMounts = append(ctr.VolumeMounts, desired)
}

// RemoveByName removes the mount with the given name from ctr, if present.
func RemoveByName(ctr *corev1.Container, name string) {
	ctr.VolumeMounts = slices.DeleteFunc(
		ctr.VolumeMounts,
		func(m corev1.VolumeMount) bool {
			return m.Name == name
		},
	)
}
