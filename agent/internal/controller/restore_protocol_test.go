// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clientgotesting "k8s.io/client-go/testing"

	"github.com/ai-dynamo/snapshot/agent/internal/executor"
	snapshotruntime "github.com/ai-dynamo/snapshot/agent/internal/runtime"
	"github.com/ai-dynamo/snapshot/agent/internal/snapshotstore"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
	"github.com/ai-dynamo/snapshot/api/podcontract"
	snapshotv1alpha1 "github.com/ai-dynamo/snapshot/api/v1alpha1"
)

// The control volume protocol of restore-from-map Pods, where it meets what the
// agent does for every other restore Pod: restoring again, retrying, and
// failing the Pods of older agents.

// restoredHarness is a claimHarness whose restore succeeded in the first
// container, after which another container started in its place.
func restoredHarness(t *testing.T, recorded bool) *claimHarness {
	t.Helper()
	h := newClaimHarness(t)
	h.volume.write("main", podcontract.RestoreClaimFile, claimedBy(podcontract.ControlFileOwnerAgent, testContainerID))
	h.volume.write("main", podcontract.RestoreCompleteFile, "pid=7\n")
	h.pod.Status.Conditions = append(h.pod.Status.Conditions, corev1.PodCondition{
		Type:               corev1.PodConditionType(podcontract.RestoredCondition),
		Status:             corev1.ConditionTrue,
		Reason:             podcontract.RestoreReasonSucceeded,
		LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
	})
	if recorded {
		h.pod.Annotations[podcontract.RestoreContainerIDsAnnotation] = "main=" + testContainerID
	}
	startedAt(h.pod, "main", time.Now())
	h.restart()
	return h
}

// A container that starts again in a restored Pod starts without a restore. It
// is neither restored again nor told that the restore failed, and the Pod still
// reads as restored: whether this agent restored it, or one before v0.4.0,
// which left no RestoreContainerIDsAnnotation.
func TestAContainerThatStartsAgainInARestoredPodIsLeftAlone(t *testing.T) {
	for name, recorded := range map[string]bool{"restored by this agent": true, "restored by an older agent": false} {
		t.Run(name, func(t *testing.T) {
			h := restoredHarness(t, recorded)

			processQueuedRestorePod(t, h.w, h.pod)
			processQueuedRestorePod(t, h.w, h.pod)

			condition := liveRestoredCondition(t, h.w, h.pod)
			require.NotNil(t, condition)
			assert.Equal(t, podcontract.RestoreReasonSucceeded, condition.Reason)
			assert.Empty(t, h.volume.kills())
			assert.False(t, h.volume.holds("main", podcontract.RestoreFailedFile))
			assertNoPodStatusWrite(t, h.w)
		})
	}
}

// The same holds after a restore that failed: the container that starts again
// finds restore-failed and starts without a restore. The restore does not go
// back in progress, whether this agent or one before it recorded the failure.
func TestAContainerThatStartsAgainAfterAFailedRestoreIsLeftAlone(t *testing.T) {
	for name, handled := range map[string]bool{"failed under this agent": true, "failed under an earlier agent": false} {
		t.Run(name, func(t *testing.T) {
			h := newClaimHarness(t) // which expects no restore
			h.volume.write("main", podcontract.RestoreClaimFile, claimedBy(podcontract.ControlFileOwnerAgent, testContainerID))
			h.volume.write("main", podcontract.RestoreFailedFile, string(podcontract.FormatAgentRestoreFailed()))
			setRestoredCondition(h.pod, corev1.ConditionFalse, podcontract.RestoreReasonFailed)
			h.pod.Annotations[podcontract.RestoreContainerIDsAnnotation] = "main=" + testContainerID
			if handled {
				h.w.keepRestoreRecord(h.pod, map[string]string{"main": testContainerID})
			}
			h.restart()
			require.Equal(t, []string{"main"}, h.w.restartedDestinations(h.pod), "the container started again after the restore")

			processQueuedRestorePod(t, h.w, h.pod)
			processQueuedRestorePod(t, h.w, h.pod)

			condition := liveRestoredCondition(t, h.w, h.pod)
			require.NotNil(t, condition)
			assert.Equal(t, podcontract.RestoreReasonFailed, condition.Reason)
			assert.Empty(t, h.volume.kills())
			assertNoPodStatusWrite(t, h.w)
		})
	}
}

