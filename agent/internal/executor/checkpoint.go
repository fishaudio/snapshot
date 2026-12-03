// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package executor provides the top-level checkpoint and restore executors.
// These wire together the lib packages (criu, cuda, etc.) into multi-step workflows.
package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	criurpc "github.com/checkpoint-restore/go-criu/v8/rpc"
	"github.com/go-logr/logr"
	"github.com/google/uuid"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"k8s.io/client-go/kubernetes"

	"github.com/ai-dynamo/snapshot/agent/internal/criu"
	"github.com/ai-dynamo/snapshot/agent/internal/cuda"
	"github.com/ai-dynamo/snapshot/agent/internal/nsmount"
	"github.com/ai-dynamo/snapshot/agent/internal/pagebroker"
	snapshotruntime "github.com/ai-dynamo/snapshot/agent/internal/runtime"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
	"github.com/ai-dynamo/snapshot/api/compat"
	"github.com/ai-dynamo/snapshot/api/podcontract"
	"github.com/ai-dynamo/snapshot/api/storage/coordination"
)

const pageBrokerAbortTimeout = 30 * time.Second

// errCompressionUnsupported refuses a checkpoint that asks for page
// compression on a node whose CRIU cannot provide it.
var errCompressionUnsupported = errors.New("config.criu.compress is set, but this node's CRIU cannot compress memory pages: " +
	"it was built without LZ4, or the agent could not check it at startup (see the agent log). " +
	"Turn config.criu.compress off, or deploy an agent image whose CRIU has LZ4")

// ErrCustomStorageUnavailable refuses a checkpoint that opted into PageBroker
// GPU CustomStorage on a node whose PageBroker does not support it.
var ErrCustomStorageUnavailable = errors.New("custom storage was requested, but PageBroker CustomStorage is unavailable on this node")

// cleanupFailure marks a failure from releasing a transaction, as opposed to the
// capture failure it is reported alongside. The two travel joined, so without a
// mark a classifier can only tell them apart by the order they were joined in.
type cleanupFailure struct{ cause error }

func (e *cleanupFailure) Error() string { return e.cause.Error() }

func (e *cleanupFailure) Unwrap() error { return e.cause }

// CleanupFailure marks err as having come from cleanup rather than the capture.
func CleanupFailure(err error) error { return &cleanupFailure{cause: err} }

// IsCleanupFailure reports whether err came from releasing a transaction rather
// than from the capture itself.
func IsCleanupFailure(err error) bool {
	var cleanup *cleanupFailure
	return errors.As(err, &cleanup)
}

// sourceNeedsRecoveryError reports a failure after CUDA or CRIU had already touched the source,
// which leaves it suspended rather than running. What becomes of it is the caller's decision.
//
// It carries the GPU processes the capture found, so recovery hands back exactly those rather
// than probing for them again: the probe cannot tell "not a CUDA process" from a helper that
// failed, and reading an empty list as "nothing to revive" would strand a suspended workload.
type sourceNeedsRecoveryError struct {
	cause     error
	suspended SuspendedSource
}

func (e *sourceNeedsRecoveryError) Error() string { return e.cause.Error() }

func (e *sourceNeedsRecoveryError) Unwrap() error { return e.cause }

func sourceNeedsRecovery(err error, cudaHostPIDs []int, cuInterposePrepared, customStorageUsed bool) error {
	return &sourceNeedsRecoveryError{cause: err, suspended: SuspendedSource{
		GPUPIDs:             slices.Clone(cudaHostPIDs),
		CuInterposePrepared: cuInterposePrepared,
		CustomStorageUsed:   customStorageUsed,
	}}
}

// SuspendedSource describes what a failed capture left behind, so the caller can decide
// whether the workload can be put back.
type SuspendedSource struct {
	// GPUPIDs are the GPU processes the capture found, to be handed their GPUs back.
	GPUPIDs []int

	// CuInterposePrepared reports that the capture removed the tree's shared GPU mappings.
	// Nothing puts them back, so a source in that state can only be terminated.
	CuInterposePrepared bool

	// CustomStorageUsed reports that the GPU memory went to PageBroker rather than staying
	// with the driver. That execution is torn down before recovery runs, so an in-place
	// restore has nothing to restore from and the source can only be terminated.
	CustomStorageUsed bool
}

// SuspendedSourceOf returns what a failed capture left behind, and whether the failure left
// the source needing recovery at all.
func SuspendedSourceOf(err error) (SuspendedSource, bool) {
	var recoverable *sourceNeedsRecoveryError
	if !errors.As(err, &recoverable) {
		return SuspendedSource{}, false
	}
	return recoverable.suspended, true
}

