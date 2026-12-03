// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES.
// SPDX-License-Identifier: Apache-2.0

#include "engine.hpp"
#include "storage_manifest.hpp"
#include "file_descriptor.hpp"
#include "fatal_cleanup.hpp"

#include <gtest/gtest.h>
#include <fcntl.h>
#include <sys/stat.h>
#include <unistd.h>
#include <array>
#include <climits>
#include <cerrno>
#include <cstdlib>
#include <filesystem>
#include <fstream>
#include <future>
#include <iterator>
#include <latch>
#include <thread>
#include <system_error>
#include <vector>

namespace snapshot::pagebroker::gpu {
namespace {
void BlockDuringFatalCleanup()
{
  alarm(5);
  std::atomic<bool> stopping{false};
  FatalCleanupShutdown shutdown(stopping, std::chrono::milliseconds{100});
  SignalFatalCleanup();
  // Cleanup has not returned or called ReportFatalCleanup. The watchdog must
  // still cancel admission and terminate this process within its deadline.
  while (!stopping.load()) {
    std::this_thread::yield();
  }
  std::fprintf(stderr, "fatal cleanup watchdog started\n");
  for (;;) {
    pause();
  }
}

TEST(FatalCleanup, WatchdogBoundsBlockedCleanupAfterSignal)
{
  ASSERT_EXIT(BlockDuringFatalCleanup(), ::testing::ExitedWithCode(EXIT_FAILURE),
              "fatal cleanup watchdog started");
}

namespace fs = std::filesystem;
constexpr char kDevice[] = "GPU-00112233-4455-6677-8899-aabbccddeeff";

class ArtifactTest : public ::testing::Test {
protected:
  void SetUp() override
  {
    char directory[] = "/tmp/pagebroker-artifact-XXXXXX";
    ASSERT_NE(mkdtemp(directory), nullptr);
    root_ = directory;
    directory_ = FileDescriptor(open(root_.c_str(), O_DIRECTORY | O_CLOEXEC));
    ASSERT_GE(directory_.get(), 0);
  }

  void TearDown() override
  {
    std::error_code error;
    fs::remove_all(root_, error);
    EXPECT_FALSE(error);
  }

