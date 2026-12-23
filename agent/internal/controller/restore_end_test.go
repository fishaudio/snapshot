// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"syscall"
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
	"k8s.io/client-go/util/workqueue"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ai-dynamo/snapshot/agent/internal/executor"
	snapshotruntime "github.com/ai-dynamo/snapshot/agent/internal/runtime"
	"github.com/ai-dynamo/snapshot/api/compat"
	"github.com/ai-dynamo/snapshot/api/podcontract"
	snapshotv1alpha1 "github.com/ai-dynamo/snapshot/api/v1alpha1"
)

// controlVolume stands in for a restore Pod's snapshot-control emptyDir: one
// directory per container, which outlives the container's restarts. It is the
// agent's controlFiles, and through onNode its podVolumes. It also records
// whose container the agent killed.
type controlVolume struct {
	mu     sync.Mutex
	pids   map[int]string
	files  map[string]map[string][]byte
	killed []string
	// createErr and writeErr fail every such call, as a full or read-only
	// volume does. readFn, when set, can replace what a read returns.
	createErr, writeErr error
	readFn              func(name string, contents []byte) ([]byte, error)
}

func newControlVolume(pids map[int]string) *controlVolume {
	return &controlVolume{pids: pids, files: map[string]map[string][]byte{}}
}

// install points the controller's control file and signal operations at v. On
// every kill it checks that the claim was the agent's, for the container the
// killed process runs in: nothing else may ever be killed.
func (v *controlVolume) install(t *testing.T, w *NodeController) {
	t.Helper()
	w.controlFiles = v
	w.podVolumes = controlVolumeOnNode{controlVolume: v}
	w.writeRestoreSentinelFn = func(_ int, name string, _ []byte) error {
		t.Errorf("wrote %s into the container's status directory", name)
		return nil
	}
	w.restoreSentinelExistsFn = func(_ int, name string) (bool, error) {
		t.Errorf("looked for %s in the container's status directory", name)
		return false, nil
	}
	w.sendSignalFn = func(_ logr.Logger, pid int, signal syscall.Signal, _ string) error {
		v.mu.Lock()
		defer v.mu.Unlock()
		assert.Equal(t, syscall.SIGKILL, signal)
		claim, err := podcontract.ParseRestoreClaim(v.files[v.pids[pid]][podcontract.RestoreClaimFile])
		require.NoError(t, err, "killed %s, which holds no restore claim", v.pids[pid])
		rt := w.runtime.(*containerPIDRuntime)
		assert.Equal(t, pid, rt.pids[claim.ContainerID], "killed %s, whose claim is for %q", v.pids[pid], claim.ContainerID)
		assert.Equal(t, podcontract.ControlFileOwnerAgent, claim.Owner, "killed %s, which its workload claimed", v.pids[pid])
		v.killed = append(v.killed, v.pids[pid])
		return nil
	}
}

func (v *controlVolume) Read(pid int, name string) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	container, ok := v.pids[pid]
	if !ok {
		return nil, fmt.Errorf("no process %d", pid)
	}
	contents := slices.Clone(v.files[container][name])
	if v.readFn != nil {
		return v.readFn(name, contents)
	}
	return contents, nil
}

func (v *controlVolume) Write(pid int, name string, contents []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	container, ok := v.pids[pid]
	if !ok {
		return fmt.Errorf("no process %d", pid)
	}
	if v.writeErr != nil {
		return v.writeErr
	}
	v.put(container, name, contents)
	return nil
}

func (v *controlVolume) Create(pid int, name string, contents []byte) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	container, ok := v.pids[pid]
	if !ok {
		return false, fmt.Errorf("no process %d", pid)
	}
	if v.createErr != nil {
		return false, v.createErr
	}
	if _, exists := v.files[container][name]; exists {
		return false, nil
	}
	v.put(container, name, contents)
	return true, nil
}

