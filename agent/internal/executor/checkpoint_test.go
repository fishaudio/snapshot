// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	criurpc "github.com/checkpoint-restore/go-criu/v8/rpc"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/ai-dynamo/snapshot/agent/internal/cuda"
	"github.com/ai-dynamo/snapshot/agent/internal/nsmount"
	"github.com/ai-dynamo/snapshot/agent/internal/pagebroker"
	snapshotruntime "github.com/ai-dynamo/snapshot/agent/internal/runtime"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
	"github.com/ai-dynamo/snapshot/api/compat"
	"github.com/ai-dynamo/snapshot/api/podcontract"
)

type checkpointPathRuntime struct{}

func (checkpointPathRuntime) ResolveContainer(context.Context, string) (int, *specs.Spec, error) {
	return 0, nil, errors.New("stop after path preparation")
}

func (checkpointPathRuntime) ResolveContainerIDByPod(context.Context, string, string, string) (string, error) {
	return "", errors.New("not implemented")
}

func (checkpointPathRuntime) ResolveContainerByPod(context.Context, string, string, string) (int, *specs.Spec, error) {
	return 0, nil, errors.New("not implemented")
}

func (checkpointPathRuntime) ResolveContainerImageID(context.Context, string) (string, error) {
	return "", errors.New("not implemented")
}

func (checkpointPathRuntime) ResolveContainerPodUID(context.Context, string) (string, error) {
	return "", errors.New("not implemented")
}

func (checkpointPathRuntime) ResolvePodSandboxIPs(context.Context, string) ([]string, error) {
	return nil, errors.New("not implemented")
}

func (checkpointPathRuntime) TerminateContainer(context.Context, string) error {
	return errors.New("not implemented")
}

func (checkpointPathRuntime) ExecSync(context.Context, string, []string, time.Duration) ([]byte, []byte, error) {
	return nil, nil, errors.New("not implemented")
}

func (checkpointPathRuntime) Close() error { return nil }

type checkpointImageRuntime struct {
	checkpointPathRuntime
}

func (checkpointImageRuntime) ResolveContainer(context.Context, string) (int, *specs.Spec, error) {
	return 1, &specs.Spec{}, nil
}

func (checkpointImageRuntime) ResolveContainerImageID(context.Context, string) (string, error) {
	return "", errors.New("runtime image unavailable")
}

func TestCheckpointDoesNotCreateArtifactsBeforeInspection(t *testing.T) {
	cfg := &types.AgentConfig{Storage: types.StorageSpec{BasePath: t.TempDir()}}
	finalDir, err := nsmount.ResolveArtifactPath(cfg.Storage.BasePath, "content-uid", "main")
	require.NoError(t, err)

	_, err = Checkpoint(context.Background(), checkpointPathRuntime{}, logr.Discard(), CheckpointRequest{
		ContentUID:    "content-uid",
		ContainerName: "main",
	}, cfg)
	require.ErrorContains(t, err, "stop after path preparation")
	assert.NoDirExists(t, filepath.Dir(finalDir))
	assert.NoDirExists(t, filepath.Join(cfg.Storage.BasePath, "artifacts", "content-uid", ".tmp"))
}

func TestInspectContainerToleratesUnreadableRuntimeImageID(t *testing.T) {
	var logged []string
	log := funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{})

	_, _, err := inspectContainer(
		context.Background(),
		checkpointImageRuntime{},
		log,
		CheckpointRequest{ContainerID: "container-id"},
	)

	// The fake runtime has no rootfs to offer, so inspection still fails - but
	// after the image ID rather than on it.
	require.ErrorContains(t, err, "failed to get rootfs")
	require.Len(t, logged, 1)
	assert.Contains(t, logged[0], "this checkpoint will not record it")
	assert.Contains(t, logged[0], "runtime image unavailable")
}

func TestConfigureCheckpointRecordsRuntimeImageID(t *testing.T) {
	checkpointDir := t.TempDir()
	_, _, err := configureCheckpoint(
		logr.Discard(),
		&types.CheckpointContainerSnapshot{
			PID:        42,
			ImageID:    "sha256:runtime-content",
			RootFS:     "/",
			NetNSInode: 7,
		},
		CheckpointRequest{
			ContentUID:    "content-uid",
			ContainerID:   "container-id",
			ContainerName: "main",
			Pod: compat.Environment{
				Image:   "registry.example/workload:latest",
				ImageID: "sha256:kubelet-alias",
			},
		},
		&types.AgentConfig{},
		checkpointDir,
		false,
	)
	require.NoError(t, err)

	manifest, err := types.ReadManifest(checkpointDir)
	require.NoError(t, err)
	assert.Equal(t, "registry.example/workload:latest", manifest.K8s.Image)
	assert.Equal(t, "sha256:runtime-content", manifest.K8s.ImageID)
}

func TestGPUCheckpointCannotFallBackWhenExecutionIsMissing(t *testing.T) {
	_, err := captureCheckpoint(context.Background(), nil, &types.CRIUSettings{}, &types.CheckpointManifest{CUDA: types.CUDAManifest{CustomStorage: true}},
		&types.CheckpointContainerSnapshot{CUDAHostPIDs: []int{12}, CUDANSPIDs: []int{12}},
		t.TempDir(), "", logr.Discard(), nil)
	require.ErrorContains(t, err, "missing PageBroker CustomStorage execution context")
}

const pageBrokerTestTimeout = 5 * time.Second

func listenPageBroker(t *testing.T) *net.UnixListener {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "broker.sock"), Net: "unix"})
	require.NoError(t, err)
	require.NoError(t, listener.SetDeadline(time.Now().Add(pageBrokerTestTimeout)))
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func readPageBrokerTestRequest(connection net.Conn) (*pagebroker.Request, error) {
	if err := connection.SetDeadline(time.Now().Add(pageBrokerTestTimeout)); err != nil {
		return nil, err
	}
	var size uint32
	if err := binary.Read(connection, binary.BigEndian, &size); err != nil {
		return nil, err
	}
	message := make([]byte, size)
	if _, err := io.ReadFull(connection, message); err != nil {
		return nil, err
	}
	request := new(pagebroker.Request)
	if err := proto.Unmarshal(message, request); err != nil {
		return nil, err
	}
	return request, nil
}

func replyPageBrokerTest(connection net.Conn, request *pagebroker.Request, response *pagebroker.Response) error {
	response.RequestId = request.RequestId
	response.TransactionId = request.TransactionId
	message, err := proto.Marshal(response)
	if err != nil {
		return err
	}
	header := make([]byte, 4)
	binary.BigEndian.PutUint32(header, uint32(len(message)))
	if request.GetRequestBrokerPidfd() && (response.GetDirectCheckpointDirectory() != nil || response.GetStagedCheckpointDirectory() != nil ||
		response.GetDirectRestoreReady() != nil || response.GetStagedRestoreDirectory() != nil) {
		fd, err := unix.PidfdOpen(os.Getpid(), 0)
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		if _, _, err := connection.(*net.UnixConn).WriteMsgUnix(header, unix.UnixRights(fd), nil); err != nil {
			return err
		}
	} else if _, err := connection.Write(header); err != nil {
		return err
	}
	_, err = connection.Write(message)
	return err
}

