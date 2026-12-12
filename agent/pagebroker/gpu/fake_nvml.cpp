// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Test-only fake libnvidia-ml shared library for exercising QueryNvmlWholeGpus
// without a live NVIDIA driver. Behavior is controlled via FAKE_NVML_MODE and
// shutdown invocations are optionally recorded to FAKE_NVML_SHUTDOWN_LOG.

#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>

namespace {

constexpr int kNvmlSuccess = 0;
constexpr int kNvmlErrorNotSupported = 3;
constexpr int kNvmlErrorUnknown = 999;

constexpr unsigned int kMigDisable = 0;
constexpr unsigned int kMigEnable = 1;

const char*
CurrentMode()
{
  const char* mode = std::getenv("FAKE_NVML_MODE");
  return mode ? mode : "mixed";
}

} // namespace

extern "C" {

int
nvmlInit_v2()
{
  if (std::strcmp(CurrentMode(), "init_fail") == 0) {
    return kNvmlErrorUnknown;
  }
  return kNvmlSuccess;
}

int
nvmlShutdown()
{
  if (const char* log_path = std::getenv("FAKE_NVML_SHUTDOWN_LOG"); log_path && *log_path) {
    if (std::FILE* file = std::fopen(log_path, "a")) {
      std::fputs("shutdown\n", file);
      std::fclose(file);
    }
  }
  return kNvmlSuccess;
}

int
nvmlDeviceGetCount_v2(unsigned int* device_count)
{
  if (!device_count) {
    return kNvmlErrorUnknown;
  }
  const char* mode = CurrentMode();
  if (std::strcmp(mode, "count_fail") == 0) {
    return kNvmlErrorUnknown;
  }
  if (std::strcmp(mode, "all_mig") == 0) {
    *device_count = 1;
    return kNvmlSuccess;
  }
  *device_count = 7;
  return kNvmlSuccess;
}

int
nvmlDeviceGetHandleByIndex_v2(unsigned int index, void** device)
{
  if (!device) {
    return kNvmlErrorUnknown;
  }
  const char* mode = CurrentMode();
  if (std::strcmp(mode, "all_mig") == 0) {
    if (index != 0) {
      return kNvmlErrorUnknown;
    }
    *device = reinterpret_cast<void*>(static_cast<std::uintptr_t>(100));
    return kNvmlSuccess;
  }
  // Index 5 simulates a handle lookup failure.
  if (index == 5 || index >= 7) {
    return kNvmlErrorUnknown;
  }
  *device = reinterpret_cast<void*>(static_cast<std::uintptr_t>(index + 1));
  return kNvmlSuccess;
}

int
nvmlDeviceGetUUID(void* device, char* uuid, unsigned int length)
{
  if (!uuid || length == 0) {
    return kNvmlErrorUnknown;
  }
  const auto id = reinterpret_cast<std::uintptr_t>(device);
  const char* value = nullptr;
  switch (id) {
    case 1:
      value = "GPU-11111111-1111-1111-1111-111111111111";
      break;
    case 2:
      value = "GPU-22222222-2222-2222-2222-222222222222";
      break;
    case 3:
      value = "GPU-33333333-3333-3333-3333-333333333333";
      break;
    case 4:
      value = "GPU-44444444-4444-4444-4444-444444444444";
      break;
    case 5:
      value = "GPU-55555555-5555-5555-5555-555555555555";
      break;
    case 7:
      value = "MIG-66666666-6666-6666-6666-666666666666";
      break;
    case 100:
      value = "GPU-77777777-7777-7777-7777-777777777777";
      break;
    default:
      return kNvmlErrorUnknown;
  }
  std::snprintf(uuid, length, "%s", value);
  return kNvmlSuccess;
}

int
nvmlDeviceGetMigMode(void* device, unsigned int* current_mode, unsigned int* pending_mode)
{
  if (!current_mode || !pending_mode) {
    return kNvmlErrorUnknown;
  }
  const auto id = reinterpret_cast<std::uintptr_t>(device);
  switch (id) {
    case 1:
      // Whole GPU: MIG disabled and not pending enablement -> keep.
      *current_mode = kMigDisable;
      *pending_mode = kMigDisable;
      return kNvmlSuccess;
    case 2:
      // GPU model without MIG support -> keep.
      return kNvmlErrorNotSupported;
    case 3:
      // MIG currently enabled -> exclude.
      *current_mode = kMigEnable;
      *pending_mode = kMigEnable;
      return kNvmlSuccess;
    case 4:
      // MIG currently disabled but pending enablement -> exclude.
      *current_mode = kMigDisable;
      *pending_mode = kMigEnable;
      return kNvmlSuccess;
    case 5:
      // MIG mode query failed -> exclude.
      return kNvmlErrorUnknown;
    case 100:
      *current_mode = kMigEnable;
      *pending_mode = kMigEnable;
      return kNvmlSuccess;
    default:
      return kNvmlErrorUnknown;
  }
}

} // extern "C"
