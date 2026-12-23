// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	snapshotv1alpha1 "github.com/ai-dynamo/snapshot/api/v1alpha1"
)

// A pod can be the source of several work orders, one per container, and each runs on its own queue
// key, so two can reconcile at once. A checkpoint changes the live pod: it ends its target, and the
// crash sweep kills the pod's containers. Two at once break each other: one's dump reads as a crash
// to the other, and the containers share state, such as the pod's /dev/shm, that both dumps touch.
//
// The cache alone cannot keep them apart. It names the oldest work order the owner, but creation
// timestamps have one-second resolution and names break the tie, so a sibling that arrives after a
// capture began can sort before it. So a checkpoint claims the whole pod right before its first step
// that changes the workload (claimCapturePod) and holds it until its pass ends, and the work order
// stays the owner until the cache shows it done (captureOwner), which is also what the next
// capture's crash sweep reads.

// errCapturePodBusy refuses the start of a checkpoint while another one of the same pod runs. The
// source is as it was found, so the work order waits for its turn.
var errCapturePodBusy = errors.New("another checkpoint of the source pod is running")

// claimCapturePod claims a pod for the work order owner, in the map that holds the claims on single
// containers. A pod that owner already holds stays its. It returns the holder, and whether that is
// owner. The pass that claimed the pod releases it with releaseCapturePod.
func claimCapturePod(claims *sync.Map, pod ktypes.UID, owner string) (any, bool) {
	holder, held := claims.LoadOrStore(string(pod), owner)
	return holder, !held || holder == any(owner)
}

func releaseCapturePod(claims *sync.Map, pod ktypes.UID, owner string) {
	claims.CompareAndDelete(string(pod), owner)
}

// captureOwner names the work order that may capture from pod. A checkpoint that started keeps the
// pod until the cache shows its work order done or being deleted. Otherwise captureOwnerForPod
// decides. started holds the starts this agent process recorded, which the cache may not show yet.
func captureOwner(index cache.Indexer, started *sync.Map, pod *corev1.Pod) (string, error) {
	objs, err := index.ByIndex(podRefIndex, pod.Namespace+"/"+pod.Name)
	if err != nil {
		return "", fmt.Errorf("look up PodSnapshotContent by source pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	var underway []any
	for _, obj := range objs {
		content, ok := contentFromInformerObj(obj)
		if !ok || !captureUnderway(started, content) {
			continue
		}
		if reason, _ := classifySourcePodIdentity(content, pod); reason == "" {
			underway = append(underway, obj)
		}
	}
	if owner := chooseActiveContent(underway); owner != "" {
		return owner, nil
	}
	return captureOwnerForPod(index, pod)
}

// captureUnderway reports whether content's checkpoint started. A start only the cache shows was
// recorded by an agent process that is gone. Its standalone work order is about to fail as
// interrupted, while a pod group member has its own rule for that in captureOwnerForPod.
func captureUnderway(started *sync.Map, content *snapshotv1alpha1.PodSnapshotContent) bool {
	if value, found := started.Load(content.Name); found && value.(startedCapture).uid == content.UID {
		return true
	}
	return content.Spec.PodGroup == nil && contentStarted(content)
}