func waitPageBrokerTest(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(pageBrokerTestTimeout):
		t.Fatal("PageBroker test server did not finish")
	}
}

func TestCheckpointPreparationFailure(t *testing.T) {
	// Supply only inspection data. Preparation and deferred cleanup use the real
	// client with forced failures. No runtime, CRIU, or GPU execution is tested.
	workingDirectory := t.TempDir()
	t.Chdir(workingDirectory)
	for _, format := range []string{"staged", "custom-storage"} {
		for _, outcome := range []struct{ preparation, cleanup string }{
			{"rejected", "confirmed"},
			{"rejected", "not-found"},
			{"rejected", "lost-reply"},
			{"lost-reply", "confirmed"},
			{"lost-reply", "not-found"},
			{"lost-reply", "lost-reply"},
		} {
			preparation, cleanup := outcome.preparation, outcome.cleanup
			t.Run(format+"/"+preparation+"/"+cleanup, func(t *testing.T) {
				listener := listenPageBroker(t)
				cfg := &types.AgentConfig{
					Storage:                types.StorageSpec{BasePath: t.TempDir()},
					PageBroker:             types.PageBrokerSpec{ControlSocketPath: listener.Addr().String()},
					CustomStorageAvailable: format == "custom-storage",
				}
				req := CheckpointRequest{
					ContentUID:             "content-uid",
					ContainerName:          "main",
					CustomStorageRequested: format == "custom-storage",
				}
				if format == "custom-storage" {
					procRoot := t.TempDir()
					require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "1234"), 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(procRoot, "1234", "maps"),
						[]byte("7f0000000000-7f0000100000 r-xp 00000000 00:3a 1 /usr/local/cuda-13.4/compat/libcuda.so.615.05.01\n"), 0o600))
					origProc := hostProcPath
					hostProcPath = procRoot
					t.Cleanup(func() { hostProcPath = origProc })
				}
				destination, err := nsmount.ResolveArtifactPath(cfg.Storage.BasePath, req.ContentUID, req.ContainerName)
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(context.Background(), pageBrokerTestTimeout)
				defer cancel()
				transactionID := ""
				exchange := func(phase string) error {
					connection, err := listener.Accept()
					if err != nil {
						return err
					}
					defer connection.Close()
					request, err := readPageBrokerTestRequest(connection)
					if err != nil {
						return err
					}
					response := &pagebroker.Response{}
					switch phase {
					case "prepare":
						received := request.GetPrepareStagedCheckpoint().GetDestination().GetFilesystem().GetDirectory()
						if format == "custom-storage" {
							received = request.GetPrepareDirectCheckpoint().GetDestination().GetFilesystem().GetDirectory()
						}
						transactionID = request.GetTransactionId()
						if received != destination || transactionID == "" {
							return fmt.Errorf("unexpected checkpoint preparation: %v", request)
						}
						if preparation == "lost-reply" {
							return nil
						}
						response.Result = &pagebroker.Response_Failure{Failure: &pagebroker.Failure{
							Code: pagebroker.Failure_STORAGE_ERROR.Enum(), Message: proto.String("storage unavailable"),
						}}
					case "abort":
						if request.GetAbort() == nil || request.GetTransactionId() != transactionID {
							return fmt.Errorf("expected Abort for %q, got %v", transactionID, request)
						}
						if cleanup == "lost-reply" {
							return nil
						}
						response.Result = &pagebroker.Response_AbortComplete{AbortComplete: &pagebroker.AbortComplete{}}
						if cleanup == "not-found" {
							response.Result = &pagebroker.Response_Failure{Failure: &pagebroker.Failure{Code: pagebroker.Failure_TRANSACTION_NOT_FOUND.Enum()}}
						}
					}
					return replyPageBrokerTest(connection, request, response)
				}
				server := make(chan error, 1)
				go func() {
					defer listener.Close()
					for _, phase := range []string{"prepare", "abort"} {
						if err := exchange(phase); err != nil {
							server <- err
							return
						}
					}
					server <- nil
				}()
				_, err = checkpoint(ctx, nil, logr.Discard(), req, cfg,
					func(context.Context, snapshotruntime.Runtime, logr.Logger, CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error) {
						state := &types.CheckpointContainerSnapshot{PID: -1, RootFS: workingDirectory}
						if format == "custom-storage" {
							state.CUDAHostPIDs = []int{1234}
							state.CUDANSPIDs = []int{12}
							state.GPUs = compat.GPUInfo{Devices: []compat.GPUDevice{{UUID: "GPU-source"}}}
						}
						return state, 0, nil
					})
				waitPageBrokerTest(t, server)
				require.ErrorContains(t, err, "while preparing PageBroker checkpoint")
				if preparation == "rejected" {
					assert.ErrorContains(t, err, "STORAGE_ERROR: storage unavailable")
				} else {
					assert.ErrorContains(t, err, "while preparing PageBroker checkpoint: read PageBroker response: EOF")
					assert.ErrorIs(t, err, io.EOF)
				}
				switch cleanup {
				case "confirmed":
					assert.NotContains(t, err.Error(), "abort PageBroker checkpoint")
				case "not-found":
					// Already what Abort asked for, so not a cleanup failure.
					assert.NotContains(t, err.Error(), "abort PageBroker checkpoint")
					assert.NotContains(t, err.Error(), "TRANSACTION_NOT_FOUND")
				default:
					assert.ErrorContains(t, err, fmt.Sprintf("abort PageBroker checkpoint %q: read PageBroker response: EOF", transactionID))
					assert.ErrorIs(t, err, io.EOF)
				}
				_, needsRecovery := SuspendedSourceOf(err)
				assert.False(t, needsRecovery)
				for _, path := range []string{workingDirectory, cfg.Storage.BasePath} {
					entries, err := os.ReadDir(path)
					require.NoError(t, err)
					assert.Empty(t, entries, "preparation failure wrote checkpoint files in %s", path)
				}
			})
		}
	}
}

func TestConfigureCheckpointPreservesNativeAndCoordinatorParticipants(t *testing.T) {
	for _, coordinatorPIDs := range [][]int{{623}, {}} {
		t.Run(fmt.Sprint(coordinatorPIDs), func(t *testing.T) {
			directory := t.TempDir()
			identity := testCuInterposeIdentity()
			identity.PIDs = coordinatorPIDs
			state := &types.CheckpointContainerSnapshot{
				PID: 1001, RootFS: "/", NetNSInode: 7,
				CUDAHostPIDs: []int{1001, 1623}, CUDANSPIDs: []int{1, 623}, CuInterpose: identity,
			}
			_, _, err := configureCheckpoint(logr.Discard(), state,
				CheckpointRequest{ContentUID: "content", ContainerName: "main"}, &types.AgentConfig{}, directory, false)
			require.NoError(t, err)
			manifest, err := types.ReadManifest(directory)
			require.NoError(t, err)
			require.Equal(t, []int{1, 623}, manifest.CUDA.PIDs)
			require.Equal(t, identity, manifest.CuInterpose)
		})
	}
}

