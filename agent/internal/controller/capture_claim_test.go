// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"

	"github.com/ai-dynamo/snapshot/agent/internal/pagebroker"
	snapshotv1alpha1 "github.com/ai-dynamo/snapshot/api/v1alpha1"
)

func TestClaimCapturePod(t *testing.T) {
	const pod = ktypes.UID("pod-uid")
	var claims sync.Map

	_, claimed := claimCapturePod(&claims, pod, "content-b")
	require.True(t, claimed)
	_, claimed = claimCapturePod(&claims, pod, "content-b")
	assert.True(t, claimed, "a retry of the checkpoint that has the pod keeps it")
	holder, claimed := claimCapturePod(&claims, pod, "content-a")
	assert.False(t, claimed)
	assert.Equal(t, "content-b", holder)
	_, claimed = claimCapturePod(&claims, "other-pod-uid", "content-c")
	assert.True(t, claimed, "claims are per pod")

	releaseCapturePod(&claims, pod, "content-a")
	_, claimed = claimCapturePod(&claims, pod, "content-a")
	assert.False(t, claimed, "a pass releases only what it holds")
	releaseCapturePod(&claims, pod, "content-b")
	_, claimed = claimCapturePod(&claims, pod, "content-a")
	assert.True(t, claimed)
}

// Workers whose caches disagree all believe they are the owner; exactly one gets the pod.
func TestClaimCapturePod_OneOfManyConcurrentClaimantsWins(t *testing.T) {
	for round := range 50 {
		var claims sync.Map
		const claimants = 8
		won := make([]bool, claimants)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range claimants {
			wg.Go(func() {
				<-start
				_, won[i] = claimCapturePod(&claims, "pod-uid", fmt.Sprintf("content-%d", i))
			})
		}
		close(start)
		wg.Wait()

		winners := 0
		for _, w := range won {
			if w {
				winners++
			}
		}
		require.Equal(t, 1, winners, "round %d", round)
	}
}

func TestCaptureOwner(t *testing.T) {
	started := metav1.Condition{Type: snapshotv1alpha1.PodSnapshotConditionStarted, Status: metav1.ConditionTrue, Reason: "CheckpointStarted"}
	failed := metav1.Condition{Type: snapshotv1alpha1.PodSnapshotConditionFailed, Status: metav1.ConditionTrue, Reason: "Test"}
	deleted := metav1.Now()
	for _, tc := range []struct {
		name string
		// decode is the work order that began, which sorts after its sibling.
		decode      func(*snapshotv1alpha1.PodSnapshotContent)
		startedHere ktypes.UID
		want        string
	}{
		{name: "none started: the cache decides", want: "podsnapshotcontent-a"},
		{name: "started here, and the cache does not show it yet", startedHere: "podsnapshotcontent-b-uid", want: "podsnapshotcontent-b"},
		{name: "a work order of that name started here, since replaced", startedHere: "earlier-uid", want: "podsnapshotcontent-a"},
		{
			name:   "started by an agent that is gone",
			decode: func(c *snapshotv1alpha1.PodSnapshotContent) { c.Status.Conditions = []metav1.Condition{started} },
			want:   "podsnapshotcontent-b",
		},
		{
			name: "started here and done",
			decode: func(c *snapshotv1alpha1.PodSnapshotContent) {
				c.Status.Conditions = []metav1.Condition{started, failed}
			},
			startedHere: "podsnapshotcontent-b-uid",
			want:        "podsnapshotcontent-a",
		},
		{
			name: "started here and being deleted",
			decode: func(c *snapshotv1alpha1.PodSnapshotContent) {
				c.DeletionTimestamp = &deleted
				c.Finalizers = []string{"test-finalizer"}
			},
			startedHere: "podsnapshotcontent-b-uid",
			want:        "podsnapshotcontent-a",
		},
		{
			name: "started for an earlier pod of the same name",
			decode: func(c *snapshotv1alpha1.PodSnapshotContent) {
				c.Spec.Source.PodRef.UID = "earlier-pod-uid"
				c.CreationTimestamp = metav1.Unix(2000, 0)
			},
			startedHere: "podsnapshotcontent-b-uid",
			want:        "podsnapshotcontent-a",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decode, prefill, pod := twoContainerCaptures()
			if tc.decode != nil {
				tc.decode(decode)
			}
			w := makeNodeController(t, &fakeCheckpointer{}, decode, prefill)
			if tc.startedHere != "" {
				w.startedCaptures.Store(decode.Name, startedCapture{uid: tc.startedHere})
			}

			owner, err := captureOwner(w.contentIndexer, &w.startedCaptures, pod)
			require.NoError(t, err)
			assert.Equal(t, tc.want, owner)
		})
	}
}