  fs::path root_;
  FileDescriptor directory_{-1};
};

TEST(EngineValidation, PreservesInheritedCancellationReason)
{
  for (bool deadline : {false, true}) {
    Cancellation parent(deadline ? Cancellation::Clock::now() : Cancellation::Clock::time_point::max());
    Cancellation child = Cancellation::ChildOf(parent);
    Cancellation grandchild = Cancellation::ChildOf(child);
    if (!deadline) {
      EXPECT_NO_THROW(grandchild.ThrowIfCancelled());
      parent.Cancel();
    }
    for (const auto* token : {&parent, &child, &grandchild}) {
      EXPECT_TRUE(token->IsCancelled());
      try {
        token->ThrowIfCancelled();
        FAIL() << "expected cancellation";
      } catch (const std::runtime_error& error) {
        EXPECT_STREQ(error.what(), deadline ? "operation deadline exceeded" : "operation cancelled");
      }
    }
  }
}

TEST(EngineValidation, CancelsContendedDeviceWaitAndReusesMutex)
{
  std::timed_mutex mutex;
  std::unique_lock owner(mutex);
  Cancellation cancellation;
  std::latch started(1);
  auto waiter = std::async(std::launch::async, [&] {
    started.count_down();
    EXPECT_THROW(AcquireDevice(mutex, cancellation), std::runtime_error);
  });
  started.wait();
  EXPECT_EQ(waiter.wait_for(std::chrono::milliseconds{200}), std::future_status::timeout);
  cancellation.Cancel();
  // Keep the real owner locked until after checking that cancellation finished.
  const auto status = waiter.wait_for(std::chrono::seconds{2});
  owner.unlock();
  waiter.get();
  EXPECT_EQ(status, std::future_status::ready);
  Cancellation retry;
  EXPECT_TRUE(AcquireDevice(mutex, retry).owns_lock());
}

TEST(EngineValidation, RejectsInvalidParticipantSets)
{
  const std::array<uint32_t, 2> captured{1, 2};
  const std::array<Participant, 2> valid{{{2, 1002}, {1, 1001}}};
  EXPECT_NO_THROW(ValidateParticipants(captured, valid));
  EXPECT_THROW(ValidateParticipants({}, {}), std::invalid_argument);
  EXPECT_THROW(ValidateParticipants(captured, std::span(valid).first(1)), std::invalid_argument);
  for (const auto& invalid : std::vector<std::vector<Participant>>{
           {{1, 1001}, {2, 1001}},
           {{1, 1001}, {1, 1002}},
           {{1, 1001}, {3, 1002}},
           {{1, 1001}, {2, static_cast<uint32_t>(INT_MAX) + 1}},
       }) {
    EXPECT_THROW(ValidateParticipants(captured, invalid), std::invalid_argument);
  }
}

TEST(EngineValidation, OrdersRestoreSetupWithDataFirst)
{
  const std::array<size_t, 7> mixed{0, 1, 0, 0, 2, 1, 0};
  EXPECT_EQ(RestoreSetupOrder(mixed), (std::vector<size_t>{1, 4, 5, 0, 2, 3, 6}));
  const std::array<size_t, 3> all_data{2, 1, 1};
  EXPECT_EQ(RestoreSetupOrder(all_data), (std::vector<size_t>{0, 1, 2}));
  const std::array<size_t, 2> no_data{0, 0};
  EXPECT_EQ(RestoreSetupOrder(no_data), (std::vector<size_t>{0, 1}));
  EXPECT_TRUE(RestoreSetupOrder({}).empty());
}

TEST_F(ArtifactTest, RollsBackCreatedDirectoriesWithoutRemovingExistingData)
{
  const auto gpu_root = root_ / kDataDirectory;
  fs::create_directories(gpu_root / "2");
  fs::permissions(gpu_root, fs::perms::owner_all);
  EXPECT_THROW(Artifact(directory_.get(), Direction::Checkpoint, {1, 2}, {kDevice}), std::system_error);
  EXPECT_FALSE(fs::exists(gpu_root / "1"));
  EXPECT_TRUE(fs::is_directory(gpu_root / "2"));

  fs::remove(gpu_root / "2");
  EXPECT_NO_THROW(Artifact(directory_.get(), Direction::Checkpoint, {1, 2}, {kDevice}));
  EXPECT_TRUE(fs::is_directory(gpu_root / "1"));
  EXPECT_TRUE(fs::is_directory(gpu_root / "2"));
}

TEST_F(ArtifactTest, AcceptsWritableDirectoriesForCheckpointAndRestore)
{
  ASSERT_EQ(fchmod(directory_.get(), S_IRWXU | S_IWGRP | S_IWOTH), 0);
  const auto gpu_root = root_ / kDataDirectory;
  fs::create_directory(gpu_root);
  fs::permissions(gpu_root, fs::perms::all);
  ASSERT_NO_THROW(Artifact(directory_.get(), Direction::Checkpoint, {1}, {kDevice}));

  const auto participant = gpu_root / "1";
  fs::permissions(participant, fs::perms::all);
  const auto filename = storage::DeviceFilename(0);
  FileDescriptor file(open((participant / filename).c_str(), O_CREAT | O_EXCL | O_RDWR | O_CLOEXEC,
                           S_IRUSR | S_IWUSR));
  ASSERT_GE(file.get(), 0);
  ASSERT_EQ(ftruncate(file.get(), 4096), 0);
  std::string error;
  ASSERT_TRUE(storage::WriteManifest(participant, {{kDevice, 4096, filename}}, &error)) << error;
  EXPECT_NO_THROW(Artifact(directory_.get(), Direction::Restore, {1}, {kDevice}));
}

TEST_F(ArtifactTest, DuplicateRetainsDirectoryAfterOriginalCloses)
{
  auto copy = FileDescriptor::Duplicate(directory_.get());
  directory_ = FileDescriptor(-1);
  ASSERT_EQ(mkdirat(copy.get(), "retained", S_IRWXU), 0);
  EXPECT_TRUE(fs::is_directory(root_ / "retained"));

  const auto flags = fcntl(copy.get(), F_GETFD);
  ASSERT_GE(flags, 0);
  EXPECT_NE(flags & FD_CLOEXEC, 0);
  const auto descriptor = copy.get();
  copy = FileDescriptor(-1);
  EXPECT_EQ(fcntl(descriptor, F_GETFD), -1);
  EXPECT_EQ(errno, EBADF);
  EXPECT_THROW(FileDescriptor::Duplicate(-1), std::system_error);
}

class ProcfsMigFilterTest : public ::testing::Test {
protected:
  void SetUp() override
  {
    char directory[] = "/tmp/pagebroker-procfs-XXXXXX";
    ASSERT_NE(mkdtemp(directory), nullptr);
    root_ = directory;
  }