// controlVolumeOnNode is the volume through the node's path of it, which
// needs no process in the container.
type controlVolumeOnNode struct {
	snapshotruntime.PodControlVolumes
	*controlVolume
}

func (v controlVolumeOnNode) Read(podUID, container, name string) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if podUID != nodePodUID {
		return nil, fmt.Errorf("no Pod %s on the node", podUID)
	}
	return slices.Clone(v.files[container][name]), nil
}

func (v controlVolumeOnNode) Write(_ context.Context, podUID, container, name string, contents []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if podUID != nodePodUID {
		return fmt.Errorf("no Pod %s on the node", podUID)
	}
	v.put(container, name, contents)
	return nil
}

// nodePodUID is the restore Pod's UID on the node, which is not the Pod's own
// in a vCluster tenant.
const nodePodUID = "node-pod-uid"

// runtimeWithPIDs is a runtime whose containers run as pids.
func runtimeWithPIDs(pids map[string]int) *containerPIDRuntime {
	return &containerPIDRuntime{fakeRuntime: &fakeRuntime{podUID: nodePodUID}, pids: pids}
}

// mapRestorePod is a restore-from-map Pod with one destination, main, which
// restores from snapshot-a.
func mapRestorePod() *corev1.Pod {
	pod, err := podcontract.Build(restorePod(nil), podcontract.Request{SnapshotMappings: []podcontract.SnapshotMapping{
		{Destination: "main", SnapshotName: "snapshot-a"},
	}}, podcontract.Options{})
	if err != nil {
		panic(err)
	}
	return pod
}

// start records a new process of container, as after a restart.
func (v *controlVolume) start(pid int, container string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.pids[pid] = container
}

// put stores a file; the caller holds v.mu.
func (v *controlVolume) put(container, name string, contents []byte) {
	if v.files[container] == nil {
		v.files[container] = map[string][]byte{}
	}
	v.files[container][name] = slices.Clone(contents)
}

// write stores a file as the container's own workload would.
func (v *controlVolume) write(container, name string, contents ...string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.put(container, name, []byte(strings.Join(contents, "")))
}

func (v *controlVolume) holds(container, name string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, exists := v.files[container][name]
	return exists
}

func (v *controlVolume) read(container, name string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return string(v.files[container][name])
}

func (v *controlVolume) kills() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.killed)
}

// appliedRestoredCondition reads the condition off the last status apply.
func appliedRestoredCondition(t *testing.T, w *NodeController) corev1.PodCondition {
	t.Helper()
	var applied struct {
		Status struct {
			Conditions []corev1.PodCondition `json:"conditions"`
		} `json:"status"`
	}
	require.NoError(t, json.Unmarshal(lastPodStatusApply(t, w).GetPatch(), &applied))
	require.Len(t, applied.Status.Conditions, 1)
	return applied.Status.Conditions[0]
}

// useClock drives the restore queue's delays and the controller's clock from
// clock.
func useClock(t *testing.T, w *NodeController, clock *clocktesting.FakeClock) {
	t.Helper()
	w.restoreQueue.ShutDown()
	w.restoreQueue = workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[client.ObjectKey](),
		workqueue.TypedRateLimitingQueueConfig[client.ObjectKey]{Clock: clock})
	t.Cleanup(w.restoreQueue.ShutDown)
	w.nowFn = clock.Now
}

func startedAt(pod *corev1.Pod, container string, at time.Time) {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == container {
			pod.Status.ContainerStatuses[i].State = corev1.ContainerState{
				Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(at)},
			}
		}
	}
}

// failFirstStatusWrite makes the controller's first Pod status write fail.
func failFirstStatusWrite(w *NodeController) {
	failed := false
	w.clientset.(*fake.Clientset).PrependReactor("patch", "pods", func(action clientgotesting.Action) (bool, runtime.Object, error) {
		if action.(clientgotesting.PatchAction).GetSubresource() != "status" || failed {
			return false, nil, nil
		}
		failed = true
		return true, nil, errors.New("status write failed")
	})
}