// twoContainerCaptures returns the two work orders of a pod with two snapshot containers, created
// in the same second, and the pod with both containers running and ready. The decode work order's
// name sorts after the prefill one's, so the cache names prefill the owner once it holds both.
func twoContainerCaptures() (*snapshotv1alpha1.PodSnapshotContent, *snapshotv1alpha1.PodSnapshotContent, *corev1.Pod) {
	created := metav1.Unix(1000, 0)
	decode := makeWorkOrder("podsnapshotcontent-b", "node-a", "decode")
	decode.CreationTimestamp = created
	decode.Spec.Source.PodRef.Containers = []string{"decode"}
	prefill := makeWorkOrder("podsnapshotcontent-a", "node-a", "prefill")
	prefill.CreationTimestamp = created
	prefill.Spec.Source.PodRef.Containers = []string{"prefill"}
	pod := makeSourcePod()
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: "prefill", Ready: true, ContainerID: "containerd://prefill-id",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		{Name: "decode", Ready: true, ContainerID: "containerd://decode-id",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
	}
	return decode, prefill, pod
}

// dumpRecorder stands in for the dump: it records that the checkpoint started, as the executor
// does, and each dumped container. It holds the dump of blockOn until release is closed.
type dumpRecorder struct {
	mu      sync.Mutex
	dumped  []string
	blockOn string
	started chan struct{}
	release chan struct{}
}

func newDumpRecorder(blockOn string) *dumpRecorder {
	return &dumpRecorder{blockOn: blockOn, started: make(chan struct{}), release: make(chan struct{})}
}

func (d *dumpRecorder) fn(ctx context.Context, params CheckpointParams) (*pagebroker.PublishedArtifact, error) {
	if err := params.RecordStarted(ctx); err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.dumped = append(d.dumped, params.ContainerName)
	d.mu.Unlock()
	if params.ContainerName == d.blockOn {
		close(d.started)
		<-d.release
	}
	return nil, nil
}

func (d *dumpRecorder) containers() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.dumped...)
}

// cacheContent mirrors the informer: it stores the API's current copy of the work order in the cache.
func cacheContent(t *testing.T, w *NodeController, name string) {
	t.Helper()
	old, _, err := w.contentIndexer.GetByKey(name)
	require.NoError(t, err)
	current := mustUnstructured(t, getContent(t, w, name))
	require.NoError(t, w.contentIndexer.Update(current))
	if old != nil {
		w.enqueueContentUpdate(old, current)
	} else {
		w.enqueueContent(current)
	}
}

func uncacheContent(t *testing.T, w *NodeController, name string) {
	t.Helper()
	obj, exists, err := w.contentIndexer.GetByKey(name)
	require.NoError(t, err)
	require.True(t, exists)
	require.NoError(t, w.contentIndexer.Delete(obj))
	w.forgetContent(obj)
}

// queuedCaptures empties the capture queue and returns the work orders it held.
func queuedCaptures(w *NodeController) []string {
	var names []string
	for w.captureQueue.Len() > 0 {
		name, _ := w.captureQueue.Get()
		w.captureQueue.Done(name)
		names = append(names, name)
	}
	return names
}

