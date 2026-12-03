// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cuda

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeProcMaps(t *testing.T, procRoot string, pid int, content string) {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "maps"), []byte(content), 0o600))
}

func TestVerifyCustomStorageDriver(t *testing.T) {
	t.Run("accepts single process with 615 UMD", func(t *testing.T) {
		procRoot := t.TempDir()
		writeProcMaps(t, procRoot, 101, strings.Join([]string{
			"7f0000000000-7f0000100000 r-xp 00000000 00:3a 101 /usr/local/cuda-13.4/compat/libcuda.so.615.05.01",
			"7f0000100000-7f0000200000 r--p 00100000 00:3a 101 /usr/local/cuda-13.4/compat/libcuda.so.615.05.01",
			"7f0000300000-7f0000400000 r-xp 00000000 00:3a 102 /usr/local/cuda/lib64/libcudart.so.13.4.0",
			"7fff00000000-7fff00021000 rw-p 00000000 00:00 0   [stack]",
		}, "\n")+"\n")

		paths, err := VerifyCustomStorageDriver(procRoot, []int{101})
		require.NoError(t, err)
		assert.Equal(t, []string{"/usr/local/cuda-13.4/compat/libcuda.so.615.05.01"}, paths)
	})

	t.Run("accepts two-component version and newer major across multiple processes", func(t *testing.T) {
		procRoot := t.TempDir()
		writeProcMaps(t, procRoot, 201,
			"7f0000000000-7f0000100000 r-xp 00000000 00:3a 10 /opt/cuda compat/libcuda.so.615.12\n")
		writeProcMaps(t, procRoot, 202,
			"7f0000000000-7f0000100000 r-xp 00000000 00:3a 11 /usr/lib/x86_64-linux-gnu/libcuda.so.620.01.00 (deleted)\n")

		paths, err := VerifyCustomStorageDriver(procRoot, []int{201, 202})
		require.NoError(t, err)
		assert.Equal(t, []string{
			"/opt/cuda compat/libcuda.so.615.12",
			"/usr/lib/x86_64-linux-gnu/libcuda.so.620.01.00",
		}, paths)
	})

	t.Run("rejects empty CUDA PID list with no-CUDA-processes error", func(t *testing.T) {
		_, err := VerifyCustomStorageDriver(t.TempDir(), nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrCustomStorageNoCUDAProcesses)
		assert.False(t, errors.Is(err, ErrCustomStorageDriverMismatch))
	})

	for _, tc := range []struct {
		name string
		maps string
		want string
	}{
		{
			name: "rejects 595 host UMD",
			maps: "7f0000000000-7f0000100000 r-xp 00000000 08:01 10 /usr/lib/x86_64-linux-gnu/libcuda.so.595.00.00\n",
			want: "driver major 595",
		},
		{
			name: "rejects 614 UMD",
			maps: "7f0000000000-7f0000100000 r-xp 00000000 08:01 10 /usr/lib/x86_64-linux-gnu/libcuda.so.614.99.99\n",
			want: "driver major 614",
		},
		{
			name: "rejects unversioned soname libcuda.so.1",
			maps: "7f0000000000-7f0000100000 r-xp 00000000 08:01 10 /usr/lib/x86_64-linux-gnu/libcuda.so.1\n",
			want: "cannot be verified",
		},
		{
			name: "rejects bare libcuda.so",
			maps: "7f0000000000-7f0000100000 r-xp 00000000 08:01 10 /usr/lib/x86_64-linux-gnu/libcuda.so\n",
			want: "cannot be verified",
		},
		{
			name: "rejects non-numeric version suffix",
			maps: "7f0000000000-7f0000100000 r-xp 00000000 08:01 10 /usr/lib/libcuda.so.615.beta\n",
			want: "cannot be verified",
		},
		{
			name: "rejects process with no libcuda mapping",
			maps: "7f0000000000-7f0000100000 r-xp 00000000 08:01 10 /usr/local/cuda/lib64/libcudart.so.13.4.0\n",
			want: "no mapped libcuda.so",
		},
		{
			name: "rejects mixed 615 and 595 mappings in one process",
			maps: "7f0000000000-7f0000100000 r-xp 00000000 00:3a 10 /usr/local/cuda-13.4/compat/libcuda.so.615.05.01\n" +
				"7f0000200000-7f0000300000 r-xp 00000000 08:01 11 /usr/lib/x86_64-linux-gnu/libcuda.so.595.00.00\n",
			want: "driver major 595",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			procRoot := t.TempDir()
			writeProcMaps(t, procRoot, 301, tc.maps)
			_, err := VerifyCustomStorageDriver(procRoot, []int{301})
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrCustomStorageDriverMismatch)
			assert.ErrorContains(t, err, tc.want)
		})
	}

	t.Run("rejects when one of two CUDA processes maps 595", func(t *testing.T) {
		procRoot := t.TempDir()
		writeProcMaps(t, procRoot, 401,
			"7f0000000000-7f0000100000 r-xp 00000000 00:3a 10 /usr/local/cuda-13.4/compat/libcuda.so.615.05.01\n")
		writeProcMaps(t, procRoot, 402,
			"7f0000000000-7f0000100000 r-xp 00000000 08:01 11 /usr/lib/x86_64-linux-gnu/libcuda.so.595.00.00\n")

		_, err := VerifyCustomStorageDriver(procRoot, []int{401, 402})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrCustomStorageDriverMismatch)
		assert.ErrorContains(t, err, "402")
	})

	t.Run("returns read error when maps file is missing", func(t *testing.T) {
		_, err := VerifyCustomStorageDriver(t.TempDir(), []int{999})
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrCustomStorageDriverMismatch))
		assert.ErrorContains(t, err, "read memory maps")
	})
}