// Preparation changes shared state, so it runs only for coordinator participants and
// inside captureCheckpoint, whose errors Checkpoint treats as requiring source termination.
func TestCapturePreparesOnlyCoordinatorParticipants(t *testing.T) {
	for _, tc := range []struct {
		name            string
		coordinatorPIDs []int
		wantError       string
	}{
		// PID -1 makes preparation fail before any coordinator starts.
		{name: "coordinator", coordinatorPIDs: []int{1}, wantError: "prepare cuinterpose"},
		// The cancelled context stops at the native CUDA boundary without a helper.
		{name: "frontend only", coordinatorPIDs: []int{}, wantError: "CUDA checkpoint failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity := testCuInterposeIdentity()
			identity.PIDs = tc.coordinatorPIDs
			ctx, cancel := context.WithCancel(context.Background())
			if len(tc.coordinatorPIDs) == 0 {
				cancel()
			}
			defer cancel()
			_, err := captureCheckpoint(ctx, nil, &types.CRIUSettings{},
				&types.CheckpointManifest{CuInterpose: identity},
				&types.CheckpointContainerSnapshot{PID: -1, CUDAHostPIDs: []int{1}, CUDANSPIDs: []int{1}},
				t.TempDir(), "", logr.Discard(), nil)
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

func TestConfigureCheckpointRecordsCuInterposeSocketExclusion(t *testing.T) {
	cfg := &types.AgentConfig{Overlay: types.OverlaySettings{Exclusions: []string{"/var/cache"}}}
	_, data, err := configureCheckpoint(logr.Discard(), &types.CheckpointContainerSnapshot{PID: 42, RootFS: "/", NetNSInode: 7},
		CheckpointRequest{ContentUID: "content", ContainerName: "main"}, cfg, t.TempDir(), false)
	require.NoError(t, err)
	require.Equal(t, []string{"/var/cache", cuda.CuInterposeSocketPattern}, data.Overlay.Exclusions.Exclusions)
}

func TestCheckCuInterposeMountReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mounts    []types.MountInfo
		wantError bool
	}{
		{name: "read-only", mounts: []types.MountInfo{{MountPoint: podcontract.CuInterposeMountPath, ReadOnly: true}}},
		{name: "writable", mounts: []types.MountInfo{{MountPoint: podcontract.CuInterposeMountPath}}, wantError: true},
		{name: "writable nested", mounts: []types.MountInfo{{MountPoint: podcontract.CuInterposeMountPath + "/libcuinterpose.so"}}, wantError: true},
		{name: "delivered in image", mounts: []types.MountInfo{{MountPoint: "/models"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkCuInterposeMountReadOnly(tc.mounts)
			if tc.wantError {
				require.ErrorContains(t, err, "must be read-only")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCheckpointPageBrokerPrepareFailureDoesNotMutate(t *testing.T) {
	cfg := &types.AgentConfig{
		Storage:    types.StorageSpec{BasePath: t.TempDir()},
		PageBroker: types.PageBrokerSpec{ControlSocketPath: t.TempDir() + "/pagebroker.sock"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, err := checkpoint(ctx, checkpointPathRuntime{}, logr.Discard(), CheckpointRequest{
		ContentUID:    "content-uid",
		ContainerName: "main",
	}, cfg, func(context.Context, snapshotruntime.Runtime, logr.Logger, CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error) {
		return &types.CheckpointContainerSnapshot{}, 0, nil
	})
	require.ErrorContains(t, err, "while preparing PageBroker checkpoint")
	assert.NotContains(t, err.Error(), "abort PageBroker checkpoint")
	assert.Less(t, time.Since(start), 3*time.Second)
	_, needsRecovery := SuspendedSourceOf(err)
	assert.False(t, needsRecovery)
	assert.NoDirExists(t, filepath.Join(cfg.Storage.BasePath, "artifacts"))
}

func TestCheckpointBoundRejectsMalformedStoreIDBeforeDialing(t *testing.T) {
	cfg := &types.AgentConfig{
		Storage:    types.StorageSpec{BasePath: t.TempDir()},
		PageBroker: types.PageBrokerSpec{ControlSocketPath: filepath.Join(t.TempDir(), "pagebroker.sock")},
	}

	_, err := Checkpoint(context.Background(), checkpointPathRuntime{}, logr.Discard(), CheckpointRequest{
		ContentUID:    "content-uid",
		ContainerName: "main",
		StoreID:       "not-a-valid-store-id",
	}, cfg)
	require.ErrorContains(t, err, "validate storage binding")
	assert.NotContains(t, err.Error(), "prepare PageBroker checkpoint")
}

func TestCheckpointBoundSendsArtifactTarget(t *testing.T) {
	storeID := "store-v1-" + fmt.Sprintf("%064x", 1)
	target := &pagebroker.ArtifactTarget{
		StoreId:  storeID,
		Artifact: &pagebroker.ArtifactIdentity{ArtifactUid: "content-uid", ContainerName: "main"},
	}
	listener := listenPageBroker(t)
	server := make(chan error, 1)
	go func() {
		for i := 0; i < 2; i++ {
			connection, err := listener.Accept()
			if err != nil {
				server <- err
				return
			}
			request, err := readPageBrokerTestRequest(connection)
			if err != nil {
				connection.Close()
				server <- err
				return
			}
			response := &pagebroker.Response{}
			if i == 0 {
				prepare := request.GetPrepareStagedCheckpoint()
				if prepare == nil || !proto.Equal(prepare.GetTarget(), target) || prepare.GetDestination() != nil {
					connection.Close()
					server <- fmt.Errorf("wrong bound preparation: %v", request)
					return
				}
				response.Result = &pagebroker.Response_Failure{Failure: &pagebroker.Failure{
					Code: pagebroker.Failure_INVALID_REQUEST.Enum(), Message: proto.String("stop after target validation"),
				}}
			} else {
				if request.GetAbort() == nil {
					connection.Close()
					server <- fmt.Errorf("expected Abort: %v", request)
					return
				}
				response.Result = &pagebroker.Response_AbortComplete{AbortComplete: &pagebroker.AbortComplete{}}
			}
			err = replyPageBrokerTest(connection, request, response)
			connection.Close()
			if err != nil {
				server <- err
				return
			}
		}
		server <- nil
	}()
	cfg := &types.AgentConfig{PageBroker: types.PageBrokerSpec{ControlSocketPath: listener.Addr().String()}}
	ctx, cancel := context.WithTimeout(context.Background(), pageBrokerTestTimeout)
	defer cancel()
	// Inspection precedes preparation; stop at the broker before CUDA or CRIU executes.
	_, err := checkpoint(ctx, nil, logr.Discard(), CheckpointRequest{
		ContentUID: "content-uid", ContainerName: "main", StoreID: storeID,
	}, cfg, func(context.Context, snapshotruntime.Runtime, logr.Logger, CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error) {
		return &types.CheckpointContainerSnapshot{}, 0, nil
	})
	require.ErrorContains(t, err, "stop after target validation")
	waitPageBrokerTest(t, server)
}

// Recovery hands back exactly the GPU processes the capture found, so the
// failure has to carry them: a probe cannot tell "not a CUDA process" from a
// helper that failed, and an empty list would strand a suspended workload.
func TestSuspendedSourceOf(t *testing.T) {
	suspended, needsRecovery := SuspendedSourceOf(sourceNeedsRecovery(errors.New("capture failed"), []int{41, 42}, false, false))
	assert.True(t, needsRecovery)
	assert.Equal(t, []int{41, 42}, suspended.GPUPIDs)
	assert.False(t, suspended.CuInterposePrepared)

	_, needsRecovery = SuspendedSourceOf(errors.New("prepare failed"))
	assert.False(t, needsRecovery, "a failure before the source was touched needs no recovery")

	cpuOnly, needsRecovery := SuspendedSourceOf(sourceNeedsRecovery(errors.New("capture failed"), nil, false, false))
	assert.True(t, needsRecovery)
	assert.Empty(t, cpuOnly.GPUPIDs, "a CPU-only capture still needs recovery, with no GPUs to hand back")

	// Multi-GPU preparation removes the tree's shared mappings, which nothing restores.
	multiGPU, needsRecovery := SuspendedSourceOf(sourceNeedsRecovery(errors.New("capture failed"), []int{41}, true, false))
	assert.True(t, needsRecovery)
	assert.True(t, multiGPU.CuInterposePrepared)
}

// TestCheckpointCommitFailureReleasesOnlySettledFailures drives a completed dump
// into a failed commit and records what the broker is asked to do next. The dump
// itself is stubbed: the decision under test is the deferred cleanup's.
func TestCheckpointCommitFailureReleasesOnlySettledFailures(t *testing.T) {
	workingDirectory := t.TempDir()
	t.Chdir(workingDirectory)
	for _, tc := range []struct {
		name      string
		code      pagebroker.Failure_Code
		wantAbort bool
	}{
		{"storage error keeps the staged pages", pagebroker.Failure_STORAGE_ERROR, false},
		{"outcome unknown keeps the staged pages", pagebroker.Failure_OUTCOME_UNKNOWN, false},
		{"conflict releases them", pagebroker.Failure_TRANSACTION_CONFLICT, true},
		{"insufficient storage releases them", pagebroker.Failure_INSUFFICIENT_STORAGE, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener := listenPageBroker(t)
			imageDirectory := t.TempDir()
			cfg := &types.AgentConfig{
				Storage:    types.StorageSpec{BasePath: t.TempDir()},
				PageBroker: types.PageBrokerSpec{ControlSocketPath: listener.Addr().String()},
			}
			req := CheckpointRequest{ContentUID: "content-uid", ContainerName: "main"}
			ctx, cancel := context.WithTimeout(context.Background(), pageBrokerTestTimeout)
			defer cancel()

			seen := make(chan string, 8)
			served := make(chan error, 1)
			go func() {
				for {
					connection, err := listener.Accept()
					if err != nil {
						served <- nil
						return
					}
					request, err := readPageBrokerTestRequest(connection)
					if err != nil {
						_ = connection.Close()
						served <- err
						return
					}
					response := &pagebroker.Response{}
					switch {
					case request.GetPrepareStagedCheckpoint() != nil:
						seen <- "prepare"
						response.Result = &pagebroker.Response_StagedCheckpointDirectory{
							StagedCheckpointDirectory: &pagebroker.StagedCheckpointDirectory{ImageDirectory: &imageDirectory},
						}
					case request.GetCommit() != nil:
						seen <- "commit"
						response.Result = &pagebroker.Response_Failure{Failure: &pagebroker.Failure{
							Code: tc.code.Enum(), Message: proto.String("commit refused"),
						}}
					case request.GetAbort() != nil:
						seen <- "abort"
						response.Result = &pagebroker.Response_AbortComplete{AbortComplete: &pagebroker.AbortComplete{}}
					default:
						_ = connection.Close()
						served <- fmt.Errorf("unexpected request %v", request)
						return
					}
					err = replyPageBrokerTest(connection, request, response)
					_ = connection.Close()
					if err != nil {
						served <- err
						return
					}
				}
			}()

			originalCapture := captureCheckpointFunc
			t.Cleanup(func() { captureCheckpointFunc = originalCapture })
			captureCheckpointFunc = func(context.Context, *criurpc.CriuOpts, *types.CRIUSettings, *types.CheckpointManifest,
				*types.CheckpointContainerSnapshot, string, string, logr.Logger, *pagebroker.CustomStorageExecution,
			) (*checkpointPhaseTimings, error) {
				return &checkpointPhaseTimings{}, nil
			}

			_, err := checkpoint(ctx, nil, logr.Discard(), req, cfg,
				func(context.Context, snapshotruntime.Runtime, logr.Logger, CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error) {
					return &types.CheckpointContainerSnapshot{PID: -1, RootFS: workingDirectory}, 0, nil
				})
			require.Equal(t, StepCommitCheckpoint, StepOf(err), "the failure must name the commit step")
			_ = listener.Close()
			waitPageBrokerTest(t, served)
			close(seen)

			var phases []string
			for phase := range seen {
				phases = append(phases, phase)
			}
			want := []string{"prepare", "commit"}
			if tc.wantAbort {
				want = append(want, "abort")
			}
			assert.Equal(t, want, phases, "a completed dump must not be released for a retryable failure")
		})
	}
}

// A completed dump whose commit cannot reach the broker must keep its staged
// pages. The abort runs on its own context, so it would reach the broker even
// though the capture's is dead — which is what makes releasing here a real risk
// rather than a theoretical one.
func TestCheckpointKeepsStagingWhenTheCommitCannotDial(t *testing.T) {
	workingDirectory := t.TempDir()
	t.Chdir(workingDirectory)
	listener := listenPageBroker(t)
	imageDirectory := t.TempDir()
	cfg := &types.AgentConfig{
		Storage:    types.StorageSpec{BasePath: t.TempDir()},
		PageBroker: types.PageBrokerSpec{ControlSocketPath: listener.Addr().String()},
	}
	req := CheckpointRequest{ContentUID: "content-uid", ContainerName: "main"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	seen := make(chan string, 8)
	served := make(chan error, 1)
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				served <- nil
				return
			}
			request, err := readPageBrokerTestRequest(connection)
			if err != nil {
				_ = connection.Close()
				served <- err
				return
			}
			response := &pagebroker.Response{}
			switch {
			case request.GetPrepareStagedCheckpoint() != nil:
				seen <- "prepare"
				response.Result = &pagebroker.Response_StagedCheckpointDirectory{
					StagedCheckpointDirectory: &pagebroker.StagedCheckpointDirectory{ImageDirectory: &imageDirectory},
				}
			case request.GetAbort() != nil:
				seen <- "abort"
				response.Result = &pagebroker.Response_AbortComplete{AbortComplete: &pagebroker.AbortComplete{}}
			default:
				seen <- "unexpected"
				response.Result = &pagebroker.Response_AbortComplete{AbortComplete: &pagebroker.AbortComplete{}}
			}
			err = replyPageBrokerTest(connection, request, response)
			_ = connection.Close()
			if err != nil {
				served <- err
				return
			}
		}
	}()

	originalCapture := captureCheckpointFunc
	t.Cleanup(func() { captureCheckpointFunc = originalCapture })
	captureCheckpointFunc = func(context.Context, *criurpc.CriuOpts, *types.CRIUSettings, *types.CheckpointManifest,
		*types.CheckpointContainerSnapshot, string, string, logr.Logger, *pagebroker.CustomStorageExecution,
	) (*checkpointPhaseTimings, error) {
		// The dump completes just as the capture's context dies, so the commit
		// that follows cannot dial.
		cancel()
		return &checkpointPhaseTimings{}, nil
	}

	_, err := checkpoint(ctx, nil, logr.Discard(), req, cfg,
		func(context.Context, snapshotruntime.Runtime, logr.Logger, CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error) {
			return &types.CheckpointContainerSnapshot{PID: -1, RootFS: workingDirectory}, 0, nil
		})
	require.Equal(t, StepCommitCheckpoint, StepOf(err), "the failure must name the commit step")
	_ = listener.Close()
	waitPageBrokerTest(t, served)
	close(seen)

	var phases []string
	for phase := range seen {
		phases = append(phases, phase)
	}
	assert.Equal(t, []string{"prepare"}, phases, "a dump the broker never heard about must not be released")
}

// TestCheckpointCustomStorageOptInIsolation proves that CustomStorage is
// strictly per-Pod opt-in:
//   - Without opt-in, a GPU Pod on a CustomStorage-capable node stays on the
//     driver-managed path (PrepareStagedCheckpoint, nil GPU execution,
//     manifest.CUDA.CustomStorage == false), identical to a node without
//     CustomStorage.
//   - With opt-in, a node lacking CustomStorage fails before touching the Pod.
//   - With opt-in, a CUDA process mapping a < 615 libcuda.so fails before
//     dialing PageBroker with ErrCustomStorageDriverMismatch.
//   - With opt-in and a >= 615 libcuda.so in /proc/<pid>/maps, checkpoint uses
//     PageBroker CustomStorage and records the verified driver path.
func TestCheckpointCustomStorageOptInIsolation(t *testing.T) {
	t.Run("non-opt-in GPU pod stays on driver-managed path even when CustomStorageAvailable is true", func(t *testing.T) {
		workingDirectory := t.TempDir()
		t.Chdir(workingDirectory)
		// Give PID 777 a host 595 libcuda.so mapping (which would fail CustomStorage
		// UMD verification if CustomStorage were wrongly entered).
		procRoot := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "777"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(procRoot, "777", "maps"),
			[]byte("7f0000000000-7f0000100000 r-xp 00000000 08:01 1 /usr/lib/x86_64-linux-gnu/libcuda.so.595.00.00\n"), 0o600))
		origProc := hostProcPath
		hostProcPath = procRoot
		t.Cleanup(func() { hostProcPath = origProc })

		listener := listenPageBroker(t)
		imageDirectory := t.TempDir()
		cfg := &types.AgentConfig{
			Storage:                types.StorageSpec{BasePath: t.TempDir()},
			PageBroker:             types.PageBrokerSpec{ControlSocketPath: listener.Addr().String()},
			CustomStorageAvailable: true,
		}
		req := CheckpointRequest{
			ContentUID:             "content-uid",
			ContainerName:          "main",
			CustomStorageRequested: false,
			CustomStorageLibDir:    "/opt/cuda-compat",
		}
		ctx, cancel := context.WithTimeout(context.Background(), pageBrokerTestTimeout)
		defer cancel()

		var sawStaged, sawDirect bool
		served := make(chan error, 1)
		go func() {
			for i := 0; i < 2; i++ {
				connection, err := listener.Accept()
				if err != nil {
					served <- err
					return
				}
				request, err := readPageBrokerTestRequest(connection)
				if err != nil {
					_ = connection.Close()
					served <- err
					return
				}
				response := &pagebroker.Response{}
				switch {
				case request.GetPrepareStagedCheckpoint() != nil:
					sawStaged = true
					response.Result = &pagebroker.Response_StagedCheckpointDirectory{
						StagedCheckpointDirectory: &pagebroker.StagedCheckpointDirectory{ImageDirectory: &imageDirectory},
					}
				case request.GetPrepareDirectCheckpoint() != nil:
					sawDirect = true
					response.Result = &pagebroker.Response_Failure{Failure: &pagebroker.Failure{
						Code: pagebroker.Failure_INVALID_REQUEST.Enum(), Message: proto.String("unexpected direct GPU prepare"),
					}}
				case request.GetCommit() != nil:
					response.Result = &pagebroker.Response_CommitComplete{CommitComplete: &pagebroker.CommitComplete{}}
				default:
					_ = connection.Close()
					served <- fmt.Errorf("unexpected request: %v", request)
					return
				}
				err = replyPageBrokerTest(connection, request, response)
				_ = connection.Close()
				if err != nil {
					served <- err
					return
				}
			}
			served <- nil
		}()

		var capturedManifest *types.CheckpointManifest
		var capturedGPU *pagebroker.CustomStorageExecution
		var capturedJobFile string
		originalCapture := captureCheckpointFunc
		t.Cleanup(func() { captureCheckpointFunc = originalCapture })
		captureCheckpointFunc = func(_ context.Context, _ *criurpc.CriuOpts, _ *types.CRIUSettings, data *types.CheckpointManifest,
			_ *types.CheckpointContainerSnapshot, _ string, cudaJobFile string, _ logr.Logger, gpu *pagebroker.CustomStorageExecution,
		) (*checkpointPhaseTimings, error) {
			capturedManifest = data
			capturedJobFile = cudaJobFile
			capturedGPU = gpu
			return &checkpointPhaseTimings{}, nil
		}

		// Create a real dummy job file in the fake rootfs to prove the non-opt-in
		// path still runs StageJobFile and passes it to captureCheckpointFunc.
		rootFS := t.TempDir()
		jobFile := filepath.Join(rootFS, podcontract.CUDAJobFilePath)
		require.NoError(t, os.MkdirAll(filepath.Dir(jobFile), 0o700))
		require.NoError(t, os.WriteFile(jobFile, []byte("job-state"), 0o600))
		_, err := checkpoint(ctx, nil, logr.Discard(), req, cfg,
			func(context.Context, snapshotruntime.Runtime, logr.Logger, CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error) {
				return &types.CheckpointContainerSnapshot{
					PID:          777,
					RootFS:       rootFS,
					CUDAHostPIDs: []int{777},
					CUDANSPIDs:   []int{1},
					GPUs:         compat.GPUInfo{Devices: []compat.GPUDevice{{UUID: "GPU-source"}}},
				}, 0, nil
			})
		require.NoError(t, err)
		waitPageBrokerTest(t, served)

		assert.True(t, sawStaged, "non-opt-in Pod must use PrepareStagedCheckpoint")
		assert.False(t, sawDirect, "non-opt-in Pod must never use PrepareDirectCheckpoint")
		assert.Nil(t, capturedGPU, "non-opt-in Pod must not pass a PageBroker GPU execution")
		assert.Equal(t, jobFile, capturedJobFile, "non-opt-in Pod must stage and pass the CUDA job file")
		require.NotNil(t, capturedManifest)
		assert.False(t, capturedManifest.CUDA.CustomStorage)
		assert.Empty(t, capturedManifest.CUDA.CustomStorageDriverPaths)
	})

	t.Run("opt-in on node without CustomStorage fails before inspection or PageBroker", func(t *testing.T) {
		cfg := &types.AgentConfig{
			Storage:                types.StorageSpec{BasePath: t.TempDir()},
			PageBroker:             types.PageBrokerSpec{ControlSocketPath: filepath.Join(t.TempDir(), "unused.sock")},
			CustomStorageAvailable: false,
		}
		inspected := false
		_, err := checkpoint(context.Background(), nil, logr.Discard(), CheckpointRequest{
			ContentUID:             "content-uid",
			ContainerName:          "main",
			CustomStorageRequested: true,
		}, cfg, func(context.Context, snapshotruntime.Runtime, logr.Logger, CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error) {
			inspected = true
			return &types.CheckpointContainerSnapshot{}, 0, nil
		})
		require.ErrorIs(t, err, ErrCustomStorageUnavailable)
		assert.False(t, inspected)
	})

	t.Run("opt-in with host 595 UMD fails before dialing PageBroker", func(t *testing.T) {
		procRoot := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "5950"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(procRoot, "5950", "maps"),
			[]byte("7f0000000000-7f0000100000 r-xp 00000000 08:01 1 /usr/lib/x86_64-linux-gnu/libcuda.so.595.00.00\n"), 0o600))
		origProc := hostProcPath
		hostProcPath = procRoot
		t.Cleanup(func() { hostProcPath = origProc })

		cfg := &types.AgentConfig{
			Storage:                types.StorageSpec{BasePath: t.TempDir()},
			PageBroker:             types.PageBrokerSpec{ControlSocketPath: filepath.Join(t.TempDir(), "never-dialed.sock")},
			CustomStorageAvailable: true,
		}
		_, err := checkpoint(context.Background(), nil, logr.Discard(), CheckpointRequest{
			ContentUID:             "content-uid",
			ContainerName:          "main",
			CustomStorageRequested: true,
		}, cfg, func(context.Context, snapshotruntime.Runtime, logr.Logger, CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error) {
			return &types.CheckpointContainerSnapshot{
				PID:          5950,
				RootFS:       t.TempDir(),
				CUDAHostPIDs: []int{5950},
				CUDANSPIDs:   []int{1},
				GPUs:         compat.GPUInfo{Devices: []compat.GPUDevice{{UUID: "GPU-source"}}},
			}, 0, nil
		})
		require.ErrorIs(t, err, cuda.ErrCustomStorageDriverMismatch)
		assert.ErrorContains(t, err, "595")
		_, needsRecovery := SuspendedSourceOf(err)
		assert.False(t, needsRecovery, "UMD mismatch must fail before locking or suspending the source")
	})

	t.Run("opt-in with 615 UMD uses PageBroker CustomStorage and records driver path", func(t *testing.T) {
		workingDirectory := t.TempDir()
		t.Chdir(workingDirectory)
		const compatPath = "/usr/local/cuda-13.4/compat/libcuda.so.615.05.01"
		procRoot := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "6150"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(procRoot, "6150", "maps"),
			[]byte("7f0000000000-7f0000100000 r-xp 00000000 00:3a 1 "+compatPath+"\n"), 0o600))
		origProc := hostProcPath
		hostProcPath = procRoot
		t.Cleanup(func() { hostProcPath = origProc })

		listener := listenPageBroker(t)
		imageDirectory := t.TempDir()
		cfg := &types.AgentConfig{
			Storage:                types.StorageSpec{BasePath: t.TempDir()},
			PageBroker:             types.PageBrokerSpec{ControlSocketPath: listener.Addr().String()},
			CustomStorageAvailable: true,
		}
		req := CheckpointRequest{
			ContentUID:             "content-uid",
			ContainerName:          "main",
			CustomStorageRequested: true,
		}
		ctx, cancel := context.WithTimeout(context.Background(), pageBrokerTestTimeout)
		defer cancel()

		var sawDirect bool
		served := make(chan error, 1)
		go func() {
			for i := 0; i < 2; i++ {
				connection, err := listener.Accept()
				if err != nil {
					served <- err
					return
				}
				request, err := readPageBrokerTestRequest(connection)
				if err != nil {
					_ = connection.Close()
					served <- err
					return
				}
				response := &pagebroker.Response{}
				switch {
				case request.GetPrepareDirectCheckpoint() != nil:
					sawDirect = true
					response.Result = &pagebroker.Response_DirectCheckpointDirectory{
						DirectCheckpointDirectory: &pagebroker.DirectCheckpointDirectory{ImageDirectory: &imageDirectory},
					}
				case request.GetCommit() != nil:
					response.Result = &pagebroker.Response_CommitComplete{CommitComplete: &pagebroker.CommitComplete{}}
				default:
					_ = connection.Close()
					served <- fmt.Errorf("unexpected request: %v", request)
					return
				}
				err = replyPageBrokerTest(connection, request, response)
				_ = connection.Close()
				if err != nil {
					served <- err
					return
				}
			}
			served <- nil
		}()

		var capturedManifest *types.CheckpointManifest
		var capturedGPU *pagebroker.CustomStorageExecution
		var capturedJobFile string
		originalCapture := captureCheckpointFunc
		t.Cleanup(func() { captureCheckpointFunc = originalCapture })
		captureCheckpointFunc = func(_ context.Context, _ *criurpc.CriuOpts, _ *types.CRIUSettings, data *types.CheckpointManifest,
			_ *types.CheckpointContainerSnapshot, _ string, cudaJobFile string, _ logr.Logger, gpu *pagebroker.CustomStorageExecution,
		) (*checkpointPhaseTimings, error) {
			capturedManifest = data
			capturedJobFile = cudaJobFile
			capturedGPU = gpu
			return &checkpointPhaseTimings{}, nil
		}

		rootFS := t.TempDir()
		jobFile := filepath.Join(rootFS, podcontract.CUDAJobFilePath)
		require.NoError(t, os.MkdirAll(filepath.Dir(jobFile), 0o700))
		require.NoError(t, os.WriteFile(jobFile, []byte("job-state"), 0o600))

		_, err := checkpoint(ctx, nil, logr.Discard(), req, cfg,
			func(context.Context, snapshotruntime.Runtime, logr.Logger, CheckpointRequest) (*types.CheckpointContainerSnapshot, time.Duration, error) {
				return &types.CheckpointContainerSnapshot{
					PID:          6150,
					RootFS:       rootFS,
					CUDAHostPIDs: []int{6150},
					CUDANSPIDs:   []int{1},
					GPUs:         compat.GPUInfo{Devices: []compat.GPUDevice{{UUID: "GPU-source"}}},
				}, 0, nil
			})
		require.NoError(t, err)
		waitPageBrokerTest(t, served)

		assert.True(t, sawDirect, "opt-in 615 Pod must use PrepareDirectCheckpoint")
		assert.NotNil(t, capturedGPU, "opt-in 615 Pod must receive a PageBroker GPU execution")
		assert.Empty(t, capturedJobFile, "CustomStorage capture must skip staging a CUDA job file")
		require.NotNil(t, capturedManifest)
		assert.True(t, capturedManifest.CUDA.CustomStorage)
		assert.Equal(t, []string{compatPath}, capturedManifest.CUDA.CustomStorageDriverPaths)
	})
}