// startBlockedDump runs the decode capture while only its own work order is cached, up to its dump,
// and then lets the prefill work order arrive.
func startBlockedDump(t *testing.T, w *NodeController, dumps *dumpRecorder, decode, prefill string, pod *corev1.Pod) <-chan error {
	t.Helper()
	uncacheContent(t, w, prefill)
	done := make(chan error, 1)
	go func() { done <- w.reconcileCapture(context.Background(), decode) }()
	select {
	case <-dumps.started:
	case err := <-done:
		t.Fatalf("the capture ended before its dump: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the dump did not start")
	}
	// It sorts first, so the cache now names it the owner.
	cacheContent(t, w, prefill)
	chosen, err := captureOwnerForPod(w.contentIndexer, pod)
	require.NoError(t, err)
	require.Equal(t, prefill, chosen)
	queuedCaptures(w)
	return done
}

// The capture that began while it was the only work order cached keeps the pod: the sibling the
// cache names once it holds both waits for that dump, and then for its outcome to reach the cache.
func TestReconcileCapture_SiblingWaitsForTheCaptureThatBegan(t *testing.T) {
	decode, prefill, pod := twoContainerCaptures()
	w := makeNodeController(t, &fakeCheckpointer{}, decode, prefill, pod)
	w.runtime = &fakeRuntime{resolveContainerPID: 7}
	dumps := newDumpRecorder("decode")
	w.checkpointFn = dumps.fn
	ctx := context.Background()
	done := startBlockedDump(t, w, dumps, decode.Name, prefill.Name, pod)

	require.NoError(t, w.reconcileCapture(ctx, prefill.Name))
	assert.Equal(t, []string{"decode"}, dumps.containers(), "a second dump must not start while the first runs")
	assert.Empty(t, getContent(t, w, prefill.Name).Status.Conditions)

	close(dumps.release)
	require.NoError(t, <-done)
	assert.True(t, isContentReady(getContent(t, w, decode.Name)))
	assert.Contains(t, queuedCaptures(w), prefill.Name)

	require.NoError(t, w.reconcileCapture(ctx, prefill.Name))
	assert.Equal(t, []string{"decode"}, dumps.containers(),
		"the next capture waits until the cache shows the first one done, which its crash sweep reads")

	// The informer delivers the decode work order's Ready, which wakes the pod's other work orders.
	cacheContent(t, w, decode.Name)
	assert.Contains(t, queuedCaptures(w), prefill.Name)
	require.NoError(t, w.reconcileCapture(ctx, prefill.Name))
	assert.Equal(t, []string{"decode", "prefill"}, dumps.containers())
	assert.True(t, isContentReady(getContent(t, w, prefill.Name)))
}

// Both work orders can pass the ownership check before either checkpoint starts. The one that starts
// second waits, with its container as it was found and nothing recorded.
func TestReconcileCapture_SecondStartOnAPodWaits(t *testing.T) {
	decode, prefill, pod := twoContainerCaptures()
	w := makeNodeController(t, &fakeCheckpointer{}, decode, prefill, pod)
	rt := &fakeRuntime{resolveContainerPID: 7}
	w.runtime = rt
	stopped := recordStops(w)
	dumps := newDumpRecorder("")
	decodeStarts := true
	w.checkpointFn = func(ctx context.Context, params CheckpointParams) (*pagebroker.PublishedArtifact, error) {
		if decodeStarts {
			_, claimed := claimCapturePod(&w.capturingContainers, pod.UID, decode.Name)
			require.True(t, claimed)
			require.NoError(t, w.recordCaptureStarted(ctx, getContent(t, w, decode.Name), "containerd://decode-id"))
		}
		return dumps.fn(ctx, params)
	}
	ctx := context.Background()

	require.NoError(t, w.reconcileCapture(ctx, prefill.Name))
	assert.Empty(t, dumps.containers())
	assert.Empty(t, getContent(t, w, prefill.Name).Status.Conditions)
	assert.Empty(t, *stopped)
	assert.False(t, w.startedHere(prefill))

	t.Log("Finish the decode checkpoint and give the prefill one its turn")
	decodeStarts = false
	releaseCapturePod(&w.capturingContainers, pod.UID, decode.Name)
	require.NoError(t, w.captureStatus.setSnapshotContentFailed(ctx, getContent(t, w, decode.Name), "Test", errors.New("test")))
	queuedCaptures(w)
	cacheContent(t, w, decode.Name)
	assert.Contains(t, queuedCaptures(w), prefill.Name)
	require.NoError(t, w.reconcileCapture(ctx, prefill.Name))
	assert.Equal(t, []string{"prefill"}, dumps.containers())
}