// A restore the preflight gate refuses ends every destination container like a
// failed restore, so each starts without a restore at once. The sidecar that
// was never a destination is left alone, and the condition keeps its reason
// and message.
func TestPreflightRefusalEndsEveryDestination(t *testing.T) {
	pod := fanInRestorePod()
	sources := readyFanInSources()
	w := makeFanInController(t, pod, sources)
	volume := installFanInVolume(t, w)
	w.compatibility.compare = func(_ compat.Gate, _, target compat.Environment) []compat.Mismatch {
		if target.Image == "worker:decode" {
			return []compat.Mismatch{{Check: "cpu-arch", Source: "amd64", Target: "arm64"}}
		}
		return nil
	}
	w.restoreFn = noRestoreExpected(t)

	requeue := w.reconcileRestorePod(context.Background(), pod)

	assert.False(t, requeue)
	assert.ElementsMatch(t, []string{"prefill", "decode"}, volume.kills())
	assert.True(t, volume.holds("prefill", podcontract.RestoreFailedFile))
	assert.True(t, volume.holds("decode", podcontract.RestoreFailedFile))
	assert.False(t, volume.holds("router", podcontract.RestoreFailedFile))
	condition := appliedRestoredCondition(t, w)
	assert.Equal(t, podcontract.RestoreReasonIncompatible, condition.Reason)
	assert.Equal(t, "Refused restore; this node cannot run the checkpoint: "+
		"PodSnapshot snap-decode (decode): cpu-arch: source amd64, target arm64", condition.Message)
}

// The wait for a PodSnapshot that does not appear ends
// config.restore.snapshotWaitSeconds after the destination container started,
// in a pass due at that moment rather than at the next resync.
func TestSnapshotWaitEndsTheRestoreWhenTheSnapshotDoesNotAppear(t *testing.T) {
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	pod := mapRestorePod()
	startedAt(pod, "main", started)
	w := makeTestController(t, pod) // the PodSnapshot does not exist
	clock := clocktesting.NewFakeClock(started.Add(45 * time.Second))
	useClock(t, w, clock)
	w.runtime = runtimeWithPIDs(map[string]int{testContainerID: 100})
	volume := newControlVolume(map[int]string{100: "main"})
	volume.install(t, w)
	w.restoreFn = noRestoreExpected(t)

	processQueuedRestorePod(t, w, pod)

	assert.Equal(t, podcontract.RestoreReasonSnapshotPending, appliedRestoredCondition(t, w).Reason)
	assert.Empty(t, volume.kills(), "the wait has 15s left")
	clock.Step(15 * time.Second)
	require.Eventually(t, func() bool { return w.restoreQueue.Len() == 1 }, time.Second, time.Millisecond,
		"no pass is due when the wait runs out")
	item, shutdown := w.restoreQueue.Get()
	require.False(t, shutdown)
	w.processRestoreQueueItem(context.Background(), item)

	condition := appliedRestoredCondition(t, w)
	assert.Equal(t, podcontract.RestoreReasonSnapshotNotReady, condition.Reason)
	assert.Equal(t, "Stopped waiting for the snapshot after 60s (config.restore.snapshotWaitSeconds): "+
		"PodSnapshot snapshot-a (main): Waiting for PodSnapshot inference/snapshot-a; the destination containers start without a restore", condition.Message)
	assert.Equal(t, []string{"main"}, volume.kills())
	assert.True(t, volume.holds("main", podcontract.RestoreFailedFile))
	assert.True(t, w.restoreHandled(pod))
}