type inspectFixtureRuntime struct {
	checkpointPathRuntime
	pid int
}

func (r inspectFixtureRuntime) ResolveContainer(context.Context, string) (int, *specs.Spec, error) {
	return r.pid, &specs.Spec{}, nil
}

func (r inspectFixtureRuntime) ResolveContainerImageID(context.Context, string) (string, error) {
	return "sha256:fixture", nil
}

func writeInspectProcEntry(t *testing.T, procRoot string, hostPID, nsPID int, maps string) {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(hostPID))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	status := fmt.Sprintf("Name:\tworker\nPPid:\t1\nNSpid:\t%d\t%d\n", hostPID, nsPID)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "maps"), []byte(maps), 0o600))
}

func newInspectFixtureDeps(procRoot, helperBinary, rootFS string, treePIDs []int) containerHostDeps {
	return containerHostDeps{
		procRoot:      procRoot,
		helperBinary:  helperBinary,
		resolveCgroup: func(int) (string, error) { return "", nil },
		getRootFS:     func(int) (string, error) { return rootFS, nil },
		getUpperDir:   func(int) (string, error) { return rootFS, nil },
		readMountInfo: func(int) ([]types.MountInfo, error) { return nil, nil },
		getNetNSInode: func(int) (uint64, error) { return 42, nil },
		processTree:   func(int) []int { return treePIDs },
		resolveGPUs: func(context.Context, string, int, *specs.Spec, CheckpointRequest, logr.Logger) (compat.GPUInfo, map[string]string, time.Duration, error) {
			return compat.GPUInfo{Devices: []compat.GPUDevice{{UUID: "GPU-source"}}}, map[string]string{}, 0, nil
		},
	}
}