// A work order deleted during its dump keeps the pod until that pass returns.
func TestReconcileCapture_DeletedOwnerKeepsThePodUntilItsDumpReturns(t *testing.T) {
	decode, prefill, pod := twoContainerCaptures()
	w := makeNodeController(t, &fakeCheckpointer{}, decode, prefill, pod)
	w.runtime = &fakeRuntime{resolveContainerPID: 7}
	dumps := newDumpRecorder("decode")
	w.checkpointFn = dumps.fn
	ctx := context.Background()
	done := startBlockedDump(t, w, dumps, decode.Name, prefill.Name, pod)
	uncacheContent(t, w, decode.Name)
	assert.Contains(t, queuedCaptures(w), prefill.Name, "a deleted work order wakes the pod's other ones")

	require.NoError(t, w.reconcileCapture(ctx, prefill.Name))
	assert.Equal(t, []string{"decode"}, dumps.containers())

	close(dumps.release)
	require.NoError(t, <-done)
	assert.Contains(t, queuedCaptures(w), prefill.Name)

	require.NoError(t, w.reconcileCapture(ctx, prefill.Name))
	assert.Equal(t, []string{"decode", "prefill"}, dumps.containers())
}

// One after the other, as when the caches agree from the start: the second waits for the first.
func TestReconcileCapture_TwoContainersOfAPodAreCapturedInTurn(t *testing.T) {
	decode, prefill, pod := twoContainerCaptures()
	w := makeNodeController(t, &fakeCheckpointer{}, decode, prefill, pod)
	w.runtime = &fakeRuntime{resolveContainerPID: 7}
	dumps := newDumpRecorder("")
	w.checkpointFn = dumps.fn
	ctx := context.Background()

	require.NoError(t, w.reconcileCapture(ctx, decode.Name))
	assert.Empty(t, dumps.containers(), "the cache names the prefill work order the owner")

	require.NoError(t, w.reconcileCapture(ctx, prefill.Name))
	require.NoError(t, w.reconcileCapture(ctx, decode.Name))
	assert.Equal(t, []string{"prefill"}, dumps.containers())

	cacheContent(t, w, prefill.Name)
	require.NoError(t, w.reconcileCapture(ctx, prefill.Name))
	require.NoError(t, w.reconcileCapture(ctx, decode.Name))
	assert.Equal(t, []string{"prefill", "decode"}, dumps.containers())
}

// A pod group member waits for a standalone capture of another container of its pod.
func TestGroupCheckpointWaitsForACaptureOfAnotherContainer(t *testing.T) {
	g := newCaptureGroup()
	pod := g.pods[0]
	h := newCaptureHarness(t, g, withAttemptSession(captureGroupUID))
	h.setup().checkpointMember = (&memberCheckpoint{snapshots: h.snapshots}).fn
	h.step()
	_, claimed := claimCapturePod(&h.controller.capturingContainers, pod.UID, "content-sidecar")
	require.True(t, claimed)

	h.capture(g.contents[0].Name)
	assert.Nil(t, condition(h.liveContent(g.contents[0].Name), snapshotv1alpha1.PodSnapshotConditionStarted))

	releaseCapturePod(&h.controller.capturingContainers, pod.UID, "content-sidecar")
	h.captureMembers(g.contents)
	assert.True(t, isContentReady(h.liveContent(g.contents[0].Name)))
	_, held := h.controller.capturingContainers.Load(string(pod.UID))
	assert.False(t, held, "the member's pass released the pod")
}