// assertNoPodStatusWrite asserts that the agent wrote no Pod status, so the
// Restored condition was not even set back in progress for a while. The
// harness's own writes are updates, not patches.
func assertNoPodStatusWrite(t *testing.T, w *NodeController) {
	t.Helper()
	for _, action := range w.clientset.(*fake.Clientset).Actions() {
		if patch, ok := action.(clientgotesting.PatchAction); ok && patch.GetSubresource() == "status" {
			t.Errorf("the agent wrote the Pod status: %s", patch.GetPatch())
		}
	}
}

// restore-failed next to restore-complete, as after a post-restore action that
// failed, is a failure for every later pass.
func TestRestoreFailedOutweighsRestoreComplete(t *testing.T) {
	h := newClaimHarness(t)
	h.recovering()
	h.volume.write("main", podcontract.RestoreClaimFile, claimedBy(podcontract.ControlFileOwnerAgent, testContainerID))
	h.volume.write("main", podcontract.RestoreCompleteFile, "pid=7\n")
	h.volume.write("main", podcontract.RestoreFailedFile, string(podcontract.FormatAgentRestoreFailed()))

	processQueuedRestorePod(t, h.w, h.pod)

	condition := appliedRestoredCondition(t, h.w)
	assert.Equal(t, podcontract.RestoreReasonFailed, condition.Reason)
	assert.Contains(t, condition.Message, "already holds restore-failed from the agent")
	assert.Empty(t, h.volume.kills())
}

// A failed restore whose container is gone, as after the CustomStorage abort
// stopped it, still tells the next container, through the node's path. A
// result that is there already stays.
func TestAFailedRestoreWithoutItsContainerIsMarkedOnTheNode(t *testing.T) {
	agents := string(podcontract.FormatAgentRestoreFailed())
	for name, tc := range map[string]struct {
		during     func(*controlVolume)
		wantFailed string
	}{
		"no result":            {during: func(*controlVolume) {}, wantFailed: agents},
		"the workload's":       {during: func(v *controlVolume) { v.write("main", podcontract.RestoreFailedFile, workloadGaveUp) }, wantFailed: workloadGaveUp},
		"a restore that ended": {during: func(v *controlVolume) { v.write("main", podcontract.RestoreCompleteFile, "pid=7\n") }},
	} {
		t.Run(name, func(t *testing.T) {
			h := newClaimHarness(t)
			h.w.restoreFn = func(context.Context, snapshotruntime.Runtime, logr.Logger, executor.RestoreRequest, executor.RestoreMounter) (executor.RestoreResult, error) {
				delete(h.rt.pids, testContainerID)
				tc.during(h.volume)
				return executor.RestoreResult{}, errors.New("CRIU restore failed")
			}

			processQueuedRestorePod(t, h.w, h.pod)

			condition := appliedRestoredCondition(t, h.w)
			assert.Equal(t, podcontract.RestoreReasonFailed, condition.Reason)
			assert.Contains(t, condition.Message, "CRIU restore failed")
			assert.Equal(t, tc.wantFailed, h.volume.read("main", podcontract.RestoreFailedFile))
			assert.Empty(t, h.volume.kills())
		})
	}
}

