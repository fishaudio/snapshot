// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES.
// SPDX-License-Identifier: Apache-2.0
#pragma once

#include <cstddef>
#include <cstdint>
#include <filesystem>
#include <memory>
#include <mutex>
#include <set>
#include <span>
#include <string>
#include <vector>

#include "cancellation.hpp"
#include "errors.hpp"

namespace snapshot::pagebroker::gpu {
// Wait for exclusive access to a device ring while honoring cancellation.
std::unique_lock<std::timed_mutex> AcquireDevice(std::timed_mutex& mutex, const Cancellation& cancellation);

enum class Direction { Checkpoint, Restore };
struct Participant {
  uint32_t captured_pid;
  uint32_t target_pid;  // Host PID resolved by the agent.
  // Borrowed for this call. The driver duplicates the supplied process handle.
  int pidfd = -1;
  bool operator==(const Participant& other) const
  {
    return captured_pid == other.captured_pid && target_pid == other.target_pid;
  }
};
struct DeviceMapping {
  std::string source_uuid;
  std::string target_uuid;
  bool operator==(const DeviceMapping&) const = default;
};
// Validate the complete participant set before any CUDA operation starts.
void ValidateParticipants(std::span<const uint32_t> captured_pids, std::span<const Participant> participants);
// Order restore setup by participant index. Participants with GPU data extents
// come first so their transfers can overlap the setup of participants without
// data. Each group keeps its input order.
std::vector<size_t> RestoreSetupOrder(std::span<const size_t> extent_counts);

// Non-MIG whole physical GPUs discovered on the host before CUDA retains
// primary contexts. When authoritative is true, PageBroker initializes only
// devices whose canonical UUID appears in whole_gpu_uuids, skipping MIG slices,
// MIG-enabled parent GPUs, and GPUs with MIG mode pending enablement. When
// authoritative is false, PageBroker fails closed and disables CustomStorage.
struct WholeGpuInventory {
  bool authoritative = false;
  std::set<std::string> whole_gpu_uuids;
};

// Query NVML once (and shut it down immediately) to obtain the canonical UUIDs
// of physical GPUs with MIG both currently disabled and not pending enablement.
// Returns a non-authoritative inventory if library_path cannot be loaded or
// initialized.
WholeGpuInventory QueryNvmlWholeGpus(const char* library_path = "libnvidia-ml.so.1");

// Read non-MIG physical GPU UUIDs from an NVIDIA driver procfs tree
// (normally "/proc/driver/nvidia"). Physical GPUs with active MIG GPU
// instances under capabilities/gpu<minor>/mig/gi* are excluded.
WholeGpuInventory ReadProcfsWholeGpus(const std::filesystem::path& nvidia_proc_root);

// Report whether a CUDA device with the given canonical UUID should be
// initialized by PageBroker.
bool IsEligibleWholeGpu(const std::string& canonical_uuid, const WholeGpuInventory& inventory);

// Filter enumerated CUDA device UUIDs to non-MIG whole GPUs, returning the
// indices of eligible devices in their original order.
std::vector<size_t> FilterEligibleGpuIndices(std::span<const std::string> device_uuids,
                                             const WholeGpuInventory& inventory);

struct EngineOptions {
  size_t buffer_count = 32;
  size_t chunk_bytes = 128ULL * 1024 * 1024;
  size_t max_pinned_bytes = 0;
};
struct ParticipantResult {
  uint32_t captured_pid = 0;
  uint64_t bytes = 0;
};

// Construct when GPU execution starts. Retains the artifact directory and
// validates restore files. The broker keeps it until Commit or Abort finishes.
class Artifact {
 public:
  Artifact(int directory_fd, Direction direction,
           std::vector<uint32_t> captured_pids, std::vector<std::string> visible_devices,
           std::vector<DeviceMapping> device_map = {});
  ~Artifact();
  Artifact(const Artifact&) = delete;
  Artifact& operator=(const Artifact&) = delete;

 private:
  friend class GpuEngine;
  struct ArtifactState;
  std::unique_ptr<ArtifactState> state_;
};

// Owns CustomStorage calls, contexts and transfer resources in this process.
// Calls can overlap for different artifacts. CUDA mappings stay in the engine.
// Returns and exceptions both confirm that transfers drained. Unsafe cleanup
// exits the process before releasing resources that CUDA or storage may use.
class GpuEngine {
 public:
  explicit GpuEngine(EngineOptions options = {});
  ~GpuEngine();
  bool Available() const;
  std::vector<ParticipantResult> Checkpoint(Artifact&, const std::vector<Participant>&, Cancellation&);
  std::vector<ParticipantResult> Restore(Artifact&, const std::vector<Participant>&, Cancellation&);

 private:
  struct GpuEngineState;
  class Batch;
  std::unique_ptr<GpuEngineState> state_;
};
using ArtifactPtr = std::unique_ptr<Artifact>;
using GpuEnginePtr = std::shared_ptr<GpuEngine>;

}  // namespace snapshot::pagebroker::gpu