// CheckpointRequest holds the content-owned inputs for a checkpoint operation.
type CheckpointRequest struct {
	ContainerID   string
	ContainerName string
	ContentUID    string
	StartedAt     time.Time
	NodeName      string
	PodName       string
	PodNamespace  string
	PodIP         string
	Clientset     kubernetes.Interface

	// StoreID binds this capture to a configured store; empty means legacy.
	StoreID string

	// Pod carries the image reference and limits the target container runs with, read from
	// the live pod by the caller rather than here: the capture path has no API
	// client for the pod, and the reconciler already holds it.
	Pod compat.Environment
	// CuInterposeRequested is the workload's explicit opt-in. Capture then fails unless
	// every CUDA process loaded the shim. Without it, a loaded shim is still captured.
	CuInterposeRequested bool
	// CustomStorageRequested is the workload's explicit opt-in to PageBroker GPU
	// CustomStorage. When false, capture always stays on the driver-managed path
	// even when PageBroker advertises CustomStorage support.
	CustomStorageRequested bool
	// CustomStorageLibDir is an optional forward-compat library directory passed
	// via LD_LIBRARY_PATH only to per-call cuda-checkpoint-helper probes when
	// CustomStorageRequested is true. Never set globally on the agent process.
	CustomStorageLibDir string
}

type checkpointPhaseTimings struct {
	CUDACheckpointDuration time.Duration
	CRIUDumpDuration       time.Duration
	OverlayCaptureDuration time.Duration
}

// Checkpoint captures a container through PageBroker and commits its artifact.
// The broker owns storage publication and, when supported, CUDA CustomStorage.
func Checkpoint(ctx context.Context, rt snapshotruntime.Runtime, log logr.Logger, req CheckpointRequest, cfg *types.AgentConfig) (*pagebroker.PublishedArtifact, error) {
	return checkpoint(ctx, rt, log, req, cfg, inspectContainer)
}