  void TearDown() override
  {
    std::error_code error;
    fs::remove_all(root_, error);
    EXPECT_FALSE(error);
  }

  void AddGpu(const std::string& bus_id, const std::string& uuid, int minor)
  {
    const auto dir = root_ / "gpus" / bus_id;
    fs::create_directories(dir);
    std::ofstream info(dir / "information");
    info << "Model: \t\t Test GPU\n"
         << "GPU UUID: \t " << uuid << "\n"
         << "Device Minor: \t " << minor << "\n";
    ASSERT_TRUE(info.good());
  }

  void AddMigCapability(int minor, const std::string& entry_name, bool as_dir = true)
  {
    const auto mig_dir = root_ / "capabilities" / ("gpu" + std::to_string(minor)) / "mig";
    fs::create_directories(mig_dir);
    if (as_dir) {
      fs::create_directories(mig_dir / entry_name);
    } else {
      std::ofstream file(mig_dir / entry_name);
      file << "DeviceFileMinor: 1\n";
      ASSERT_TRUE(file.good());
    }
  }

  fs::path root_;
};

TEST_F(ProcfsMigFilterTest, MissingProcfsIsNotAuthoritativeAndFailsClosed)
{
  const auto inventory = ReadProcfsWholeGpus(root_ / "nonexistent");
  EXPECT_FALSE(inventory.authoritative);
  EXPECT_FALSE(IsEligibleWholeGpu(kDevice, inventory));
  const std::vector<std::string> enumerated{kDevice};
  EXPECT_TRUE(FilterEligibleGpuIndices(enumerated, inventory).empty());
}

TEST_F(ProcfsMigFilterTest, MixedMigNodeKeepsOnlyNonMigWholeGpus)
{
  const std::string mig_parent_0 = "GPU-11111111-1111-1111-1111-111111111111";
  const std::string mig_parent_1 = "GPU-22222222-2222-2222-2222-222222222222";
  const std::string whole_gpu_2 = "GPU-33333333-3333-3333-3333-333333333333";
  const std::string whole_gpu_3 = "GPU-44444444-aaaa-bbbb-cccc-444444444444";
  // A MIG slice's 16-byte UUID formatted with the "GPU-" prefix by DeviceUUID().
  const std::string mig_slice_formatted = "GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee";

  AddGpu("0000:10:00.0", mig_parent_0, 0);
  AddMigCapability(0, "config", false);
  AddMigCapability(0, "gi0", true);

  AddGpu("0000:20:00.0", mig_parent_1, 1);
  AddMigCapability(1, "gi1", true);

  // Whole GPUs may still have non-instance mig/config and mig/monitor files.
  AddGpu("0000:30:00.0", "GPU-33333333-3333-3333-3333-333333333333", 2);
  AddMigCapability(2, "config", false);
  AddMigCapability(2, "monitor", false);

  // Uppercase hex UUIDs must canonicalize to match DeviceUUID().
  AddGpu("0000:40:00.0", "GPU-44444444-AAAA-BBBB-CCCC-444444444444", 3);

  const auto inventory = ReadProcfsWholeGpus(root_);
  ASSERT_TRUE(inventory.authoritative);
  EXPECT_EQ(inventory.whole_gpu_uuids, (std::set<std::string>{whole_gpu_2, whole_gpu_3}));

  // Simulate CUDA enumerating 1 MIG slice + 2 whole GPUs (and even a MIG parent).
  const std::vector<std::string> enumerated{mig_slice_formatted, mig_parent_0, whole_gpu_2, whole_gpu_3};
  EXPECT_EQ(FilterEligibleGpuIndices(enumerated, inventory), (std::vector<size_t>{2, 3}));
  EXPECT_FALSE(IsEligibleWholeGpu(mig_slice_formatted, inventory));
  EXPECT_FALSE(IsEligibleWholeGpu(mig_parent_0, inventory));
  EXPECT_FALSE(IsEligibleWholeGpu(mig_parent_1, inventory));
  EXPECT_TRUE(IsEligibleWholeGpu(whole_gpu_2, inventory));
  EXPECT_TRUE(IsEligibleWholeGpu(whole_gpu_3, inventory));
}

TEST_F(ProcfsMigFilterTest, AllMigNodeLeavesNoEligibleDevices)
{
  const std::string mig_parent = "GPU-11111111-1111-1111-1111-111111111111";
  const std::string mig_slice = "GPU-99999999-9999-9999-9999-999999999999";
  AddGpu("0000:10:00.0", mig_parent, 0);
  AddMigCapability(0, "gi0", true);

  const auto inventory = ReadProcfsWholeGpus(root_);
  ASSERT_TRUE(inventory.authoritative);
  EXPECT_TRUE(inventory.whole_gpu_uuids.empty());
  const std::vector<std::string> enumerated{mig_slice};
  EXPECT_TRUE(FilterEligibleGpuIndices(enumerated, inventory).empty());
}

TEST(EngineValidation, AuthoritativeInventoryRejectsInvalidAndMigUuids)
{
  WholeGpuInventory inventory;
  inventory.authoritative = true;
  inventory.whole_gpu_uuids.insert(kDevice);

  EXPECT_TRUE(IsEligibleWholeGpu(kDevice, inventory));
  EXPECT_TRUE(IsEligibleWholeGpu("GPU-00112233-4455-6677-8899-AABBCCDDEEFF", inventory));
  EXPECT_FALSE(IsEligibleWholeGpu("MIG-00112233-4455-6677-8899-aabbccddeeff", inventory));
  EXPECT_FALSE(IsEligibleWholeGpu("GPU-ffffffff-ffff-ffff-ffff-ffffffffffff", inventory));
}

TEST(EngineValidation, NonAuthoritativeInventoryFailsClosed)
{
  const WholeGpuInventory inventory{};
  EXPECT_FALSE(inventory.authoritative);
  EXPECT_FALSE(IsEligibleWholeGpu(kDevice, inventory));
  const std::vector<std::string> enumerated{kDevice};
  EXPECT_TRUE(FilterEligibleGpuIndices(enumerated, inventory).empty());
}

#ifdef PAGEBROKER_FAKE_NVML_PATH
class NvmlMigFilterTest : public ::testing::Test {
protected:
  void SetUp() override
  {
    char directory[] = "/tmp/pagebroker-nvml-XXXXXX";
    ASSERT_NE(mkdtemp(directory), nullptr);
    root_ = directory;
    shutdown_log_ = root_ / "shutdown.log";
    ASSERT_EQ(setenv("FAKE_NVML_SHUTDOWN_LOG", shutdown_log_.c_str(), 1), 0);
  }