// A failed restore in the container that the agent claimed ends it, and every
// failure of the restore names the agent.
func TestAFailedRestoreEndsTheClaimedContainer(t *testing.T) {
	for name, fail := range map[string]func(*claimHarness){
		"the restore fails": func(*claimHarness) {},
		"the restore panics": func(h *claimHarness) {
			h.w.restoreFn = func(context.Context, snapshotruntime.Runtime, logr.Logger, executor.RestoreRequest, executor.RestoreMounter) (executor.RestoreResult, error) {
				panic("restore failed")
			}
		},
		// The volume fills up during the restore: the claim still allows the
		// kill, although neither file can be written.
		"restore-complete cannot be written": func(h *claimHarness) {
			h.restoreInto(100, func() { h.volume.writeErr = errors.New("restore failed") })
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newClaimHarness(t)
			h.w.restoreFn = func(context.Context, snapshotruntime.Runtime, logr.Logger, executor.RestoreRequest, executor.RestoreMounter) (executor.RestoreResult, error) {
				return executor.RestoreResult{}, errors.New("restore failed")
			}
			fail(h)

			processQueuedRestorePod(t, h.w, h.pod)

			condition := appliedRestoredCondition(t, h.w)
			assert.Equal(t, podcontract.RestoreReasonFailed, condition.Reason)
			assert.Contains(t, condition.Message, "restore failed")
			assert.Equal(t, []string{"main"}, h.volume.kills())
			if h.volume.writeErr == nil {
				assert.Equal(t, string(podcontract.FormatAgentRestoreFailed()), h.volume.read("main", podcontract.RestoreFailedFile))
			}
		})
	}
}

// A panic before the claim ends the container the way any other end does:
// claimed first, and left alone when its workload was faster.
func TestAPanicBeforeTheClaimClaimsBeforeItEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		claim     string
		wantKills []string
	}{
		"unclaimed":               {wantKills: []string{"main"}},
		"claimed by its workload": {claim: claimedBy(podcontract.ControlFileOwnerWorkload, "")},
	} {
		t.Run(name, func(t *testing.T) {
			h := newClaimHarness(t)
			if tc.claim != "" {
				h.volume.write("main", podcontract.RestoreClaimFile, tc.claim)
			}
			panicked := false
			h.volume.readFn = func(_ string, contents []byte) ([]byte, error) {
				if !panicked {
					panicked = true
					panic("read the control directory")
				}
				return contents, nil
			}

			processQueuedRestorePod(t, h.w, h.pod)

			assert.Equal(t, podcontract.RestoreReasonFailed, appliedRestoredCondition(t, h.w).Reason)
			assert.Equal(t, tc.wantKills, h.volume.kills())
		})
	}
}

// A control directory that cannot be read is neither a missing result nor a
// result: the restore fails, and the container is left alone.
func TestARestoreThatCannotReadTheControlDirectoryLeavesTheContainerAlone(t *testing.T) {
	h := newClaimHarness(t)
	h.volume.readFn = func(string, []byte) ([]byte, error) { return nil, errors.New("control directory gone") }

	processQueuedRestorePod(t, h.w, h.pod)

	condition := appliedRestoredCondition(t, h.w)
	assert.Equal(t, podcontract.RestoreReasonFailed, condition.Reason)
	assert.Contains(t, condition.Message, "check for restore-failed before restoring: control directory gone")
	assert.Empty(t, h.volume.kills())
	assert.False(t, h.volume.holds("main", podcontract.RestoreFailedFile))
	assert.False(t, h.volume.holds("main", podcontract.RestoreClaimFile))
}

// config.restore.timeoutSeconds covers the restore after the claim too.
func TestTheRestoreDeadlineHoldsAfterTheClaim(t *testing.T) {
	h := newClaimHarness(t)
	h.w.config.Restore.TimeoutSeconds = 1
	h.w.restoreFn = func(ctx context.Context, _ snapshotruntime.Runtime, _ logr.Logger, _ executor.RestoreRequest, _ executor.RestoreMounter) (executor.RestoreResult, error) {
		<-ctx.Done()
		return executor.RestoreResult{}, ctx.Err()
	}

	processQueuedRestorePod(t, h.w, h.pod)

	assert.Contains(t, appliedRestoredCondition(t, h.w).Message, context.DeadlineExceeded.Error())
	assert.Equal(t, []string{"main"}, h.volume.kills())
}