// Every way of the snapshot not being ready to restore counts against the wait,
// and the end reaches every destination of a restore-from-map Pod.
func TestSnapshotWaitCoversEveryWayTheSnapshotIsNotReady(t *testing.T) {
	for name, mutate := range map[string]func(*fanInSources){
		"PodSnapshot not created": func(s *fanInSources) { s.decodeSnapshot, s.decodeContent = nil, nil },
		"PodSnapshot not Ready": func(s *fanInSources) {
			s.decodeSnapshot.Status = snapshotv1alpha1.PodSnapshotStatus{}
			s.decodeContent = nil
		},
		"content not Ready": func(s *fanInSources) { s.decodeContent.Status.Conditions = nil },
		"artifact not published": func(s *fanInSources) {
			s.decodeContent.Spec.Storage = &snapshotv1alpha1.CheckpointStorageBinding{StoreID: testStoreID}
		},
	} {
		t.Run(name, func(t *testing.T) {
			started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
			pod := fanInRestorePod()
			startedAt(pod, "prefill", started)
			startedAt(pod, "decode", started.Add(2*time.Second))
			sources := readyFanInSources()
			mutate(sources)
			w := makeFanInController(t, pod, sources)
			w.config.Restore.SnapshotWaitSeconds = ptr.To(30)
			w.nowFn = func() time.Time { return started.Add(30 * time.Second) }
			volume := installFanInVolume(t, w)
			w.restoreFn = noRestoreExpected(t)

			requeue := w.reconcileRestorePod(context.Background(), pod)

			assert.False(t, requeue)
			condition := appliedRestoredCondition(t, w)
			assert.Equal(t, podcontract.RestoreReasonSnapshotNotReady, condition.Reason)
			assert.Contains(t, condition.Message, "Stopped waiting for the snapshot after 30s (config.restore.snapshotWaitSeconds): PodSnapshot snap-decode (decode): ")
			assert.ElementsMatch(t, []string{"prefill", "decode"}, volume.kills(), "the wait counts from the first destination's start")
		})
	}
}

func TestSnapshotWaitLeavesARestoreWaiting(t *testing.T) {
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		wait   *int
		mutate func(*corev1.Pod)
	}{
		// Zero keeps the unbounded wait of earlier agents.
		"at zero": {
			wait:   ptr.To(0),
			mutate: func(pod *corev1.Pod) { startedAt(pod, "main", started) },
		},
		// The workload's own wait for the restore starts with its container,
		// so the agent's does too: an image pull does not count.
		"before a destination container started": {
			mutate: func(pod *corev1.Pod) {
				pod.Status.ContainerStatuses[0].ContainerID = ""
				pod.Status.ContainerStatuses[0].State = corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"},
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			pod := mapRestorePod()
			tc.mutate(pod)
			w := makeTestController(t, pod)
			w.config.Restore.SnapshotWaitSeconds = tc.wait
			w.nowFn = func() time.Time { return started.Add(time.Hour) }
			volume := newControlVolume(map[int]string{})
			volume.install(t, w)

			requeue := w.reconcileRestorePod(context.Background(), pod)

			assert.True(t, requeue)
			assert.Equal(t, podcontract.RestoreReasonSnapshotPending, appliedRestoredCondition(t, w).Reason)
			assert.Empty(t, volume.kills())
			assert.False(t, volume.holds("main", podcontract.RestoreFailedFile))
		})
	}
}

