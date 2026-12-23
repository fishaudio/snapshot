// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	snapshotruntime "github.com/ai-dynamo/snapshot/agent/internal/runtime"
	"github.com/ai-dynamo/snapshot/api/podcontract"
)

// Ending a restore of a restore-from-map Pod. A restore that will not run,
// because the gates refused it, its preflight failed, or its snapshot was not
// ready in time, ends the way a failed restore does: each destination
// container gets restore-failed in its control directory and is killed. The
// container then starts again at once, without a restore, instead of when its
// own wait for one runs out.
//
// restore-failed is also what keeps a later restore out of that container,
// across container and agent restarts: claimForRestore never restores into a
// container that holds it. The Pod's terminal condition keeps the restore
// from running again in the first place; the marker covers the cases where
// that condition was not written.

// waitsForSnapshot reports whether reason is one of the preflight waits for
// the snapshot itself, which config.restore.snapshotWaitSeconds bounds.
func waitsForSnapshot(reason string) bool {
	switch reason {
	case podcontract.RestoreReasonSnapshotPending, podcontract.RestoreReasonContentPending, artifactPendingReason:
		return true
	}
	return false
}

// endPreflight records the terminal outcome of a preflight that returned no
// plan. It returns whether the Pod needs another pass. In a restore-from-map
// Pod it ends the destination containers first. Other Pods keep theirs: they
// run the restore proxy, and wait for the Pod's owner to act.
func (w *NodeController) endPreflight(ctx context.Context, pod *corev1.Pod, reason, message string) bool {
	if usesRestoreClaim(pod) && isRestorePodActive(pod) {
		return w.endRestore(ctx, pod, w.endableDestinations(ctx, pod), reason, message)
	}
	return w.finishRestore(ctx, pod, nil, corev1.ConditionFalse, reason, message) != nil
}

// endRestore ends the destination containers of a restore that ends with
// none of them restored, then records reason and message as its outcome.
// Destinations whose container has not started yet are ended by later passes,
// which their start triggers. It returns whether the Pod needs another pass.
//
// The containers are ended before the outcome is recorded: if the record
// fails, the marker keeps any later restore out of the containers ended here.
func (w *NodeController) endRestore(ctx context.Context, pod *corev1.Pod, destinations []string, reason, message string) bool {
	unstarted := w.endDestinations(ctx, pod, destinations)
	w.keepEndingRestore(pod, unstarted)
	err := w.finishRestore(ctx, pod, nil, corev1.ConditionFalse, reason, message)
	return err != nil || len(unstarted) != 0
}

// continueEndingRestore ends the destinations of an ended restore that had
// not started when it ended. It returns whether some still have not.
func (w *NodeController) continueEndingRestore(ctx context.Context, pod *corev1.Pod) bool {
	value, ending := w.endingRestores.Load(pod.UID)
	if !ending {
		return false
	}
	var unstarted []string
	if pod.DeletionTimestamp == nil && isRestorePodActive(pod) {
		unstarted = w.endDestinations(ctx, pod, value.([]string))
	}
	w.keepEndingRestore(pod, unstarted)
	return len(unstarted) != 0
}

// keepEndingRestore remembers the destinations that are still to be ended.
func (w *NodeController) keepEndingRestore(pod *corev1.Pod, unstarted []string) {
	if len(unstarted) == 0 {
		w.endingRestores.Delete(pod.UID)
		return
	}
	w.endingRestores.Store(pod.UID, unstarted)
}

// endDestinations ends each destination whose container has started, and
// returns the destinations whose container never has. One that ran and
// stopped only gets the marker, through the node's path of its control
// volume, which its next start reads.
func (w *NodeController) endDestinations(ctx context.Context, pod *corev1.Pod, destinations []string) []string {
	podKey := client.ObjectKeyFromObject(pod).String()
	var unstarted []string
	for _, destination := range destinations {
		log := w.log.WithValues("pod", podKey, "destination_container", destination)
		if containerID := w.runningDestinationContainer(ctx, pod, destination); containerID != "" {
			w.endDestination(ctx, pod, destination, containerID, log.WithValues("container_id", containerID))
		} else if containerID, stopped := stoppedDestinationContainer(pod, destination); stopped {
			w.markRestoreFailedOnNode(ctx, pod, destination, containerID, log.WithValues("container_id", containerID))
		} else {
			unstarted = append(unstarted, destination)
		}
	}
	return unstarted
}