func checkpoint(ctx context.Context, rt snapshotruntime.Runtime, log logr.Logger, req CheckpointRequest, cfg *types.AgentConfig,
	inspect func(context.Context, snapshotruntime.Runtime, logr.Logger, CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error),
) (artifact *pagebroker.PublishedArtifact, retErr error) {
	ctx = logr.NewContext(ctx, log)
	checkpointStart := time.Now()
	log.Info("=== Starting checkpoint operation ===")

	// A CRIU that cannot compress would write the snapshot uncompressed
	// without saying so. Refuse before the source is touched.
	if cfg.CRIU.Compress && !cfg.CRIUMemCompression {
		return nil, failStep(StepConfigureCheckpoint, errCompressionUnsupported)
	}
	if req.CustomStorageRequested && !cfg.CustomStorageAvailable {
		return nil, failStep(StepConfigureCheckpoint, ErrCustomStorageUnavailable)
	}

	bound := req.StoreID != ""
	var target *pagebroker.ArtifactTarget
	var finalDir string
	if bound {
		if err := coordination.ValidateBinding(req.StoreID, req.ContentUID, req.ContainerName); err != nil {
			return nil, failStep(StepResolveCheckpointPath, fmt.Errorf("validate storage binding: %w", err))
		}
		target = &pagebroker.ArtifactTarget{
			StoreId: req.StoreID,
			Artifact: &pagebroker.ArtifactIdentity{
				ArtifactUid:   req.ContentUID,
				ContainerName: req.ContainerName,
			},
		}
	} else {
		var err error
		finalDir, err = nsmount.ResolveArtifactPath(cfg.Storage.BasePath, req.ContentUID, req.ContainerName)
		if err != nil {
			return nil, failStep(StepResolveCheckpointPath, err)
		}
	}
	state, gpuDeviceMapDuration, err := inspect(ctx, rt, log, req)
	if err != nil {
		return nil, failStep(StepInspectSource, err)
	}
	// CustomStorage is strictly per-Pod opt-in: a node whose PageBroker supports
	// CustomStorage (for example via a 615+ forward-compat UMD) still runs
	// non-opt-in Pods on the driver-managed path so host-UMD workloads keep
	// working unchanged. Opted-in Pods must prove every CUDA process actually
	// mapped a >= 615 libcuda.so before PageBroker touches them.
	usePageBrokerGPU := false
	if req.CustomStorageRequested {
		driverPaths, err := cuda.VerifyCustomStorageDriver(hostProcPath, state.CUDAHostPIDs)
		if err != nil {
			return nil, failStep(StepInspectSource, err)
		}
		state.CustomStorageDriverPaths = driverPaths
		usePageBrokerGPU = true
	}
	transactionID := uuid.NewString()
	broker := pagebroker.Client{ControlSocketPath: cfg.PageBroker.ControlSocketPath}
	committed := false
	preparationAttempted := false
	dumpComplete := false
	var gpu *pagebroker.CustomStorageExecution
	defer func() {
		if gpu != nil {
			defer gpu.Close()
		}
		if !preparationAttempted || committed {
			return
		}
		// gpu.Abort is also that execution's teardown, so the GPU path always
		// releases. A dial failure is no answer from the broker, so a completed
		// dump is kept.
		if gpu == nil && dumpComplete &&
			(pagebroker.CommitWorthRetrying(retErr) || pagebroker.IsDialError(retErr)) {
			return
		}
		if gpu != nil {
			if err := gpu.Abort(ctx); err != nil {
				retErr = errors.Join(retErr, CleanupFailure(fmt.Errorf("abort PageBroker checkpoint: %w", err)))
			}
		} else {
			retErr = abortCheckpointTransaction(broker, transactionID, retErr)
		}
	}()
	var executionContext *pagebroker.GpuContext
	if usePageBrokerGPU {
		executionContext, err = pagebroker.NewGPUContext(state.CUDANSPIDs, cuda.GPUUUIDs(state.GPUs), "")
		if err != nil {
			return nil, failStep(StepBuildGPUContext, err)
		}
	}
	preparationAttempted = true
	var tmpDir string
	tmpDir, gpu, err = prepareCheckpointTarget(ctx, broker, transactionID, bound, target, finalDir, executionContext)
	if err != nil {
		preparationAttempted = !pagebroker.IsDialError(err)
		return nil, failStep(StepPrepareCheckpoint, err)
	}

	state.CuInterpose, err = inspectCuInterpose(ctx, state, req.CuInterposeRequested)
	if err != nil {
		return nil, failStep(StepInspectCuInterpose, err)
	}
	cudaJobFile := ""
	if len(state.CUDAHostPIDs) > 0 && !usePageBrokerGPU {
		cudaJobFile, err = cuda.StageJobFile(state.RootFS, tmpDir)
		if err != nil {
			return nil, failStep(StepStageCUDAJobFile, err)
		}
		if err := cuda.CheckJobFile(cudaJobFile, len(state.GPUs.Devices), state.CuInterpose.UsesCoordinator()); err != nil {
			return nil, failStep(StepStageCUDAJobFile, err)
		}
	}

	criuOpts, data, err := configureCheckpoint(log, state, req, cfg, tmpDir, usePageBrokerGPU)
	if err != nil {
		return nil, failStep(StepConfigureCheckpoint, err)
	}

	captureTimings, err := captureCheckpointFunc(ctx, criuOpts, &cfg.CRIU, data, state, tmpDir, cudaJobFile, log, gpu)
	if err != nil {
		return nil, sourceNeedsRecovery(err, state.CUDAHostPIDs, data.CuInterpose.UsesCoordinator(), usePageBrokerGPU)
	}

	dumpComplete = true

	switchStart := time.Now()
	artifact, err = commitCheckpointArtifact(ctx, broker, transactionID, bound, req.StoreID)
	if err != nil {
		return nil, failStep(StepCommitCheckpoint, err)
	}
	committed = true
	switchDuration := time.Since(switchStart)

	wall := time.Since(checkpointStart)
	unaccounted := remainingDuration(wall,
		gpuDeviceMapDuration,
		captureTimings.CUDACheckpointDuration,
		captureTimings.CRIUDumpDuration,
		captureTimings.OverlayCaptureDuration,
		switchDuration,
	)
	summary := map[string]any{
		"duration": wall.String(),
		"phases": map[string]string{
			"gpu_device_map":                gpuDeviceMapDuration.String(),
			"cuda_checkpoint":               captureTimings.CUDACheckpointDuration.String(),
			"criu_dump":                     captureTimings.CRIUDumpDuration.String(),
			"overlay_capture":               captureTimings.OverlayCaptureDuration.String(),
			"remove_old_version_and_switch": switchDuration.String(),
			"unaccounted":                   unaccounted.String(),
		},
	}
	if !req.StartedAt.IsZero() {
		summary["started_to_complete"] = time.Since(req.StartedAt).String()
	}
	log.Info("Checkpoint timing summary", "checkpoint", summary)

	return artifact, nil
}