// The PodSnapshot appears after the agent gave up waiting for it, and the
// destination container has restarted and runs without a restore. Nothing
// restores into it, or kills it again: not the agent that gave up, not one
// that restarted since, and not one whose record of the outcome was lost.
func TestARestoreIsNeverRunAfterTheAgentGaveUp(t *testing.T) {
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	podKey := client.ObjectKey{Namespace: "inference", Name: "restore-worker"}

	// giveUp runs the pass that ends the restore, then restarts the container
	// and creates the PodSnapshot it waited for. It returns the Pod as the
	// next pass reads it.
	giveUp := func(t *testing.T, w *NodeController, volume *controlVolume, pod *corev1.Pod) *corev1.Pod {
		t.Helper()
		w.nowFn = func() time.Time { return started.Add(61 * time.Second) }
		processQueuedRestorePod(t, w, pod)
		require.Equal(t, []string{"main"}, volume.kills(), "the agent did not give up")

		volume.start(200, "main")
		w.runtime.(*containerPIDRuntime).pids["restarted-container"] = 200
		snapshot, content := readySnapshotObjects()
		require.NoError(t, w.client.Create(context.Background(), snapshot))
		require.NoError(t, w.client.Create(context.Background(), content))
		writeTestArtifact(t, w.config.Storage.BasePath, string(content.UID), nil)

		live, err := w.clientset.CoreV1().Pods(podKey.Namespace).Get(context.Background(), podKey.Name, metav1.GetOptions{})
		require.NoError(t, err)
		live.Status.ContainerStatuses[0].ContainerID = "containerd://restarted-container"
		live.Status.ContainerStatuses[0].RestartCount = 1
		startedAt(live, "main", started.Add(62*time.Second))
		return live
	}
	setup := func(t *testing.T) (*NodeController, *controlVolume, *corev1.Pod) {
		t.Helper()
		pod := mapRestorePod()
		startedAt(pod, "main", started)
		w := makeTestController(t, pod)
		w.runtime = runtimeWithPIDs(map[string]int{testContainerID: 100})
		volume := newControlVolume(map[int]string{100: "main"})
		volume.install(t, w)
		w.restoreFn = noRestoreExpected(t)
		return w, volume, pod
	}

	// restart replaces the agent with a new one, which reads pod.
	restart := func(t *testing.T, w *NodeController, volume *controlVolume, pod *corev1.Pod) *NodeController {
		t.Helper()
		restarted := makeTestController(t, pod)
		restarted.config = w.config
		restarted.artifacts = w.artifacts
		restarted.client = w.client
		restarted.runtime = w.runtime
		volume.install(t, restarted)
		restarted.restoreFn = noRestoreExpected(t)
		return restarted
	}

	t.Run("the agent that gave up", func(t *testing.T) {
		w, volume, pod := setup(t)
		live := giveUp(t, w, volume, pod)

		processQueuedRestorePod(t, w, live)

		assert.Equal(t, []string{"main"}, volume.kills())
	})

	t.Run("an agent that restarted since", func(t *testing.T) {
		w, volume, pod := setup(t)
		live := giveUp(t, w, volume, pod)
		require.Equal(t, podcontract.RestoreReasonSnapshotNotReady, restoredPodCondition(live).Reason)
		restarted := restart(t, w, volume, live)

		processQueuedRestorePod(t, restarted, live)

		assert.Equal(t, []string{"main"}, volume.kills())
		assert.True(t, sawEventReason(restarted.clientset.(*fake.Clientset), restoreAlreadyFailedReason))
	})

	// The end's status write failed and its agent stopped, so the next agent
	// decides again and finds the snapshot ready. restore-failed keeps the
	// restore out, and names the agent, so the outcome stays a failure.
	t.Run("an agent that finds no record of the outcome", func(t *testing.T) {
		w, volume, pod := setup(t)
		failFirstStatusWrite(w)
		live := giveUp(t, w, volume, pod)
		require.Nil(t, restoredPodCondition(live), "the outcome was recorded")
		restarted := restart(t, w, volume, live)

		processQueuedRestorePod(t, restarted, live)

		assert.Equal(t, []string{"main"}, volume.kills(), "the container running without a restore was killed again")
		condition := appliedRestoredCondition(t, restarted)
		assert.Equal(t, podcontract.RestoreReasonFailed, condition.Reason)
		assert.Contains(t, condition.Message, "main: destination container already holds restore-failed from the agent")
	})

	// restore-failed also keeps out an agent that finds the restore in progress.
	t.Run("an agent that restarted during the restore", func(t *testing.T) {
		w, volume, pod := setup(t)
		live := giveUp(t, w, volume, pod)
		live.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodConditionType(podcontract.RestoredCondition),
			Status: corev1.ConditionFalse,
			Reason: podcontract.RestoreReasonInProgress,
		}}
		restarted := restart(t, w, volume, live)

		processQueuedRestorePod(t, restarted, live)

		assert.Equal(t, []string{"main"}, volume.kills())
		condition := appliedRestoredCondition(t, restarted)
		assert.Equal(t, podcontract.RestoreReasonFailed, condition.Reason)
		assert.Contains(t, condition.Message, "destination container already holds restore-failed")
	})
}