  void TearDown() override
  {
    unsetenv("FAKE_NVML_MODE");
    unsetenv("FAKE_NVML_SHUTDOWN_LOG");
    std::error_code error;
    fs::remove_all(root_, error);
    EXPECT_FALSE(error);
  }

  std::string ReadShutdownLog() const
  {
    std::ifstream in(shutdown_log_);
    if (!in) {
      return {};
    }
    return std::string(std::istreambuf_iterator<char>(in), std::istreambuf_iterator<char>());
  }

  fs::path root_;
  fs::path shutdown_log_;
};

TEST_F(NvmlMigFilterTest, MixedModesPendingAndQueryFailures)
{
  ASSERT_EQ(setenv("FAKE_NVML_MODE", "mixed", 1), 0);
  const auto inventory = QueryNvmlWholeGpus(PAGEBROKER_FAKE_NVML_PATH);
  ASSERT_TRUE(inventory.authoritative);

  const std::string whole_disabled = "GPU-11111111-1111-1111-1111-111111111111";
  const std::string whole_unsupported = "GPU-22222222-2222-2222-2222-222222222222";
  const std::string mig_enabled = "GPU-33333333-3333-3333-3333-333333333333";
  const std::string mig_pending = "GPU-44444444-4444-4444-4444-444444444444";
  const std::string mig_query_err = "GPU-55555555-5555-5555-5555-555555555555";
  const std::string mig_slice_formatted = "GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee";

  EXPECT_EQ(inventory.whole_gpu_uuids, (std::set<std::string>{whole_disabled, whole_unsupported}));
  EXPECT_EQ(ReadShutdownLog(), "shutdown\n");

  const std::vector<std::string> enumerated{
      mig_slice_formatted, whole_disabled, mig_enabled, mig_pending, mig_query_err, whole_unsupported};
  EXPECT_EQ(FilterEligibleGpuIndices(enumerated, inventory), (std::vector<size_t>{1, 5}));
}

TEST_F(NvmlMigFilterTest, AllMigNodeReturnsAuthoritativeEmptyInventory)
{
  ASSERT_EQ(setenv("FAKE_NVML_MODE", "all_mig", 1), 0);
  const auto inventory = QueryNvmlWholeGpus(PAGEBROKER_FAKE_NVML_PATH);
  ASSERT_TRUE(inventory.authoritative);
  EXPECT_TRUE(inventory.whole_gpu_uuids.empty());
  EXPECT_EQ(ReadShutdownLog(), "shutdown\n");
}

TEST_F(NvmlMigFilterTest, InitFailureFailsClosedWithoutShutdown)
{
  ASSERT_EQ(setenv("FAKE_NVML_MODE", "init_fail", 1), 0);
  const auto inventory = QueryNvmlWholeGpus(PAGEBROKER_FAKE_NVML_PATH);
  EXPECT_FALSE(inventory.authoritative);
  EXPECT_FALSE(IsEligibleWholeGpu(kDevice, inventory));
  EXPECT_TRUE(ReadShutdownLog().empty());
}

TEST_F(NvmlMigFilterTest, CountFailureShutsDownAndFailsClosed)
{
  ASSERT_EQ(setenv("FAKE_NVML_MODE", "count_fail", 1), 0);
  const auto inventory = QueryNvmlWholeGpus(PAGEBROKER_FAKE_NVML_PATH);
  EXPECT_FALSE(inventory.authoritative);
  EXPECT_FALSE(IsEligibleWholeGpu(kDevice, inventory));
  EXPECT_EQ(ReadShutdownLog(), "shutdown\n");
}

TEST_F(NvmlMigFilterTest, MissingLibraryFailsClosed)
{
  const auto inventory = QueryNvmlWholeGpus("/nonexistent/libnvidia-ml.so.1");
  EXPECT_FALSE(inventory.authoritative);
  EXPECT_FALSE(IsEligibleWholeGpu(kDevice, inventory));
  EXPECT_TRUE(ReadShutdownLog().empty());
}
#endif

} // namespace
} // namespace snapshot::pagebroker::gpu
