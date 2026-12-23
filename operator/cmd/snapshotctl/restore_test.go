// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ai-dynamo/snapshot/api/podcontract"
	snapshotv1alpha1 "github.com/ai-dynamo/snapshot/api/v1alpha1"
)

// snapshotsCheckpointing serves PodSnapshots that each checkpoint the given
// containers, and records which ones were read. A PodSnapshot of no container
// has no source Pod.
func snapshotsCheckpointing(containers map[string][]string, read *[]string) func(string) (*snapshotv1alpha1.PodSnapshot, error) {
	return func(name string) (*snapshotv1alpha1.PodSnapshot, error) {
		*read = append(*read, name)
		checkpointed, found := containers[name]
		if !found {
			return nil, errors.New("not found")
		}
		snapshot := &snapshotv1alpha1.PodSnapshot{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "inference"}}
		if len(checkpointed) != 0 {
			snapshot.Spec.Source.PodRef = &snapshotv1alpha1.PodReference{Name: "source", Containers: checkpointed}
		}
		return snapshot, nil
	}
}

func restoreManifest(annotations map[string]string, containers ...string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "restored", Annotations: annotations}}
	for _, name := range containers {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: name, Image: "busybox"})
	}
	return pod
}

func TestRequestedRestorePod(t *testing.T) {
	snapshots := map[string][]string{
		"worker-snapshot": {"main"},
		"snap-prefill":    {"prefill"},
		"snap-decode":     {"decode"},
		"two-containers":  {"a", "b"},
		"shared":          nil,
	}
	fromMap := func(value string) map[string]string {
		return map[string]string{podcontract.RestoreFromMapAnnotation: value}
	}

	t.Run("--snapshot", func(t *testing.T) {
		var read []string
		manifest := restoreManifest(map[string]string{podcontract.RestoreContainerMapAnnotation: "main=engine-0,main=engine-1"}, "engine-0", "engine-1")

		pod, names, err := requestedRestorePod(manifest, "inference", "worker-snapshot", "", snapshotsCheckpointing(snapshots, &read))

		require.NoError(t, err)
		assert.Equal(t, "worker-snapshot", pod.Annotations[podcontract.RestoreFromAnnotation])
		assert.NotNil(t, pod.Spec.Containers[1].StartupProbe)
		assert.Equal(t, []string{"worker-snapshot"}, names)
	})

	t.Run("restore-from-map in the manifest", func(t *testing.T) {
		var read []string
		manifest := restoreManifest(fromMap("prefill=snap-prefill,decode=snap-decode,decode-1=snap-decode"), "prefill", "decode", "decode-1", "router")

		pod, names, err := requestedRestorePod(manifest, "inference", "", podcontract.DefaultSeccompLocalhostProfile, snapshotsCheckpointing(snapshots, &read))

		require.NoError(t, err)
		assert.NotContains(t, pod.Annotations, podcontract.RestoreFromAnnotation)
		assert.Equal(t, corev1.RestartPolicyNever, pod.Spec.RestartPolicy)
		for i, container := range pod.Spec.Containers {
			assert.Equal(t, i < 3, container.StartupProbe != nil, container.Name)
			assert.Equal(t, i < 3, container.SecurityContext != nil, container.Name)
		}
		assert.Equal(t, []string{"snap-prefill", "snap-decode"}, read, "each PodSnapshot is checked once")
		assert.Equal(t, []string{"snap-prefill", "snap-decode"}, names)
	})

	for name, tc := range map[string]struct {
		annotations map[string]string
		snapshot    string
		want        string
	}{
		"no PodSnapshot named":              {want: "--snapshot is required"},
		"--snapshot and restore-from-map":   {annotations: fromMap("prefill=snap-prefill"), snapshot: "snap-prefill", want: "--snapshot cannot be combined"},
		"a PodSnapshot that is missing":     {annotations: fromMap("prefill=snap-prefill,decode=missing"), want: "not found"},
		"a PodSnapshot of two containers":   {annotations: fromMap("prefill=two-containers"), want: "exactly one container"},
		"a PodSnapshot of a SharedSnapshot": {annotations: fromMap("prefill=shared"), want: "refers to a SharedSnapshot"},
		"--snapshot of a SharedSnapshot":    {snapshot: "shared", want: "refers to a SharedSnapshot"},
		"a destination the Pod has not":     {annotations: fromMap("other=snap-prefill"), want: `no destination container named "other"`},
		"restore-from-map and restore-from": {annotations: map[string]string{
			podcontract.RestoreFromMapAnnotation: "prefill=snap-prefill",
			podcontract.RestoreFromAnnotation:    "snap-prefill",
		}, want: "cannot be combined"},
		"restore-from-map and a pod group": {annotations: map[string]string{
			podcontract.RestoreFromMapAnnotation:   "prefill=snap-prefill",
			podcontract.RestoreFromGroupAnnotation: "group-a",
		}, want: "cannot be combined"},
		"restore-from-map and retries": {annotations: map[string]string{
			podcontract.RestoreFromMapAnnotation:    "prefill=snap-prefill",
			podcontract.RestoreRetryLimitAnnotation: "2",
		}, want: "whose restores are not retried"},
		"restore-from-map and a cold start": {annotations: map[string]string{
			podcontract.RestoreFromMapAnnotation:       "prefill=snap-prefill",
			podcontract.RestoreFailurePolicyAnnotation: "cold-start",
		}, want: "cannot be combined"},
	} {
		t.Run(name, func(t *testing.T) {
			var read []string

			_, _, err := requestedRestorePod(restoreManifest(tc.annotations, "prefill", "decode"), "inference", tc.snapshot, "",
				snapshotsCheckpointing(snapshots, &read))

			require.ErrorContains(t, err, tc.want)
		})
	}
}