// A destination whose container had not started when the restore ended is
// ended once it starts, and only once.
func TestADestinationThatStartsLateIsEndedWhenItStarts(t *testing.T) {
	pod := fanInRestorePod()
	pod.Status.ContainerStatuses[1] = corev1.ContainerStatus{
		Name:  "decode",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
	}
	sources := readyFanInSources()
	w := makeFanInController(t, pod, sources)
	rt := runtimeWithPIDs(map[string]int{"prefill-id": 100, "router-id": 300})
	w.runtime = rt
	volume := newControlVolume(map[int]string{100: "prefill", 300: "router"})
	volume.install(t, w)
	w.compatibility.compare = refuseAll
	w.restoreFn = noRestoreExpected(t)

	processQueuedRestorePod(t, w, pod)

	assert.Equal(t, []string{"prefill"}, volume.kills())
	assert.Equal(t, podcontract.RestoreReasonIncompatible, appliedRestoredCondition(t, w).Reason)

	started := pod.DeepCopy()
	started.Status.ContainerStatuses[1] = corev1.ContainerStatus{
		Name:        "decode",
		ContainerID: "containerd://decode-id",
		State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}
	rt.pids["decode-id"] = 200
	volume.start(200, "decode")

	processQueuedRestorePod(t, w, started)
	processQueuedRestorePod(t, w, started)

	assert.Equal(t, []string{"prefill", "decode"}, volume.kills())
	assert.True(t, volume.holds("decode", podcontract.RestoreFailedFile))
	assert.Empty(t, syncMapKeys(&w.endingRestores))
}

func refuseAll(compat.Gate, compat.Environment, compat.Environment) []compat.Mismatch {
	return []compat.Mismatch{{Check: "cpu-arch", Source: "amd64", Target: "arm64"}}
}

func syncMapKeys(m *sync.Map) []any {
	var keys []any
	m.Range(func(key, _ any) bool {
		keys = append(keys, key)
		return true
	})
	return keys
}

// A second end, after the first one's status write failed, leaves alone the
// container that already holds restore-failed and may run without a restore.
func TestEndingADestinationTwiceKillsItOnce(t *testing.T) {
	h := newClaimHarness(t)
	h.w.compatibility.compare = refuseAll
	failFirstStatusWrite(h.w)

	processQueuedRestorePod(t, h.w, h.pod)
	require.False(t, h.w.restoreHandled(h.pod), "the outcome was recorded")
	processQueuedRestorePod(t, h.w, h.pod)

	assert.Equal(t, []string{"main"}, h.volume.kills())
	assert.Equal(t, podcontract.RestoreReasonIncompatible, appliedRestoredCondition(t, h.w).Reason)
}

// A restore that fails after an agent restart ends the destinations that were
// still waiting, and spares the one that restored before the restart.
func TestEndingSparesARestoredDestination(t *testing.T) {
	pod := fanInRestorePod()
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type:   corev1.PodConditionType(podcontract.RestoredCondition),
		Status: corev1.ConditionFalse,
		Reason: podcontract.RestoreReasonInProgress,
	})
	sources := readyFanInSources()
	sources.decodeSnapshot, sources.decodeContent = nil, nil
	w := makeFanInController(t, pod, sources)
	w.runtime = runtimeWithPIDs(map[string]int{"prefill-id": 100, "decode-id": 200})
	volume := newControlVolume(map[int]string{100: "prefill", 200: "decode"})
	volume.install(t, w)
	volume.write("prefill", podcontract.RestoreCompleteFile)
	w.restoreFn = noRestoreExpected(t)

	requeue := w.reconcileRestorePod(context.Background(), pod)

	assert.False(t, requeue)
	condition := appliedRestoredCondition(t, w)
	assert.Equal(t, podcontract.RestoreReasonFailed, condition.Reason)
	assert.Contains(t, condition.Message, "PodSnapshot inference/snap-decode disappeared while restore was in progress")
	assert.Equal(t, []string{"decode"}, volume.kills())
	assert.False(t, volume.holds("prefill", podcontract.RestoreFailedFile))
}