// An agent that is stopping claims nothing, so the next one can still restore.
func TestAStoppingAgentDoesNotClaim(t *testing.T) {
	h := newClaimHarness(t)
	ctx, stop := context.WithCancel(t.Context())
	stop()

	err := h.w.runRestore(ctx, h.pod, &restorePlan{artifact: &restoreArtifact{}}, "main", testContainerID, time.Now(), false)

	require.ErrorIs(t, err, errRestoreInterrupted)
	assert.False(t, h.volume.holds("main", podcontract.RestoreClaimFile))
	assert.False(t, h.volume.holds("main", podcontract.RestoreFailedFile))
}

// A failed restore of any other Pod still reports in the container's own
// status directory, in the words it always used, and claims nothing.
func TestOtherRestorePodsDoNotUseTheControlVolume(t *testing.T) {
	pod := restorePod(map[string]string{podcontract.RestoreFromAnnotation: "snapshot-a"})
	snapshot, content := readySnapshotObjects()
	w := makeTestController(t, pod, snapshot, content)
	writeContentArtifact(t, w, content)
	w.runtime = runtimeWithPIDs(map[string]int{testContainerID: 100})
	volume := newControlVolume(map[int]string{100: "main"})
	w.controlFiles = volume
	written := map[string]string{}
	w.writeRestoreSentinelFn = func(_ int, name string, contents []byte) error {
		written[name] = string(contents)
		return nil
	}
	w.restoreFn = func(_ context.Context, _ snapshotruntime.Runtime, _ logr.Logger, req executor.RestoreRequest, _ executor.RestoreMounter) (executor.RestoreResult, error) {
		assert.False(t, req.WithoutProxy)
		assert.False(t, req.WithoutRefreshEnvironment)
		return executor.RestoreResult{}, errors.New("restore failed")
	}

	processQueuedRestorePod(t, w, pod)

	assert.Equal(t, map[string]string{podcontract.RestoreFailedFile: "failed\n"}, written)
	assert.Empty(t, volume.files)
}

// Nor are their containers ended by a preflight that plans no restore: they
// wait for a late PodSnapshot without a limit, and a refusal keeps them, for a
// skip request or a cold start.
func TestOtherRestorePodsKeepTheirContainersWithoutARestore(t *testing.T) {
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		objects    func() []runtime.Object
		wantReason string
	}{
		"the PodSnapshot does not appear": {
			objects:    func() []runtime.Object { return nil },
			wantReason: podcontract.RestoreReasonSnapshotPending,
		},
		"the node cannot run it": {
			objects: func() []runtime.Object {
				snapshot, content := readySnapshotObjects()
				return []runtime.Object{snapshot, content}
			},
			wantReason: podcontract.RestoreReasonIncompatible,
		},
		"the PodSnapshot failed": {
			objects: func() []runtime.Object {
				snapshot, content := readySnapshotObjects()
				snapshot.Status.Conditions = failedPodSnapshot
				return []runtime.Object{snapshot, content}
			},
			wantReason: podcontract.RestoreReasonFailed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			pod := restorePod(map[string]string{podcontract.RestoreFromAnnotation: "snapshot-a"})
			startedAt(pod, "main", started)
			w := makeTestController(t, pod, tc.objects()...)
			writeTestArtifact(t, w.config.Storage.BasePath, "content-uid", &types.CheckpointManifest{
				Artifact: types.ArtifactManifest{ContentUID: "content-uid", ContainerName: "main"},
			})
			w.nowFn = func() time.Time { return started.Add(time.Hour) }
			w.compatibility.compare = refuseAll
			w.runtime = runtimeWithPIDs(map[string]int{testContainerID: 100})
			volume := newControlVolume(map[int]string{100: "main"})
			volume.install(t, w)
			w.restoreFn = noRestoreExpected(t)

			processQueuedRestorePod(t, w, pod)

			assert.Equal(t, tc.wantReason, appliedRestoredCondition(t, w).Reason)
			assert.Empty(t, volume.kills())
			assert.Empty(t, volume.files)
		})
	}
}