type containerHostDeps struct {
	procRoot      string
	helperBinary  string
	resolveCgroup func(int) (string, error)
	getRootFS     func(int) (string, error)
	getUpperDir   func(int) (string, error)
	readMountInfo func(int) ([]types.MountInfo, error)
	getNetNSInode func(int) (uint64, error)
	processTree   func(int) []int
	resolveGPUs   func(context.Context, string, int, *specs.Spec, CheckpointRequest, logr.Logger) (compat.GPUInfo, map[string]string, time.Duration, error)
}

func defaultContainerHostDeps() containerHostDeps {
	return containerHostDeps{
		procRoot:      hostProcPath,
		resolveCgroup: snapshotruntime.ResolveCgroupRootFromHostPID,
		getRootFS:     snapshotruntime.GetRootFS,
		getUpperDir:   snapshotruntime.GetOverlayUpperDir,
		readMountInfo: snapshotruntime.ReadMountInfo,
		getNetNSInode: snapshotruntime.GetNetNSInode,
		processTree:   snapshotruntime.ProcessTreePIDs,
		resolveGPUs:   resolveCheckpointGPUs,
	}
}

func resolveCheckpointGPUs(ctx context.Context, procRoot string, pid int, ociSpec *specs.Spec, req CheckpointRequest, log logr.Logger) (compat.GPUInfo, map[string]string, time.Duration, error) {
	gpuStart := time.Now()
	// One nvidia-smi answers both the MIG check and GPU discovery.
	visible := cuda.ListVisibleGPUs(ctx, procRoot, pid, ociSpec)
	if err := refuseMIGCapture(log, pid, visible); err != nil {
		return compat.GPUInfo{}, nil, 0, err
	}
	var env []string
	if ociSpec != nil && ociSpec.Process != nil {
		env = ociSpec.Process.Env
	}
	gpus, err := cuda.DiscoverGPUs(ctx, req.Clientset, req.PodName, req.PodNamespace,
		req.ContainerName, env, visible, log)
	gpuDeviceMapDuration := time.Since(gpuStart)
	if err != nil {
		return compat.GPUInfo{}, nil, gpuDeviceMapDuration, fmt.Errorf("failed to discover source GPU UUIDs: %w", err)
	}
	var gpuUUIDs []string
	for _, device := range gpus.Devices {
		gpuUUIDs = append(gpuUUIDs, device.UUID)
	}
	gpuDevicePaths, err := cuda.ResolveDevicePaths(procRoot, pid, gpuUUIDs)
	if err != nil {
		return compat.GPUInfo{}, nil, gpuDeviceMapDuration, err
	}
	return gpus, gpuDevicePaths, gpuDeviceMapDuration, nil
}

func discoverCheckpointCUDAProcesses(ctx context.Context, procRoot, helperBinary string, allPIDs []int, req CheckpointRequest, log logr.Logger) ([]int, error) {
	if !req.CustomStorageRequested {
		return cuda.FilterProcessesWithOptions(ctx, allPIDs, helperBinary, "", log), nil
	}
	// Fail closed before invoking the forward-compat helper probe: if any
	// process in the container mapped an older (< 615) or unversioned
	// libcuda.so, reject before probing or locking even when another process
	// in the same container mapped >= 615.
	if err := cuda.FindIncompatibleCustomStorageDriver(procRoot, allPIDs); err != nil {
		return nil, err
	}
	// Verify SNAPSHOT_CUSTOM_STORAGE_LIB_DIR on demand rather than at agent
	// startup so a missing or unpopulated compat directory fails only opted-in
	// Pods without disrupting the agent or non-opt-in workloads on the node.
	if req.CustomStorageLibDir != "" {
		info, err := os.Stat(req.CustomStorageLibDir)
		if err != nil {
			return nil, fmt.Errorf("%w: SNAPSHOT_CUSTOM_STORAGE_LIB_DIR %q cannot be accessed: %v",
				ErrCustomStorageUnavailable, req.CustomStorageLibDir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: SNAPSHOT_CUSTOM_STORAGE_LIB_DIR %q is not a directory",
				ErrCustomStorageUnavailable, req.CustomStorageLibDir)
		}
	}
	cudaHostPIDs := cuda.FilterProcessesWithOptions(ctx, allPIDs, helperBinary, req.CustomStorageLibDir, log)
	if len(cudaHostPIDs) == 0 {
		if cuda.HasCompatibleCustomStorageDriver(procRoot, allPIDs) {
			if req.CustomStorageLibDir == "" {
				return nil, fmt.Errorf("%w: container mapped libcuda.so >= %d, but cuda-checkpoint-helper detected no CUDA processes (SNAPSHOT_CUSTOM_STORAGE_LIB_DIR is unset)",
					cuda.ErrCustomStorageNoCUDAProcesses, cuda.CustomStorageMinDriverMajor)
			}
			return nil, fmt.Errorf("%w: container mapped libcuda.so >= %d, but cuda-checkpoint-helper (with SNAPSHOT_CUSTOM_STORAGE_LIB_DIR=%q) detected no CUDA processes",
				cuda.ErrCustomStorageNoCUDAProcesses, cuda.CustomStorageMinDriverMajor, req.CustomStorageLibDir)
		}
		return nil, fmt.Errorf("%w: custom storage was requested, but no CUDA processes were detected in the container",
			cuda.ErrCustomStorageNoCUDAProcesses)
	}
	return cudaHostPIDs, nil
}