// workloadGaveUp is what a destination container's own command writes into
// restore-failed when it stops waiting and starts without a restore.
const workloadGaveUp = "no restore within the workload's own wait; starting without one\n"

// A destination whose workload gave up waiting, and wrote restore-failed,
// before the agent came to restore it is left alone. That is not a failure of
// the restore, so the outcome has its own reason.
func TestARestoreIsNotRunIntoAContainerItsWorkloadEnded(t *testing.T) {
	pod := mapRestorePod()
	snapshot, content := readySnapshotObjects()
	w := makeTestController(t, pod, snapshot, content)
	writeContentArtifact(t, w, content)
	w.runtime = runtimeWithPIDs(map[string]int{testContainerID: 100})
	volume := newControlVolume(map[int]string{100: "main"})
	volume.install(t, w)
	volume.write("main", podcontract.RestoreFailedFile, workloadGaveUp)
	w.restoreFn = noRestoreExpected(t)

	processQueuedRestorePod(t, w, pod)

	condition := appliedRestoredCondition(t, w)
	assert.Equal(t, corev1.ConditionFalse, condition.Status)
	assert.Equal(t, podcontract.RestoreReasonEndedByWorkload, condition.Reason)
	assert.Equal(t, "Restore from PodSnapshot snapshot-a (main) did not run: the workload of 1 destination container(s) "+
		"started without a restore first: main: destination container already holds restore-failed from its workload: "+
		"it gave up waiting and started without a restore, so it is not restored", condition.Message)
	assert.Empty(t, volume.kills(), "the container runs its workload without a restore")
	assert.Equal(t, workloadGaveUp, volume.read("main", podcontract.RestoreFailedFile), "the workload's marker stays as it wrote it")
	assert.True(t, w.restoreHandled(pod))
	assert.Equal(t, podcontract.RestoreOutcomeFailed, podcontract.ClassifyRestoreOutcome([]corev1.PodCondition{condition}),
		"nothing was restored, and the outcome is terminal")
}