// restore-failed is never written over a result: not by an agent that found
// none a moment before either.
func TestTellingThatNoRestoreIsComingKeepsAResult(t *testing.T) {
	for _, file := range []string{podcontract.RestoreCompleteFile, podcontract.RestoreFailedFile} {
		h := newClaimHarness(t)
		h.volume.write("main", file, "as it was\n")

		h.w.tellNoRestoreComing(h.pod, 100, h.w.log)

		assert.Equal(t, "as it was\n", h.volume.read("main", file))
		assert.Len(t, h.volume.files["main"], 1)
	}
}

var failedPodSnapshot = []metav1.Condition{{
	Type: snapshotv1alpha1.PodSnapshotConditionFailed, Status: metav1.ConditionTrue, Message: "dump failed",
}}

// Whatever keeps the preflight from planning a restore ends the containers
// under its own reason.
func TestAPreflightThatRefusesEndsTheContainersUnderItsOwnReason(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate      func(*NodeController, *fanInSources)
		wantReason  string
		wantMessage string
	}{
		"a member of a pod group": {
			mutate: func(_ *NodeController, s *fanInSources) {
				s.decodeSnapshot.Spec.PodGroup = &snapshotv1alpha1.PodGroupSnapshotMembership{Name: "group-content", MemberID: "0"}
			},
			wantReason:  podcontract.RestoreReasonIncompatible,
			wantMessage: "Member 0 of PodGroupSnapshotContent group-content restores only with its group",
		},
		"a store this node cannot use": {
			mutate: func(w *NodeController, s *fanInSources) {
				s.decodeContent.Spec.Storage = &snapshotv1alpha1.CheckpointStorageBinding{StoreID: testStoreID}
				w.storage.resolveStoreFn = storeUnavailable
			},
			wantReason:  snapshotstore.ReasonStoreUnavailable,
			wantMessage: `SnapshotStore "gold" does not exist`,
		},
		"a failed PodSnapshot": {
			mutate: func(_ *NodeController, s *fanInSources) {
				s.decodeSnapshot.Status.Conditions = failedPodSnapshot
			},
			wantReason:  podcontract.RestoreReasonFailed,
			wantMessage: "dump failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			pod := fanInRestorePod()
			sources := readyFanInSources()
			probe := &NodeController{}
			tc.mutate(probe, sources)
			w := makeFanInController(t, pod, sources)
			w.storage.resolveStoreFn = probe.storage.resolveStoreFn
			volume := installFanInVolume(t, w)
			w.restoreFn = noRestoreExpected(t)

			processQueuedRestorePod(t, w, pod)

			condition := appliedRestoredCondition(t, w)
			assert.Equal(t, tc.wantReason, condition.Reason)
			assert.Contains(t, condition.Message, tc.wantMessage)
			assert.ElementsMatch(t, []string{"prefill", "decode"}, volume.kills())
		})
	}
}

// A skip request opens a refused restore again for other Pods. Here the
// refusal ended the containers, which run without a restore by now.
func TestASkipRequestDoesNotReopenARefusedRestoreFromMap(t *testing.T) {
	h := newClaimHarness(t)
	h.w.compatibility.compare = refuseAll
	processQueuedRestorePod(t, h.w, h.pod)
	require.Equal(t, []string{"main"}, h.volume.kills())
	h.pod.Annotations[podcontract.SkipCompatCheckAnnotation] = "true"
	h.pod.Status.Conditions = append(h.pod.Status.Conditions, appliedRestoredCondition(t, h.w))
	h.restart()

	processQueuedRestorePod(t, h.w, h.pod)

	assert.Equal(t, podcontract.RestoreReasonIncompatible, appliedRestoredCondition(t, h.w).Reason)
	assert.Equal(t, []string{"main"}, h.volume.kills())
}