// stoppedDestinationContainer returns the ID of a destination's container
// that ran and stopped, and whether there is one.
func stoppedDestinationContainer(pod *corev1.Pod, destination string) (string, bool) {
	status := containerStatus(pod, destination)
	if status == nil {
		return "", false
	}
	for _, state := range []corev1.ContainerState{status.State, status.LastTerminationState} {
		if state.Terminated != nil {
			return snapshotruntime.StripCRIScheme(state.Terminated.ContainerID), true
		}
	}
	return "", false
}

// runningDestinationContainer finds a destination's running container in the
// Pod status, or else in the node runtime. Unlike resolveRestoreContainerID it
// asks once: a container that has not started is ended by the pass its start
// triggers.
func (w *NodeController) runningDestinationContainer(ctx context.Context, pod *corev1.Pod, destination string) string {
	if containerID := restoreContainerIDFromStatus(pod, destination); containerID != "" {
		return containerID
	}
	resolveCtx, cancel := context.WithTimeout(ctx, containerResolveAttemptTimeout)
	defer cancel()
	containerID, err := w.runtime.ResolveContainerIDByPod(resolveCtx, pod.Name, pod.Namespace, destination)
	if err != nil {
		return ""
	}
	return containerID
}

// endDestination ends one destination container that its restore did not
// reach: restore-failed in its control directory, then a kill. A container
// that already holds restore-failed or restore-complete was told its outcome
// before, by an earlier pass, an earlier agent or its own workload, and may be
// running its workload by now, so it is left alone. So is one whose control
// directory cannot be read.
//
// The agent claims the container before it ends it, and kills only a
// container whose claim is its own: one its workload claimed first is starting
// without a restore. A claim made for an earlier container, or one that could
// not be decided, gets restore-failed, so what waits in this container stops
// waiting, but no kill.
func (w *NodeController) endDestination(ctx context.Context, pod *corev1.Pod, destination, containerID string, log logr.Logger) {
	hostPID, _, err := w.runtime.ResolveContainer(ctx, containerID)
	if err != nil {
		log.V(1).Info("Cannot resolve the destination container to end it; marking it through the node's path", "error", err.Error())
		w.markRestoreFailedOnNode(ctx, pod, destination, containerID, log)
		return
	}
	told, err := w.destinationTold(hostPID)
	switch {
	case err != nil:
		log.Error(err, "Cannot tell whether the destination container was already told its restore outcome; leaving it alone")
		return
	case told:
		log.V(1).Info("Destination container already holds its restore outcome; leaving it alone")
		return
	}
	claim, err := w.claimDestination(hostPID, containerID)
	switch {
	case err != nil:
		log.Error(err, "Cannot claim the destination container to end it; telling it that no restore is coming, without a kill")
		w.tellNoRestoreComing(pod, hostPID, log)
	case claim.heldByWorkload():
		log.Info("The destination container's workload claimed it first; leaving it to start without a restore")
	case !claim.ours:
		log.Info("The destination container's claim is not this agent's; telling it that no restore is coming, without a kill",
			"claim", claim.describe())
		w.tellNoRestoreComing(pod, hostPID, log)
	default:
		w.endClaimedDestination(pod, hostPID, log)
	}
}

// endClaimedDestination ends a destination container whose claim is the
// agent's own for it.
func (w *NodeController) endClaimedDestination(pod *corev1.Pod, hostPID int, log logr.Logger) {
	if err := w.writeRestoreResult(pod, hostPID, podcontract.RestoreFailedFile, restoreFailedContents(pod)); err != nil {
		log.Error(err, "Failed to write restore-failed sentinel")
	}
	if err := w.sendSignalFn(log, hostPID, syscall.SIGKILL, "restore ended"); err != nil && !errors.Is(err, syscall.ESRCH) {
		log.Error(err, "Failed to kill the container of an ended restore")
		return
	}
	log.Info("Ended a destination container that will not be restored")
}

