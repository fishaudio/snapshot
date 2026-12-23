// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"

	snapshotruntime "github.com/ai-dynamo/snapshot/agent/internal/runtime"
	"github.com/ai-dynamo/snapshot/api/podcontract"
)

// Claiming a destination container. The destination containers of a
// restore-from-map Pod run their own command, which may stop waiting for the
// restore and start the workload without one. The restore must then stay out
// of that container, or two copies of the workload run in it, on the same
// GPUs. restore-failed cannot settle that alone: the agent reads it only
// before the restore begins.
//
// So the agent and the workload claim the container: whoever first creates
// restore-claim in its control directory, with one exclusive create, owns it.
// Three rules follow, for restore-from-map Pods only:
//
//  1. The agent restores only into a container whose claim this pass created.
//     A claim it finds, even its own for the same container, may belong to a
//     restore that an earlier agent left half done.
//  2. The agent kills a container only when the claim is its own, for that
//     container.
//  3. restore-failed needs no claim. It only says that no restore is coming,
//     and a workload that reads it exits or starts without a restore.
//
// The claim and the results are never removed, so they also keep the restore
// out of the container's later starts.

// usesRestoreClaim reports whether the agent and the destination containers of
// pod decide with restore-claim who starts the workload. The results of its
// restore are then on the control volume, not in the containers' StatusDirPath.
func usesRestoreClaim(pod *corev1.Pod) bool {
	return restoresFromMap(pod)
}

// controlFiles reaches the control directory of a running container through
// the host PID of a process in it. Read returns nil when the file does not
// exist, and Create reports false when it does.
type controlFiles interface {
	Read(hostPID int, name string) ([]byte, error)
	Write(hostPID int, name string, contents []byte) error
	Create(hostPID int, name string, contents []byte) (bool, error)
}

// writeRestoreResult writes restore-complete or restore-failed where the
// destination containers of pod look for it.
func (w *NodeController) writeRestoreResult(pod *corev1.Pod, hostPID int, name string, contents []byte) error {
	if usesRestoreClaim(pod) {
		return w.controlFiles.Write(hostPID, name, contents)
	}
	return w.writeRestoreSentinelFn(hostPID, name, contents)
}

// restoreFailedContents is what the agent writes into restore-failed for pod.
// With a claim it names the agent, so a later pass can tell a restore the
// agent ended from one the workload gave up on.
func restoreFailedContents(pod *corev1.Pod) []byte {
	if usesRestoreClaim(pod) {
		return podcontract.FormatAgentRestoreFailed()
	}
	return restoreFailedSentinelContents
}

// destinationClaim is what the agent found when it claimed a destination
// container.
type destinationClaim struct {
	// ours means the claim is the agent's, for this same container. created
	// means this call created it.
	ours, created bool
	// holder is the claim found when it is not ours, nil without one.
	holder *podcontract.RestoreClaim
	// unreadable says why the claim found could not be read.
	unreadable error
}

// heldByWorkload reports whether the claim is the workload's: one that reads
// owner=workload. Any other claim that is not ours, an unreadable one
// included, is treated like a claim the agent made for an earlier container.
func (c destinationClaim) heldByWorkload() bool {
	return !c.ours && c.holder != nil && c.holder.Owner == podcontract.ControlFileOwnerWorkload
}

// describe says who holds a claim that is not ours.
func (c destinationClaim) describe() string {
	switch {
	case c.unreadable != nil:
		return fmt.Sprintf("holds a restore claim that cannot be read (%v)", c.unreadable)
	case c.holder == nil:
		return "has no restore claim"
	case c.holder.Owner == podcontract.ControlFileOwnerAgent:
		return fmt.Sprintf("was claimed by the agent for an earlier container %s", c.holder.ContainerID)
	default:
		return "was claimed by its workload"
	}
}