func inspectContainer(ctx context.Context, rt snapshotruntime.Runtime, log logr.Logger, req CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error) {
	return inspectContainerWithDeps(ctx, rt, log, req, defaultContainerHostDeps())
}

func inspectContainerWithDeps(ctx context.Context, rt snapshotruntime.Runtime, log logr.Logger, req CheckpointRequest, deps containerHostDeps) (*types.CheckpointContainerSnapshot, time.Duration, error) {
	containerID := req.ContainerID
	pid, ociSpec, err := rt.ResolveContainer(ctx, containerID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to resolve container: %w", err)
	}
	// Only the image-digest check reads this, and it treats a blank value as
	// unknown, so a runtime that cannot answer costs the comparison, not the
	// checkpoint.
	imageID, err := rt.ResolveContainerImageID(ctx, containerID)
	if err != nil {
		log.Error(err, "Failed to resolve the container image ID; this checkpoint will not record it",
			"containerID", containerID)
		imageID = ""
	}

	var hostCgroupPath string
	if cgPath, err := deps.resolveCgroup(pid); err == nil && cgPath != "" {
		hostCgroupPath = filepath.Join(snapshotruntime.HostCgroupPath, cgPath)
	}

	rootFS, err := deps.getRootFS(pid)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get rootfs: %w", err)
	}

	upperDir, err := deps.getUpperDir(pid)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get overlay upperdir: %w", err)
	}

	mountInfo, err := deps.readMountInfo(pid)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to parse mountinfo: %w", err)
	}
	mounts := snapshotruntime.ClassifyMounts(mountInfo, ociSpec, rootFS)

	netNSInode, err := deps.getNetNSInode(pid)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get net namespace inode: %w", err)
	}

	// Read stdio FD targets (like runc's getPipeFds / descriptors.json).
	stdioFDs := make([]string, 3)
	for i := range 3 {
		target, err := os.Readlink(fmt.Sprintf("%s/%d/fd/%d", deps.procRoot, pid, i))
		if err != nil {
			log.V(1).Info("Failed to readlink stdio FD", "fd", i, "error", err)
			continue
		}
		stdioFDs[i] = target
	}

	// Discover CUDA processes and GPU UUIDs
	allPIDs := deps.processTree(pid)
	cudaHostPIDs, err := discoverCheckpointCUDAProcesses(ctx, deps.procRoot, deps.helperBinary, allPIDs, req, log)
	if err != nil {
		return nil, 0, err
	}
	cudaNamespacePIDs := make([]int, 0, len(cudaHostPIDs))
	for _, cudaHostPID := range cudaHostPIDs {
		process, err := snapshotruntime.ReadProcessDetails(deps.procRoot, cudaHostPID)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to read process details for CUDA process %d: %w", cudaHostPID, err)
		}
		if len(process.NamespacePIDs) != 2 {
			return nil, 0, fmt.Errorf("CUDA process %d has namespace depth %d, want 2", cudaHostPID, len(process.NamespacePIDs))
		}
		cudaNamespacePIDs = append(cudaNamespacePIDs, process.InnermostPID)
	}
	if len(cudaHostPIDs) > 0 {
		log.V(1).Info("Resolved checkpoint CUDA PID mapping", "host_pids", cudaHostPIDs, "namespace_pids", cudaNamespacePIDs)
	}
	var gpus compat.GPUInfo
	var gpuDevicePaths map[string]string
	var gpuDeviceMapDuration time.Duration
	if len(cudaHostPIDs) > 0 {
		gpus, gpuDevicePaths, gpuDeviceMapDuration, err = deps.resolveGPUs(ctx, deps.procRoot, pid, ociSpec, req, log)
		if err != nil {
			return nil, 0, err
		}
	}

	return &types.CheckpointContainerSnapshot{
		PID:            pid,
		ImageID:        imageID,
		RootFS:         rootFS,
		UpperDir:       upperDir,
		OCISpec:        ociSpec,
		Mounts:         mounts,
		NetNSInode:     netNSInode,
		StdioFDs:       stdioFDs,
		HostCgroupPath: hostCgroupPath,
		CUDAHostPIDs:   cudaHostPIDs,
		CUDANSPIDs:     cudaNamespacePIDs,
		GPUDevicePaths: gpuDevicePaths,
		GPUs:           gpus,
	}, gpuDeviceMapDuration, nil
}