// In a Pod with several destinations, one whose workload started without a
// restore is reported with its cause beside the others.
func TestADestinationWhoseWorkloadEndedItIsReportedBesideTheOthers(t *testing.T) {
	for name, tc := range map[string]struct {
		decode      func(*controlVolume)
		wantReason  string
		wantMessage string
	}{
		"the other one restored": {
			decode:     func(*controlVolume) {},
			wantReason: podcontract.RestoreReasonPartiallySucceeded,
			wantMessage: "Restored 1 of 2 destination containers from PodSnapshots snap-prefill (prefill), snap-decode (decode); " +
				"not restored: prefill: destination container already holds restore-failed from its workload: " +
				"it gave up waiting and started without a restore, so it is not restored",
		},
		"the other one's workload ended it too": {
			decode:     func(v *controlVolume) { v.write("decode", podcontract.RestoreFailedFile, workloadGaveUp) },
			wantReason: podcontract.RestoreReasonEndedByWorkload,
			wantMessage: "Restore from PodSnapshots snap-prefill (prefill), snap-decode (decode) did not run: " +
				"the workload of 2 destination container(s) started without a restore first: " +
				"prefill: destination container already holds restore-failed from its workload: it gave up waiting and started without a restore, so it is not restored; " +
				"decode: destination container already holds restore-failed from its workload: it gave up waiting and started without a restore, so it is not restored",
		},
		// The agent's own marker is a restore it failed or ended before: that
		// stays a failure, and outweighs the workload's.
		"the agent ended the other one before": {
			decode: func(v *controlVolume) {
				v.write("decode", podcontract.RestoreFailedFile, string(podcontract.FormatAgentRestoreFailed()))
			},
			wantReason: podcontract.RestoreReasonFailed,
			wantMessage: "Restore failed for 1 destination container(s) from PodSnapshots snap-prefill (prefill), snap-decode (decode): " +
				"decode: destination container already holds restore-failed from the agent: its restore failed or ended before, so it is not restored again; " +
				"1 destination container(s) started without a restore first: " +
				"prefill: destination container already holds restore-failed from its workload: it gave up waiting and started without a restore, so it is not restored",
		},
	} {
		t.Run(name, func(t *testing.T) {
			pod := fanInRestorePod()
			w := makeFanInController(t, pod, readyFanInSources())
			volume := installFanInVolume(t, w)
			volume.write("prefill", podcontract.RestoreFailedFile, workloadGaveUp)
			tc.decode(volume)
			var mu sync.Mutex
			var restored []string
			w.restoreFn = func(_ context.Context, _ snapshotruntime.Runtime, _ logr.Logger, req executor.RestoreRequest, _ executor.RestoreMounter) (executor.RestoreResult, error) {
				mu.Lock()
				defer mu.Unlock()
				restored = append(restored, req.DestinationContainerName)
				return executor.RestoreResult{PlaceholderHostPID: 200, RestoredPID: 1}, nil
			}

			processQueuedRestorePod(t, w, pod)

			condition := appliedRestoredCondition(t, w)
			assert.Equal(t, tc.wantReason, condition.Reason)
			assert.Equal(t, tc.wantMessage, condition.Message)
			assert.NotContains(t, restored, "prefill")
			assert.Empty(t, volume.kills())
		})
	}
}

// How a pass reads when some destinations' workloads started without a
// restore, beside the other outcomes.
func TestRestoreVerdictWithDestinationsWhoseWorkloadEndedTheRestore(t *testing.T) {
	ended := func(destination string) restoreResult {
		return restoreResult{destination: destination, state: restoreResultDeclined,
			reason: "it started without a restore", declinedReason: podcontract.RestoreReasonEndedByWorkload}
	}
	for name, tc := range map[string]struct {
		results     []restoreResult
		wantReason  string
		wantMessage string
	}{
		"still in progress": {
			results:     []restoreResult{ended("prefill"), {destination: "decode", state: restoreResultPending}},
			wantReason:  podcontract.RestoreReasonInProgress,
			wantMessage: "Restore from PodSnapshot snap remains in progress: 0 succeeded, 0 failed, 1 started without a restore, 1 pending (decode)",
		},
		"beside a refusal": {
			results: []restoreResult{ended("prefill"), {destination: "decode", state: restoreResultIncompatible,
				reason: "gpu-count: source 1, target 0"}},
			wantReason: podcontract.RestoreReasonIncompatible,
			wantMessage: "Refused restore; this node cannot run the checkpoint: decode: gpu-count: source 1, target 0; " +
				"1 destination container(s) started without a restore first: prefill: it started without a restore",
		},
		"beside a failure and a refusal": {
			results: []restoreResult{
				ended("prefill"),
				{destination: "decode", state: restoreResultFailed, reason: "CRIU restore failed: boom"},
				{destination: "aux", state: restoreResultIncompatible, reason: "gpu-count: source 1, target 0"},
			},
			wantReason: podcontract.RestoreReasonFailed,
			wantMessage: "Restore failed for 1 destination container(s) and refused 1 incompatible destination(s) from PodSnapshot snap: " +
				"decode: CRIU restore failed: boom; 1 destination container(s) started without a restore first: prefill: it started without a restore",
		},
	} {
		t.Run(name, func(t *testing.T) {
			verdict := tallyRestoreResults(tc.results).verdict("snap")

			assert.Equal(t, tc.wantReason, verdict.reason)
			assert.Equal(t, tc.wantMessage, verdict.message)
		})
	}
}