// claimDestination claims the destination container with runtime ID
// containerID for the agent, through hostPID, a process in it. It fails only
// when the claim could not be decided, for example because the control
// directory cannot be written to and holds no claim.
func (w *NodeController) claimDestination(hostPID int, containerID string) (destinationClaim, error) {
	created, err := w.controlFiles.Create(hostPID, podcontract.RestoreClaimFile, podcontract.FormatRestoreClaim(podcontract.RestoreClaim{
		Owner:       podcontract.ControlFileOwnerAgent,
		ContainerID: snapshotruntime.StripCRIScheme(containerID),
	}))
	if created {
		if err != nil {
			// Ours, and whole: only the temporary file it was written
			// through is left behind.
			w.log.Error(err, "Claimed a destination container but could not clean up after it", "container_id", containerID)
		}
		return destinationClaim{ours: true, created: true}, nil
	}
	claim := w.findClaim(hostPID, containerID)
	if err != nil && claim.holder == nil {
		return destinationClaim{}, fmt.Errorf("claim the destination container: %w", err)
	}
	if claim.holder == nil && claim.unreadable == nil {
		// Nobody removes a claim, so one that went away was not the agent's.
		claim.unreadable = errors.New("it was removed")
	}
	return claim, nil
}

// A claim is created whole, but one made by a writer that creates the file
// before it writes it can be read empty or cut short for a moment. The agent
// reads such a claim again, up to claimReadAttempts times claimReadInterval
// apart, before it takes it as unreadable.
const (
	claimReadAttempts = 5
	claimReadInterval = 20 * time.Millisecond
)

// findClaim reads the claim in the control directory of the destination
// container with runtime ID containerID, through hostPID, a process in it.
func (w *NodeController) findClaim(hostPID int, containerID string) destinationClaim {
	var parseErr error
	for attempt := range claimReadAttempts {
		if attempt != 0 {
			time.Sleep(claimReadInterval)
		}
		data, err := w.controlFiles.Read(hostPID, podcontract.RestoreClaimFile)
		if err != nil || data == nil {
			// Not a regular file, or no claim at all: reading again does not
			// change that.
			return destinationClaim{unreadable: err}
		}
		var holder podcontract.RestoreClaim
		if holder, parseErr = podcontract.ParseRestoreClaim(data); parseErr == nil {
			return destinationClaim{ours: holder.HeldByAgentFor(snapshotruntime.StripCRIScheme(containerID)), holder: &holder}
		}
	}
	return destinationClaim{unreadable: parseErr}
}

// restoreDeclinedError reports a destination the agent did not restore
// because its workload had already decided to start without a restore. It is
// not a failure of the restore: reason is the outcome's own condition reason.
type restoreDeclinedError struct {
	reason  string
	message string
}

func (e *restoreDeclinedError) Error() string {
	return e.message
}

// claimForRestore decides, before anything touches the destination container
// or its GPUs, whether this pass restores into it. A nil error without
// completed means it does: this call created the claim. completed means an
// earlier pass or agent finished the restore, and only its post-restore action
// can be left. Any error means the container gets no restore; it is ended when
// the claim is the agent's, and otherwise left alone.
func (op *restoreOperation) claimForRestore(ctx context.Context) (completed bool, err error) {
	w := op.controller
	if ctx.Err() != nil {
		// A claim made now would end the container under the next agent.
		return false, errRestoreInterrupted
	}
	hostPID, _, err := w.runtime.ResolveContainer(ctx, op.containerID)
	if err != nil {
		// Without a process in the container there is nothing to claim it
		// through, and nothing to restore into either.
		w.markRestoreFailedOnNode(ctx, op.pod, op.destination, op.containerID, op.log)
		return false, fmt.Errorf("resolve the destination container to claim it: %w", err)
	}

	// The results an earlier restore of the Pod left come first.
	failed, err := w.controlFiles.Read(hostPID, podcontract.RestoreFailedFile)
	if err != nil {
		return false, fmt.Errorf("check for restore-failed before restoring: %w", err)
	}
	if failed != nil {
		return false, op.refuseEnded(failed, w.findClaim(hostPID, op.containerID))
	}
	complete, err := w.controlFiles.Read(hostPID, podcontract.RestoreCompleteFile)
	if err != nil {
		return false, fmt.Errorf("check for restore-complete before restoring: %w", err)
	}
	if complete != nil {
		// restore-complete outlives the container it was written into. Only
		// the agent's own claim on this container says the restore ran here: a
		// later container of the Pod started without a restore.
		claim := w.findClaim(hostPID, op.containerID)
		if !claim.ours {
			return false, fmt.Errorf("destination container %s and already holds restore-complete: "+
				"its restore is used, so it is not restored again", claim.describe())
		}
		op.claimed = true
		return true, nil
	}

	claim, err := w.claimDestination(hostPID, op.containerID)
	switch {
	case err != nil:
		w.tellNoRestoreComing(op.pod, hostPID, op.log)
		return false, err
	case claim.created:
		op.claimed = true
		return false, nil
	case claim.ours:
		// The agent that claimed it stopped before it wrote a result. The
		// container may hold part of a restore, so it is ended, not restored.
		op.claimed = true
		return false, op.failRestore(ctx, errors.New("the agent stopped before the restore it had claimed this container for finished, so it is not restored again"))
	case claim.heldByWorkload():
		op.log.Info("The destination container's workload claimed it first; leaving it to start without a restore")
		return false, &restoreDeclinedError{
			reason:  podcontract.RestoreReasonClaimedByWorkload,
			message: "destination container was claimed by its workload first: it starts without a restore, so it is not restored",
		}
	}
	op.log.Info("Not restoring a destination container whose claim is not this agent's", "claim", claim.describe())
	w.tellNoRestoreComing(op.pod, hostPID, op.log)
	return false, fmt.Errorf("destination container %s: its restore is used, so it is not restored again", claim.describe())
}