// inspectCuInterpose verifies the shim libraries in every CUDA process and their
// delivery mount. When a coordinator is in use, it also checks every participant
// before capture becomes destructive.
func inspectCuInterpose(ctx context.Context, state *types.CheckpointContainerSnapshot, requested bool) (*types.CuInterposeManifest, error) {
	inspection, err := cuda.InspectCuInterposeLibraries(hostProcPath, state.CUDAHostPIDs, requested)
	if err != nil {
		return nil, err
	}
	if inspection == nil {
		return nil, nil
	}
	manifest := inspection.Manifest(state.CUDAHostPIDs, state.CUDANSPIDs)
	if err := checkCuInterposeMountReadOnly(state.Mounts); err != nil {
		return nil, err
	}
	if manifest.UsesCoordinator() {
		if err := cuda.InspectCuInterpose(ctx, coordinatorTarget(state.PID, manifest.PIDs)); err != nil {
			return nil, fmt.Errorf("inspect cuinterpose: %w", err)
		}
	}
	return manifest, nil
}

// checkCuInterposeMountReadOnly rejects a writable mount at or under the delivery
// path. Restore binds the agent's shared library directory at that path, and CRIU
// reapplies the source mount's flags to the bind.
func checkCuInterposeMountReadOnly(mounts []types.MountInfo) error {
	for _, m := range mounts {
		delivery := m.MountPoint == podcontract.CuInterposeMountPath ||
			strings.HasPrefix(m.MountPoint, podcontract.CuInterposeMountPath+"/")
		if delivery && !m.ReadOnly {
			return fmt.Errorf("cuinterpose delivery mount %s must be read-only", m.MountPoint)
		}
	}
	return nil
}

func coordinatorTarget(hostPID int, namespacePIDs []int) cuda.CuInterposeTarget {
	return cuda.CuInterposeTarget{
		ProcRoot:      snapshotruntime.HostProcPath,
		HostPID:       hostPID,
		NamespacePIDs: namespacePIDs,
		Binary:        cuda.DefaultCoordinatorBinaryPath,
	}
}

func configureCheckpoint(
	log logr.Logger,
	state *types.CheckpointContainerSnapshot,
	req CheckpointRequest,
	cfg *types.AgentConfig,
	checkpointDir string,
	customStorage bool,
) (*criurpc.CriuOpts, *types.CheckpointManifest, error) {
	criuOpts, err := criu.BuildDumpOptions(state, &cfg.CRIU, checkpointDir, log)
	if err != nil {
		return nil, nil, err
	}
	podEnvironment := req.Pod
	podEnvironment.ImageID = state.ImageID
	overlay := cfg.Overlay
	// GNU tar already skips sockets. The pattern keeps coordinator endpoints out of
	// the rootfs diff regardless.
	overlay.Exclusions = append(slices.Clone(overlay.Exclusions), cuda.CuInterposeSocketPattern)

	m := types.NewCheckpointManifest(
		req.ContentUID,
		req.ContainerName,
		types.NewCRIUDumpManifest(criuOpts, cfg.CRIU),
		types.NewSourcePodManifest(req.ContainerID, state.PID, req.NodeName, req.PodName, req.PodNamespace, req.PodIP, state.StdioFDs).
			WithPodEnvironment(podEnvironment),
		types.NewOverlayManifest(overlay, state.UpperDir, state.OCISpec),
		types.NewHostManifest(cfg.HostKernelVersion, cfg.HostCPUFeatures),
	)
	if len(state.CUDANSPIDs) > 0 {
		m.CUDA = types.NewCUDAManifest(state.CUDANSPIDs, state.GPUs)
		m.CUDA.CustomStorage = customStorage
		if customStorage && len(state.CustomStorageDriverPaths) > 0 {
			m.CUDA.CustomStorageDriverPaths = slices.Clone(state.CustomStorageDriverPaths)
		}
		m.CUDA.DevicePaths = state.GPUDevicePaths
		if state.OCISpec != nil && state.OCISpec.Process != nil {
			m.CUDA.NVIDIAVisibleDevices = cuda.VisibleDevicesValue(state.OCISpec.Process.Env)
		}
	}
	m.CuInterpose = state.CuInterpose
	// What the container was started with, for restores that ask to be
	// started the same way. Digests only; a spec without a process records
	// nothing, and such a restore is then refused.
	m.Inputs = types.RecordInputs(state.OCISpec)

	if err := types.WriteManifest(checkpointDir, m); err != nil {
		return nil, nil, fmt.Errorf("failed to write checkpoint manifest: %w", err)
	}

	return criuOpts, m, nil
}

