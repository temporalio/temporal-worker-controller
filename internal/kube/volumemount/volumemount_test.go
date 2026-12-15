// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package volumemount_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/temporal-worker-controller/internal/kube/volumemount"
	corev1 "k8s.io/api/core/v1"
)

func TestUpsertAndRemoveByName(t *testing.T) {
	user := corev1.VolumeMount{Name: "user-data", MountPath: "/data"}
	stale := corev1.VolumeMount{Name: "token", MountPath: "/wrong"}
	ctr := &corev1.Container{VolumeMounts: []corev1.VolumeMount{user, stale}}

	// Upserting an existing name replaces it in place rather than appending.
	token := corev1.VolumeMount{Name: "token", MountPath: "/var/run/token", ReadOnly: true}
	volumemount.Upsert(ctr, token)
	require.Len(t, ctr.VolumeMounts, 2)
	assert.Equal(t, token, ctr.VolumeMounts[1])

	ca := corev1.VolumeMount{Name: "ca", MountPath: "/etc/ca"}
	volumemount.Upsert(ctr, ca)
	require.Len(t, ctr.VolumeMounts, 3)
	assert.Equal(t, ca, ctr.VolumeMounts[2])

	volumemount.RemoveByName(ctr, "token")
	volumemount.RemoveByName(ctr, "ca")
	assert.Equal(t, []corev1.VolumeMount{user}, ctr.VolumeMounts)

	// Removing a missing name is a no-op.
	volumemount.RemoveByName(ctr, "missing")
	assert.Equal(t, []corev1.VolumeMount{user}, ctr.VolumeMounts)
}