// markRestoreFailedOnNode writes restore-failed for a destination container
// with no process to write through, through the node's path of the control
// volume. kubelet names that path after the Pod's UID on the node, which in a
// vCluster differs from this Pod's; the runtime knows it while the container
// exists. Like tellNoRestoreComing, it writes only over no result.
func (w *NodeController) markRestoreFailedOnNode(ctx context.Context, pod *corev1.Pod, destination, containerID string, log logr.Logger) {
	podUID := string(pod.UID)
	if nodeUID, err := w.runtime.ResolveContainerPodUID(ctx, containerID); err == nil {
		podUID = nodeUID
	} else {
		log.V(1).Info("Cannot read the Pod's UID on the node; using its own", "error", err.Error())
	}
	told, err := holdsRestoreResult(func(name string) ([]byte, error) { return w.podVolumes.Read(podUID, destination, name) })
	if err == nil && !told {
		err = w.podVolumes.Write(ctx, podUID, destination, podcontract.RestoreFailedFile, restoreFailedContents(pod))
	}
	if err != nil {
		log.Error(err, "Failed to write restore-failed sentinel through the node's path")
	}
}

// endableDestinations names the containers of the Pod that a restore the
// agent ends was going to restore into. When its annotations do not say, they
// are the containers that carry a destination's control mount.
func (w *NodeController) endableDestinations(ctx context.Context, pod *corev1.Pod) []string {
	named, err := w.RestoreDestinations(ctx, pod)
	var destinations []string
	for _, container := range pod.Spec.Containers {
		if err == nil && slices.Contains(named, container.Name) ||
			err != nil && slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool {
				return mount.Name == podcontract.SnapshotControlVolumeName &&
					mount.MountPath == podcontract.SnapshotControlMountPath &&
					mount.SubPath == container.Name
			}) {
			destinations = append(destinations, container.Name)
		}
	}
	return destinations
}

// endRestoreAfterSnapshotWait ends a restore-from-map restore whose snapshot
// is still not ready to restore config.restore.snapshotWaitSeconds after its
// first destination container started. Until then it schedules a pass for that
// moment. It reports whether it ended the restore, and if so whether the Pod
// needs another pass.
func (w *NodeController) endRestoreAfterSnapshotWait(ctx context.Context, pod *corev1.Pod, pending *restorePendingError) (ended, requeue bool) {
	wait := w.config.Restore.SnapshotWait()
	if !usesRestoreClaim(pod) || wait <= 0 || !waitsForSnapshot(pending.reason) {
		return false, false
	}
	destinations := w.endableDestinations(ctx, pod)
	started := snapshotWaitStart(pod, destinations)
	if started.IsZero() {
		// Nothing waits yet; the first destination's start requeues the Pod.
		return false, false
	}
	if remaining := started.Add(wait).Sub(w.nowFn()); remaining > 0 {
		w.restoreQueue.AddAfter(client.ObjectKeyFromObject(pod), remaining)
		return false, false
	}
	w.log.Info("Ending restore; its snapshot is not ready to restore",
		"pod", client.ObjectKeyFromObject(pod).String(),
		"snapshot_wait", wait.String(),
		"reason", pending.reason,
		"message", pending.message,
	)
	message := fmt.Sprintf("Stopped waiting for the snapshot after %ds (config.restore.snapshotWaitSeconds): %s; the destination containers start without a restore",
		int64(wait/time.Second), pending.message)
	return true, w.endRestore(ctx, pod, destinations, podcontract.RestoreReasonSnapshotNotReady, message)
}

// snapshotWaitStart is when a restore Pod started waiting for its snapshot:
// when its first destination container started, which is also when a
// workload's own wait for the restore starts. It is zero while none has.
func snapshotWaitStart(pod *corev1.Pod, destinations []string) time.Time {
	var first time.Time
	consider := func(startedAt metav1.Time) {
		if !startedAt.IsZero() && (first.IsZero() || startedAt.Time.Before(first)) {
			first = startedAt.Time
		}
	}
	for _, status := range pod.Status.ContainerStatuses {
		if !slices.Contains(destinations, status.Name) {
			continue
		}
		for _, state := range []corev1.ContainerState{status.State, status.LastTerminationState} {
			if state.Running != nil {
				consider(state.Running.StartedAt)
			}
			if state.Terminated != nil {
				consider(state.Terminated.StartedAt)
			}
		}
	}
	return first
}