// A skip request that comes while the outcome still waits to be written does
// not drop it.
func TestASkipRequestKeepsTheOutcomeOfARestoreFromMap(t *testing.T) {
	h := newClaimHarness(t)
	h.w.compatibility.compare = refuseAll
	failFirstStatusWrite(h.w)
	processQueuedRestorePod(t, h.w, h.pod)
	require.Len(t, syncMapKeys(&h.w.restoreCompletions), 1, "the outcome was recorded")
	h.pod.Annotations[podcontract.SkipCompatCheckAnnotation] = "true"
	h.restart()

	processQueuedRestorePod(t, h.w, h.pod)

	assert.Equal(t, podcontract.RestoreReasonIncompatible, liveRestoredCondition(t, h.w, h.pod).Reason)
	assert.Equal(t, []string{"main"}, h.volume.kills())
}

// lateDecode is a refused fan-in restore whose decode container has not
// started, after the pass that ended prefill.
func lateDecode(t *testing.T, before func(*NodeController)) (w *NodeController, volume *controlVolume, started *corev1.Pod) {
	t.Helper()
	pod := fanInRestorePod()
	running := pod.Status.ContainerStatuses[1]
	pod.Status.ContainerStatuses[1] = corev1.ContainerStatus{
		Name:  "decode",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
	}
	w = makeFanInController(t, pod, readyFanInSources())
	volume = installFanInVolume(t, w)
	w.compatibility.compare = refuseAll
	w.restoreFn = noRestoreExpected(t)
	before(w)
	processQueuedRestorePod(t, w, pod)
	require.Equal(t, []string{"prefill"}, volume.kills())
	started = pod.DeepCopy()
	started.Status.ContainerStatuses[1] = running
	return w, volume, started
}

// A destination that starts while the outcome still waits to be written is
// ended by the pass that writes it.
func TestADestinationThatStartsLateIsEndedWithTheRetriedOutcome(t *testing.T) {
	w, volume, started := lateDecode(t, failFirstStatusWrite)
	require.Len(t, syncMapKeys(&w.restoreCompletions), 1, "the outcome was recorded")

	processQueuedRestorePod(t, w, started)

	assert.Equal(t, []string{"prefill", "decode"}, volume.kills())
	assert.Equal(t, podcontract.RestoreReasonIncompatible, liveRestoredCondition(t, w, started).Reason)
	assert.Empty(t, syncMapKeys(&w.endingRestores))
}

// A deleted Pod leaves nothing to end.
func TestADeletedPodIsNoLongerEnded(t *testing.T) {
	w, _, started := lateDecode(t, func(*NodeController) {})
	require.Len(t, syncMapKeys(&w.endingRestores), 1)

	w.forgetRestorePod(started)

	assert.Empty(t, syncMapKeys(&w.endingRestores))
}

// A destination that ran and stopped has no process to end. Its next container
// finds restore-failed.
func TestAStoppedDestinationIsMarkedForItsNextContainer(t *testing.T) {
	pod := fanInRestorePod()
	pod.Status.ContainerStatuses[1].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ContainerID: "containerd://decode-id"}}
	w := makeFanInController(t, pod, readyFanInSources())
	volume := installFanInVolume(t, w)
	w.compatibility.compare = refuseAll
	w.restoreFn = noRestoreExpected(t)

	processQueuedRestorePod(t, w, pod)

	assert.Equal(t, []string{"prefill"}, volume.kills())
	assert.Equal(t, string(podcontract.FormatAgentRestoreFailed()), volume.read("decode", podcontract.RestoreFailedFile))
	assert.False(t, volume.holds("decode", podcontract.RestoreClaimFile))
	assert.Empty(t, syncMapKeys(&w.endingRestores))
}
