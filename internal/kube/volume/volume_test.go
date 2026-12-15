// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package volume_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/temporal-worker-controller/internal/kube/volume"
	corev1 "k8s.io/api/core/v1"
)

func secretVolume(name, secretName string) corev1.Volume {
	return corev1.Volume{
		Name:         name,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secretName}},
	}
}

func TestUpsertAndRemoveByName(t *testing.T) {
	user := corev1.Volume{Name: "user-data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
	spec := &corev1.PodSpec{Volumes: []corev1.Volume{user}}

	volume.Upsert(spec, secretVolume("tls", "old-secret"))
	require.Len(t, spec.Volumes, 2)
	assert.Equal(t, secretVolume("tls", "old-secret"), spec.Volumes[1])

	// Upserting an existing name replaces it in place rather than appending.
	volume.Upsert(spec, secretVolume("tls", "new-secret"))
	require.Len(t, spec.Volumes, 2)
	assert.Equal(t, "new-secret", spec.Volumes[1].Secret.SecretName)

	volume.RemoveByName(spec, "tls")
	assert.Equal(t, []corev1.Volume{user}, spec.Volumes)

	// Removing a missing name is a no-op.
	volume.RemoveByName(spec, "missing")
	assert.Equal(t, []corev1.Volume{user}, spec.Volumes)
}

func TestUpsertIntoEmptySpec(t *testing.T) {
	spec := &corev1.PodSpec{}
	volume.Upsert(spec, secretVolume("tls", "s"))
	assert.Equal(t, []corev1.Volume{secretVolume("tls", "s")}, spec.Volumes)
}