// captureCheckpointFunc is overridden in tests: captureCheckpoint runs CRIU
// against a live process tree, which a unit test cannot satisfy.
var captureCheckpointFunc = captureCheckpoint

func captureCheckpoint(ctx context.Context, criuOpts *criurpc.CriuOpts, criuSettings *types.CRIUSettings, data *types.CheckpointManifest, state *types.CheckpointContainerSnapshot, checkpointDir, cudaJobFile string, log logr.Logger, gpu *pagebroker.CustomStorageExecution) (*checkpointPhaseTimings, error) {
	timings := &checkpointPhaseTimings{}

	// GPU capture must finish before CRIU and filesystem capture.
	gpuDuration, err := captureGPU(ctx, data, state, checkpointDir, cudaJobFile, log, gpu)
	if err != nil {
		return nil, failStep(StepCheckpointGPU, err)
	}
	timings.CUDACheckpointDuration = gpuDuration

	criuDumpDuration, err := criu.ExecuteDump(criuOpts, checkpointDir, criuSettings, log)
	if err != nil {
		return nil, failStep(StepDumpCRIU, err)
	}
	timings.CRIUDumpDuration = criuDumpDuration

	// Recorded from the images CRIU wrote, so the manifest states what the
	// dump did rather than what the node was expected to allow.
	data.CRIUDump.LSMLabels, err = criu.RecordedLSMLabels(checkpointDir)
	if err != nil {
		return nil, fmt.Errorf("read the dump's security labels: %w", err)
	}
	if err := types.WriteManifest(checkpointDir, data); err != nil {
		return nil, fmt.Errorf("failed to write checkpoint manifest: %w", err)
	}

	if state.UpperDir != "" {
		overlayCaptureStart := time.Now()
		if err := captureOverlay(state.UpperDir, data.Overlay, checkpointDir, log); err != nil {
			return nil, failStep(StepCaptureOverlay, err)
		}
		timings.OverlayCaptureDuration = time.Since(overlayCaptureStart)
	}

	return timings, nil
}

// captureOverlay records the upperdir's rootfs diff and deleted files for a
// dump in checkpointDir.
//
// Overlay rootfs diff capture is best-effort. Failures are logged but not
// propagated — a checkpoint without overlay diffs is still valid for restore
// (the base container image provides the filesystem). Two failures are fatal
// instead, because restore would then fail: a dump whose referenced files
// cannot be read, since restore decodes the same images, and a rootfs diff
// that may lack a referenced upperdir file, which restore reopens.
func captureOverlay(upperDir string, overlay types.OverlayManifest, checkpointDir string, log logr.Logger) error {
	referenced, err := criu.ReadReferencedPaths(checkpointDir)
	if err != nil {
		return fmt.Errorf("read the files the dump references: %w", err)
	}
	diff, err := snapshotruntime.CaptureRootfsDiff(upperDir, checkpointDir, snapshotruntime.RootfsDiffOptions{
		Exclusions:     overlay.Exclusions,
		BindMountDests: overlay.BindMountDests,
		Keep:           referenced,
	})
	if errors.Is(err, snapshotruntime.ErrKeptFilesMissing) {
		return fmt.Errorf("capture rootfs diff: %w", err)
	}
	if err != nil {
		log.Error(err, "Failed to capture rootfs diff")
	} else if len(diff.Kept) > 0 {
		log.Info("Kept referenced files matched by rootfs exclusions",
			"count", len(diff.Kept), "bytes", diff.KeptBytes, "paths", diff.Kept[:min(len(diff.Kept), 20)])
	}
	if _, err := snapshotruntime.CaptureDeletedFiles(upperDir, checkpointDir); err != nil {
		log.Error(err, "Failed to capture deleted files")
	}
	return nil
}