func TestFindIncompatibleCustomStorageDriver(t *testing.T) {
	procRoot := t.TempDir()
	// Non-CUDA parent process without libcuda.so is ignored.
	writeProcMaps(t, procRoot, 10, "7f0000000000-7f0000100000 r-xp 00000000 08:01 1 /usr/bin/python3\n")
	// Child process with host 595 UMD is caught.
	writeProcMaps(t, procRoot, 11, "7f0000000000-7f0000100000 r-xp 00000000 08:01 2 /usr/lib/x86_64-linux-gnu/libcuda.so.595.00.00\n")

	err := FindIncompatibleCustomStorageDriver(procRoot, []int{10, 11})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCustomStorageDriverMismatch)
	assert.ErrorContains(t, err, "595")
	assert.False(t, HasCompatibleCustomStorageDriver(procRoot, []int{10, 11}))

	// Compatible 615 process returns nil and is recognized as compatible.
	writeProcMaps(t, procRoot, 11, "7f0000000000-7f0000100000 r-xp 00000000 00:3a 2 /usr/local/cuda-13.4/compat/libcuda.so.615.05.01\n")
	assert.NoError(t, FindIncompatibleCustomStorageDriver(procRoot, []int{10, 11}))
	assert.True(t, HasCompatibleCustomStorageDriver(procRoot, []int{10, 11}))
}

func TestFilterProcessesWithLibraryDirScoping(t *testing.T) {
	dir := t.TempDir()
	recordFile := filepath.Join(dir, "env.log")
	fakeHelper := filepath.Join(dir, "fake-helper")
	script := "#!/bin/sh\nprintf '%s\\n' \"${LD_LIBRARY_PATH-UNSET}\" >> \"" + recordFile + "\"\necho 42\n"
	require.NoError(t, os.WriteFile(fakeHelper, []byte(script), 0o755))

	origHelper := HelperBinaryPath
	HelperBinaryPath = fakeHelper
	t.Cleanup(func() { HelperBinaryPath = origHelper })

	t.Setenv("LD_LIBRARY_PATH", "/host/lib")

	// Without libDir (non-opt-in Pod), LD_LIBRARY_PATH stays untouched.
	pids := FilterProcesses(context.Background(), []int{100}, logr.Discard())
	require.Equal(t, []int{100}, pids)

	// With libDir (opt-in Pod), only the child probe gets the compat directory prepended.
	pids = FilterProcessesWithLibraryDir(context.Background(), []int{101}, "/opt/cuda-compat", logr.Discard())
	require.Equal(t, []int{101}, pids)

	// The agent's own LD_LIBRARY_PATH must never be mutated.
	assert.Equal(t, "/host/lib", os.Getenv("LD_LIBRARY_PATH"))

	// A subsequent non-opt-in call still sees only the host LD_LIBRARY_PATH.
	pids = FilterProcesses(context.Background(), []int{102}, logr.Discard())
	require.Equal(t, []int{102}, pids)

	data, err := os.ReadFile(recordFile)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/host/lib",
		"/opt/cuda-compat:/host/lib",
		"/host/lib",
	}, strings.Split(strings.TrimSpace(string(data)), "\n"))
}

func TestPrependLibraryPath(t *testing.T) {
	assert.Equal(t, []string{"A=1", "LD_LIBRARY_PATH=/opt/compat"},
		prependLibraryPath([]string{"A=1"}, "/opt/compat"))
	assert.Equal(t, []string{"A=1", "LD_LIBRARY_PATH=/opt/compat"},
		prependLibraryPath([]string{"A=1", "LD_LIBRARY_PATH="}, "/opt/compat"))
	assert.Equal(t, []string{"A=1", "LD_LIBRARY_PATH=/opt/compat:/usr/lib"},
		prependLibraryPath([]string{"A=1", "LD_LIBRARY_PATH=/usr/lib"}, "/opt/compat"))
}
