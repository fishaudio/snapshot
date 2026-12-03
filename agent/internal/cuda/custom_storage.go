// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cuda

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// CustomStorageMinDriverMajor is the minimum CUDA user-mode driver (libcuda.so)
// major version required by PageBroker GPU CustomStorage (CUDA 13.4 / R615+).
const CustomStorageMinDriverMajor = 615

// ErrCustomStorageDriverMismatch reports that a source container opted into
// PageBroker GPU CustomStorage without every CUDA process mapping a libcuda.so
// user-mode driver of version CustomStorageMinDriverMajor or newer.
var ErrCustomStorageDriverMismatch = errors.New("custom storage driver version mismatch")

// ErrCustomStorageNoCUDAProcesses reports that a source container opted into
// PageBroker GPU CustomStorage, but no CUDA processes were detected for it
// (for example a CPU-only container or a forward-compat workload whose helper
// probe lacked SNAPSHOT_CUSTOM_STORAGE_LIB_DIR).
var ErrCustomStorageNoCUDAProcesses = errors.New("custom storage requested without detected CUDA processes")

// VerifyCustomStorageDriver checks /proc/<pid>/maps for every CUDA host PID and
// verifies that each process mapped at least one libcuda.so file whose driver
// major version is at least CustomStorageMinDriverMajor. It returns the sorted
// unique container-view paths of the verified libcuda.so mappings.
//
// Failing closed before PageBroker locks the process prevents a mismatched
// workload (for example running a host 595 UMD against a 615 PageBroker) from
// hanging in cuCheckpointProcessLock.
func VerifyCustomStorageDriver(procRoot string, hostPIDs []int) ([]string, error) {
	if len(hostPIDs) == 0 {
		return nil, fmt.Errorf("%w: custom storage was requested, but no CUDA processes were detected in the container",
			ErrCustomStorageNoCUDAProcesses)
	}
	verifiedPaths := map[string]struct{}{}
	for _, pid := range hostPIDs {
		paths, err := mappedLibCUDAPaths(filepath.Join(procRoot, strconv.Itoa(pid), "maps"))
		if err != nil {
			return nil, fmt.Errorf("read memory maps for CUDA process %d: %w", pid, err)
		}
		if len(paths) == 0 {
			return nil, fmt.Errorf("%w: CUDA process %d has no mapped libcuda.so; CustomStorage requires user-mode driver >= %d",
				ErrCustomStorageDriverMismatch, pid, CustomStorageMinDriverMajor)
		}
		for _, path := range paths {
			major, ok := parseLibCUDAMajorVersion(filepath.Base(path))
			if !ok {
				return nil, fmt.Errorf("%w: CUDA process %d mapped %q whose user-mode driver version cannot be verified as >= %d",
					ErrCustomStorageDriverMismatch, pid, path, CustomStorageMinDriverMajor)
			}
			if major < CustomStorageMinDriverMajor {
				return nil, fmt.Errorf("%w: CUDA process %d mapped %q (driver major %d); CustomStorage requires user-mode driver >= %d",
					ErrCustomStorageDriverMismatch, pid, path, major, CustomStorageMinDriverMajor)
			}
			verifiedPaths[path] = struct{}{}
		}
	}
	result := make([]string, 0, len(verifiedPaths))
	for path := range verifiedPaths {
		result = append(result, path)
	}
	slices.Sort(result)
	return result, nil
}

// FindIncompatibleCustomStorageDriver scans allPIDs for any process mapping an
// incompatible libcuda.so (< CustomStorageMinDriverMajor or unversioned). Run
// unconditionally before probing an opted-in container so a mixed host-UMD
// process is rejected before helper probes or locking even if another process
// in the same container mapped >= CustomStorageMinDriverMajor.
func FindIncompatibleCustomStorageDriver(procRoot string, allPIDs []int) error {
	for _, pid := range allPIDs {
		if pid <= 0 {
			continue
		}
		paths, err := mappedLibCUDAPaths(filepath.Join(procRoot, strconv.Itoa(pid), "maps"))
		if err != nil || len(paths) == 0 {
			continue
		}
		for _, path := range paths {
			major, ok := parseLibCUDAMajorVersion(filepath.Base(path))
			if !ok {
				return fmt.Errorf("%w: process %d mapped %q whose user-mode driver version cannot be verified as >= %d",
					ErrCustomStorageDriverMismatch, pid, path, CustomStorageMinDriverMajor)
			}
			if major < CustomStorageMinDriverMajor {
				return fmt.Errorf("%w: process %d mapped %q (driver major %d); CustomStorage requires user-mode driver >= %d",
					ErrCustomStorageDriverMismatch, pid, path, major, CustomStorageMinDriverMajor)
			}
		}
	}
	return nil
}

// HasCompatibleCustomStorageDriver reports whether any process in allPIDs
// mapped a versioned libcuda.so with driver major >= CustomStorageMinDriverMajor.
func HasCompatibleCustomStorageDriver(procRoot string, allPIDs []int) bool {
	for _, pid := range allPIDs {
		if pid <= 0 {
			continue
		}
		paths, err := mappedLibCUDAPaths(filepath.Join(procRoot, strconv.Itoa(pid), "maps"))
		if err != nil || len(paths) == 0 {
			continue
		}
		for _, path := range paths {
			if major, ok := parseLibCUDAMajorVersion(filepath.Base(path)); ok && major >= CustomStorageMinDriverMajor {
				return true
			}
		}
	}
	return false
}

func mappedLibCUDAPaths(mapsPath string) ([]string, error) {
	file, err := os.Open(mapsPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	seen := map[string]struct{}{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		path, ok := parseMapsFilePath(scanner.Text())
		if !ok {
			continue
		}
		name := filepath.Base(path)
		if !isLibCUDAFilename(name) {
			continue
		}
		seen[path] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(seen))
	for path := range seen {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths, nil
}

// parseMapsFilePath extracts the file pathname (column 6+) from a Linux
// /proc/<pid>/maps line, preserving spaces in paths and stripping a trailing
// " (deleted)" suffix.
func parseMapsFilePath(line string) (string, bool) {
	i := 0
	n := len(line)
	// Skip the 5 fixed columns: address, perms, offset, dev, inode.
	for col := 0; col < 5; col++ {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		start := i
		for i < n && line[i] != ' ' && line[i] != '\t' {
			i++
		}
		if i == start {
			return "", false
		}
	}
	for i < n && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= n {
		return "", false
	}
	path := strings.TrimRight(line[i:], "\r\n")
	path = strings.TrimSuffix(path, " (deleted)")
	if path == "" || !strings.HasPrefix(path, "/") {
		return "", false
	}
	return path, true
}

func isLibCUDAFilename(name string) bool {
	return name == "libcuda.so" || strings.HasPrefix(name, "libcuda.so.")
}

// parseLibCUDAMajorVersion parses the driver major version from a versioned
// libcuda library filename such as "libcuda.so.615.05.01" or "libcuda.so.615.12".
// Unversioned names ("libcuda.so", "libcuda.so.1") return ok=false so callers
// fail closed when the driver version cannot be established.
func parseLibCUDAMajorVersion(name string) (int, bool) {
	suffix, ok := strings.CutPrefix(name, "libcuda.so.")
	if !ok || suffix == "" {
		return 0, false
	}
	parts := strings.Split(suffix, ".")
	if len(parts) < 2 {
		return 0, false
	}
	for _, part := range parts {
		if part == "" {
			return 0, false
		}
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return 0, false
			}
		}
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, false
	}
	return major, true
}