func captureGPU(ctx context.Context, data *types.CheckpointManifest, state *types.CheckpointContainerSnapshot,
	checkpointDir, cudaJobFile string, log logr.Logger, gpu *pagebroker.CustomStorageExecution,
) (time.Duration, error) {
	if len(state.CUDAHostPIDs) == 0 {
		return 0, nil
	}
	if data.CuInterpose.UsesCoordinator() {
		// Remove shared mappings before either CUDA checkpoint path locks the processes.
		if err := cuda.PrepareCuInterpose(ctx, coordinatorTarget(state.PID, data.CuInterpose.PIDs), checkpointDir); err != nil {
			return 0, fmt.Errorf("prepare cuinterpose: %w", err)
		}
	}
	if data.CUDA.CustomStorage {
		if gpu == nil {
			return 0, fmt.Errorf("missing PageBroker CustomStorage execution context")
		}
		pidfds, err := snapshotruntime.OpenProcessHandles(state.CUDAHostPIDs)
		if err != nil {
			return 0, err
		}
		defer func() {
			for _, file := range pidfds {
				file.Close()
			}
		}()
		start := time.Now()
		result, err := gpu.Checkpoint(ctx, state.CUDANSPIDs, state.CUDAHostPIDs, pidfds)
		if err != nil {
			return 0, fmt.Errorf("PageBroker GPU checkpoint: %w", err)
		}
		logGPUResult(log, result)
		return time.Since(start), nil
	}
	timings, err := cuda.CheckpointProcessTree(ctx, state.CUDAHostPIDs, cudaJobFile, checkpointDir, log)
	if err != nil {
		return 0, fmt.Errorf("CUDA checkpoint failed: %w", err)
	}
	return timings.TotalDuration, nil
}

// abortPageBrokerTransaction runs Abort with the shared release timeout.
func abortPageBrokerTransaction(broker pagebroker.Client, transactionID string) error {
	abortCtx, cancel := context.WithTimeout(context.Background(), pageBrokerAbortTimeout)
	defer cancel()
	return broker.Abort(abortCtx, transactionID)
}

func abortCheckpointTransaction(broker pagebroker.Client, transactionID string, cause error) error {
	if err := abortPageBrokerTransaction(broker, transactionID); err != nil {
		cause = errors.Join(cause, CleanupFailure(fmt.Errorf("abort PageBroker checkpoint %q: %w", transactionID, err)))
	}
	return cause
}

func prepareCheckpoint(ctx context.Context, broker pagebroker.Client, transactionID, destination string, gpuContext *pagebroker.GpuContext) (string, *pagebroker.CustomStorageExecution, error) {
	if gpuContext == nil {
		directory, err := broker.PrepareCheckpoint(ctx, transactionID, destination)
		return directory, nil, err
	}
	return broker.PrepareGPUCheckpoint(ctx, transactionID, destination, gpuContext)
}

// prepareCheckpointTarget prepares the PageBroker transaction for a bound (artifact-addressed)
// or legacy (filesystem) checkpoint destination.
func prepareCheckpointTarget(ctx context.Context, broker pagebroker.Client, transactionID string, bound bool, target *pagebroker.ArtifactTarget, destination string, gpuContext *pagebroker.GpuContext) (string, *pagebroker.CustomStorageExecution, error) {
	switch {
	case bound && gpuContext != nil:
		return broker.PrepareGPUArtifactCheckpoint(ctx, transactionID, target, nil, gpuContext)
	case bound:
		directory, err := broker.PrepareArtifactCheckpoint(ctx, transactionID, target, nil)
		return directory, nil, err
	default:
		return prepareCheckpoint(ctx, broker, transactionID, destination, gpuContext)
	}
}

// commitCheckpointArtifact commits the PageBroker transaction, publishing an artifact for a
// bound checkpoint or finalizing the legacy filesystem destination otherwise.
func commitCheckpointArtifact(ctx context.Context, broker pagebroker.Client, transactionID string, bound bool, storeID string) (*pagebroker.PublishedArtifact, error) {
	if bound {
		return broker.CommitCheckpoint(ctx, transactionID, storeID)
	}
	return nil, broker.Commit(ctx, transactionID)
}

func logGPUResult(log logr.Logger, result *pagebroker.GpuComplete) {
	for _, participant := range result.GetParticipants() {
		log.Info("PageBroker GPU participant complete", "captured_pid", participant.CapturedPid,
			"bytes", participant.Bytes)
	}
}