// refuseEnded says why a destination container that holds restore-failed is
// not restored: a failed or ended restore of this Pod, or its own workload,
// told it that no restore is coming, and it may be running its workload
// without one by now.
//
// Who wrote restore-failed decides the outcome. The agent's own marker means
// an earlier pass or agent failed or ended this restore, which stays a
// failure. So is a restore the agent had claimed and the workload stopped
// waiting for: it did not finish. Any other marker came from a workload that
// gave up before the agent began: a restoreDeclinedError.
func (op *restoreOperation) refuseEnded(contents []byte, claim destinationClaim) error {
	switch {
	case podcontract.RestoreFailedByAgent(contents):
		return errors.New("destination container already holds restore-failed from the agent: its restore failed or ended before, so it is not restored again")
	case claim.unreadable != nil:
		return fmt.Errorf("destination container already holds restore-failed and a restore claim that cannot be read (%v), so it is not restored again", claim.unreadable)
	case claim.holder != nil && claim.holder.Owner == podcontract.ControlFileOwnerAgent:
		return fmt.Errorf("destination container already holds restore-failed, and the agent had claimed it for container %s: "+
			"the restore it claimed did not finish, so it is not restored again", claim.holder.ContainerID)
	}
	return &restoreDeclinedError{
		reason:  podcontract.RestoreReasonEndedByWorkload,
		message: "destination container already holds restore-failed from its workload: it gave up waiting and started without a restore, so it is not restored",
	}
}

// destinationTold reports whether a destination container's control directory
// holds restore-failed or restore-complete.
func (w *NodeController) destinationTold(hostPID int) (bool, error) {
	return holdsRestoreResult(func(name string) ([]byte, error) { return w.controlFiles.Read(hostPID, name) })
}

func holdsRestoreResult(read func(name string) ([]byte, error)) (bool, error) {
	for _, name := range []string{podcontract.RestoreCompleteFile, podcontract.RestoreFailedFile} {
		if contents, err := read(name); err != nil || contents != nil {
			return contents != nil, err
		}
	}
	return false, nil
}

// tellNoRestoreComing writes restore-failed into a destination container the
// agent leaves alone, so a workload that waits there stops waiting. It writes
// nothing unless it can tell that the container holds no result: one that was
// restored must not read as failed, and the workload's own marker stays.
func (w *NodeController) tellNoRestoreComing(pod *corev1.Pod, hostPID int, log logr.Logger) {
	told, err := w.destinationTold(hostPID)
	if err == nil && !told {
		err = w.writeRestoreResult(pod, hostPID, podcontract.RestoreFailedFile, restoreFailedContents(pod))
	}
	if err != nil {
		log.Error(err, "Failed to write restore-failed sentinel")
	}
}