func TestInspectContainerCustomStorageHelperAndDriverGating(t *testing.T) {
	const (
		maps595 = "7f0000000000-7f0000100000 r-xp 00000000 08:01 1 /usr/lib/x86_64-linux-gnu/libcuda.so.595.00.00\n"
		maps615 = "7f0000000000-7f0000100000 r-xp 00000000 00:3a 2 /usr/local/cuda-13.4/compat/libcuda.so.615.05.01\n"
		mapsCPU = "7f0000000000-7f0000100000 r-xp 00000000 08:01 3 /usr/bin/python3\n"
	)

	makeFakeHelper := func(t *testing.T, matchPID int) (string, string) {
		t.Helper()
		dir := t.TempDir()
		logFile := filepath.Join(dir, "helper.log")
		helper := filepath.Join(dir, "fake-helper")
		// Record "<pid>|<LD_LIBRARY_PATH>" for every probe and return a restore
		// TID only for matchPID (0 matches none).
		script := fmt.Sprintf(`#!/bin/sh
pid=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--pid" ]; then
    shift
    pid="$1"
  fi
  shift
done
printf '%%s|%%s\n' "$pid" "${LD_LIBRARY_PATH-UNSET}" >> %q
if [ "$pid" = "%d" ]; then
  echo 999
  exit 0
fi
exit 1
`, logFile, matchPID)
		require.NoError(t, os.WriteFile(helper, []byte(script), 0o755))
		return helper, logFile
	}

	t.Run("non-opt-in inspectContainer never passes CustomStorageLibDir to helper", func(t *testing.T) {
		t.Setenv("LD_LIBRARY_PATH", "/host/lib")
		helper, logFile := makeFakeHelper(t, 101)
		procRoot := t.TempDir()
		writeInspectProcEntry(t, procRoot, 100, 1, mapsCPU)
		writeInspectProcEntry(t, procRoot, 101, 2, maps595)

		// Even when CustomStorageLibDir points to a missing path, non-opt-in
		// Pods ignore it completely and keep working on the host UMD.
		deps := newInspectFixtureDeps(procRoot, helper, t.TempDir(), []int{100, 101})
		state, _, err := inspectContainerWithDeps(context.Background(), inspectFixtureRuntime{pid: 100}, logr.Discard(), CheckpointRequest{
			ContainerID:            "ctr-1",
			CustomStorageRequested: false,
			CustomStorageLibDir:    filepath.Join(t.TempDir(), "missing-compat"),
		}, deps)
		require.NoError(t, err)
		assert.Equal(t, []int{101}, state.CUDAHostPIDs)
		assert.Equal(t, []int{2}, state.CUDANSPIDs)
		assert.Equal(t, "/host/lib", os.Getenv("LD_LIBRARY_PATH"))

		data, err := os.ReadFile(logFile)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"100|/host/lib",
			"101|/host/lib",
		}, strings.Split(strings.TrimSpace(string(data)), "\n"))
	})

	t.Run("opt-in inspectContainer passes CustomStorageLibDir only to child helper", func(t *testing.T) {
		t.Setenv("LD_LIBRARY_PATH", "/host/lib")
		helper, logFile := makeFakeHelper(t, 201)
		compatDir := t.TempDir()
		procRoot := t.TempDir()
		writeInspectProcEntry(t, procRoot, 200, 1, mapsCPU)
		writeInspectProcEntry(t, procRoot, 201, 10, maps615)

		deps := newInspectFixtureDeps(procRoot, helper, t.TempDir(), []int{200, 201})
		state, _, err := inspectContainerWithDeps(context.Background(), inspectFixtureRuntime{pid: 200}, logr.Discard(), CheckpointRequest{
			ContainerID:            "ctr-2",
			CustomStorageRequested: true,
			CustomStorageLibDir:    compatDir,
		}, deps)
		require.NoError(t, err)
		assert.Equal(t, []int{201}, state.CUDAHostPIDs)
		assert.Equal(t, []int{10}, state.CUDANSPIDs)
		assert.Equal(t, "/host/lib", os.Getenv("LD_LIBRARY_PATH"))

		data, err := os.ReadFile(logFile)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"200|" + compatDir + ":/host/lib",
			"201|" + compatDir + ":/host/lib",
		}, strings.Split(strings.TrimSpace(string(data)), "\n"))
	})

	t.Run("opt-in rejects mixed 615 and 595 processes before running helper", func(t *testing.T) {
		t.Setenv("LD_LIBRARY_PATH", "/host/lib")
		// Helper would detect PID 301 (615) and miss PID 302 (595).
		helper, logFile := makeFakeHelper(t, 301)
		compatDir := t.TempDir()
		procRoot := t.TempDir()
		writeInspectProcEntry(t, procRoot, 300, 1, mapsCPU)
		writeInspectProcEntry(t, procRoot, 301, 2, maps615)
		writeInspectProcEntry(t, procRoot, 302, 3, maps595)

		deps := newInspectFixtureDeps(procRoot, helper, t.TempDir(), []int{300, 301, 302})
		_, _, err := inspectContainerWithDeps(context.Background(), inspectFixtureRuntime{pid: 300}, logr.Discard(), CheckpointRequest{
			ContainerID:            "ctr-3",
			CustomStorageRequested: true,
			CustomStorageLibDir:    compatDir,
		}, deps)
		require.ErrorIs(t, err, cuda.ErrCustomStorageDriverMismatch)
		assert.ErrorContains(t, err, "302")
		assert.ErrorContains(t, err, "595")
		// Fail-closed ordering: helper must not even be invoked once maps reveal a 595 process.
		_, statErr := os.Stat(logFile)
		assert.True(t, os.IsNotExist(statErr), "helper must not run after pre-probe maps check fails")
	})

	t.Run("opt-in fails with ErrCustomStorageUnavailable when LIB_DIR is missing and succeeds once it appears", func(t *testing.T) {
		t.Setenv("LD_LIBRARY_PATH", "/host/lib")
		helper, logFile := makeFakeHelper(t, 601)
		compatDir := filepath.Join(t.TempDir(), "late-compat")

		// Startup validation accepts the path even before the directory exists.
		cfg := &types.AgentConfig{
			Storage:             types.StorageSpec{Type: "pvc", BasePath: types.CheckpointBasePath},
			PageBroker:          types.PageBrokerSpec{ControlSocketPath: "/pagebroker/control/pagebroker.sock"},
			Restore:             types.RestoreSpec{TimeoutSeconds: 60},
			CustomStorageLibDir: compatDir,
		}
		require.NoError(t, cfg.Validate())

		procRoot := t.TempDir()
		writeInspectProcEntry(t, procRoot, 600, 1, mapsCPU)
		writeInspectProcEntry(t, procRoot, 601, 2, maps615)
		deps := newInspectFixtureDeps(procRoot, helper, t.TempDir(), []int{600, 601})

		// While missing, opt-in capture fails cleanly without invoking helper.
		_, _, err := inspectContainerWithDeps(context.Background(), inspectFixtureRuntime{pid: 600}, logr.Discard(), CheckpointRequest{
			ContainerID:            "ctr-6a",
			CustomStorageRequested: true,
			CustomStorageLibDir:    cfg.CustomStorageLibDir,
		}, deps)
		require.ErrorIs(t, err, ErrCustomStorageUnavailable)
		assert.ErrorContains(t, err, "SNAPSHOT_CUSTOM_STORAGE_LIB_DIR")
		_, statErr := os.Stat(logFile)
		assert.True(t, os.IsNotExist(statErr), "helper must not run when LIB_DIR is missing")

		// Once the compat directory appears, opt-in capture succeeds.
		require.NoError(t, os.MkdirAll(compatDir, 0o755))
		state, _, err := inspectContainerWithDeps(context.Background(), inspectFixtureRuntime{pid: 600}, logr.Discard(), CheckpointRequest{
			ContainerID:            "ctr-6b",
			CustomStorageRequested: true,
			CustomStorageLibDir:    cfg.CustomStorageLibDir,
		}, deps)
		require.NoError(t, err)
		assert.Equal(t, []int{601}, state.CUDAHostPIDs)
		assert.Equal(t, []int{2}, state.CUDANSPIDs)

		data, readErr := os.ReadFile(logFile)
		require.NoError(t, readErr)
		assert.Equal(t, []string{
			"600|" + compatDir + ":/host/lib",
			"601|" + compatDir + ":/host/lib",
		}, strings.Split(strings.TrimSpace(string(data)), "\n"))
	})

	t.Run("opt-in fails with ErrCustomStorageUnavailable when LIB_DIR is permanently missing or not a directory", func(t *testing.T) {
		t.Setenv("LD_LIBRARY_PATH", "/host/lib")
		helper, logFile := makeFakeHelper(t, 701)
		procRoot := t.TempDir()
		writeInspectProcEntry(t, procRoot, 700, 1, mapsCPU)
		writeInspectProcEntry(t, procRoot, 701, 2, maps615)
		deps := newInspectFixtureDeps(procRoot, helper, t.TempDir(), []int{700, 701})

		missingDir := filepath.Join(t.TempDir(), "never-created")
		_, _, err := inspectContainerWithDeps(context.Background(), inspectFixtureRuntime{pid: 700}, logr.Discard(), CheckpointRequest{
			ContainerID:            "ctr-7a",
			CustomStorageRequested: true,
			CustomStorageLibDir:    missingDir,
		}, deps)
		require.ErrorIs(t, err, ErrCustomStorageUnavailable)
		assert.ErrorContains(t, err, "cannot be accessed")

		regularFile := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(regularFile, []byte("file"), 0o600))
		_, _, err = inspectContainerWithDeps(context.Background(), inspectFixtureRuntime{pid: 700}, logr.Discard(), CheckpointRequest{
			ContainerID:            "ctr-7b",
			CustomStorageRequested: true,
			CustomStorageLibDir:    regularFile,
		}, deps)
		require.ErrorIs(t, err, ErrCustomStorageUnavailable)
		assert.ErrorContains(t, err, "is not a directory")

		_, statErr := os.Stat(logFile)
		assert.True(t, os.IsNotExist(statErr), "helper must not run when LIB_DIR is unavailable")
	})

	t.Run("opt-in with undetected 615 process and unset LIB_DIR reports ErrCustomStorageNoCUDAProcesses", func(t *testing.T) {
		t.Setenv("LD_LIBRARY_PATH", "/host/lib")
		helper, logFile := makeFakeHelper(t, 0)
		procRoot := t.TempDir()
		writeInspectProcEntry(t, procRoot, 400, 1, mapsCPU)
		writeInspectProcEntry(t, procRoot, 401, 2, maps615)

		deps := newInspectFixtureDeps(procRoot, helper, t.TempDir(), []int{400, 401})
		_, _, err := inspectContainerWithDeps(context.Background(), inspectFixtureRuntime{pid: 400}, logr.Discard(), CheckpointRequest{
			ContainerID:            "ctr-4",
			CustomStorageRequested: true,
			CustomStorageLibDir:    "",
		}, deps)
		require.ErrorIs(t, err, cuda.ErrCustomStorageNoCUDAProcesses)
		assert.False(t, errors.Is(err, cuda.ErrCustomStorageDriverMismatch))
		assert.ErrorContains(t, err, "SNAPSHOT_CUSTOM_STORAGE_LIB_DIR is unset")

		data, readErr := os.ReadFile(logFile)
		require.NoError(t, readErr)
		assert.Equal(t, []string{
			"400|/host/lib",
			"401|/host/lib",
		}, strings.Split(strings.TrimSpace(string(data)), "\n"))
	})

	t.Run("opt-in with no CUDA processes reports ErrCustomStorageNoCUDAProcesses", func(t *testing.T) {
		t.Setenv("LD_LIBRARY_PATH", "/host/lib")
		helper, _ := makeFakeHelper(t, 0)
		compatDir := t.TempDir()
		procRoot := t.TempDir()
		writeInspectProcEntry(t, procRoot, 500, 1, mapsCPU)

		deps := newInspectFixtureDeps(procRoot, helper, t.TempDir(), []int{500})
		_, _, err := inspectContainerWithDeps(context.Background(), inspectFixtureRuntime{pid: 500}, logr.Discard(), CheckpointRequest{
			ContainerID:            "ctr-5",
			CustomStorageRequested: true,
			CustomStorageLibDir:    compatDir,
		}, deps)
		require.ErrorIs(t, err, cuda.ErrCustomStorageNoCUDAProcesses)
		assert.False(t, errors.Is(err, cuda.ErrCustomStorageDriverMismatch))
	})
}
