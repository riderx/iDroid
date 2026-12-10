// SPDX-License-Identifier: GPL-3.0-or-later

// The device's camera LED torch. Android's CameraManager owns the hardware flash and talks
// to the first ikernel process over the torch link (hostlink.h); the current hardware status
// and the latest guest request live in the shared arena so every guest process sees one torch.
// Guest processes open /dev/idroid-torch to read status updates (16-byte 'IDTS' records) and
// write on/off + brightness requests (12-byte 'IDTR' records).
#pragma once
#include <atomic>
#include <cstdint>

namespace idroid::torch {

inline constexpr char kDevice[] = "/dev/idroid-torch";
inline constexpr uint32_t kRequestMagic = 0x52544449;  // 'IDTR'
inline constexpr uint32_t kStatusMagic = 0x53544449;   // 'IDTS'

inline constexpr uint32_t kFlagAvailable = 1u << 0;  // torch can be controlled right now
inline constexpr uint32_t kFlagOn = 1u << 1;         // hardware LED is currently lit
inline constexpr uint32_t kFlagHasFlash = 1u << 2;   // device physically has a flash unit
inline constexpr uint32_t kFlagsMask = kFlagAvailable | kFlagOn | kFlagHasFlash;
inline constexpr uint32_t kMaxStrengthBound = 1024;

// Guest -> kernel -> Android request (12 bytes, little-endian).
struct __attribute__((packed)) Request {
  uint32_t magic;  // kRequestMagic
  uint32_t on;     // 0: off, 1: on
  float level;     // 0.0..1.0 (ignored when on == 0; <= 0 turns off)
};
static_assert(sizeof(Request) == 12);

// Android -> kernel -> guest status (16 bytes, little-endian).
struct __attribute__((packed)) Status {
  uint32_t magic;         // kStatusMagic
  uint32_t flags;         // kFlag* bitmask
  uint32_t max_strength;  // API 33+ FLASH_INFO_STRENGTH_MAXIMUM_LEVEL (1 if on/off only, 0 if no flash)
  float level;            // 0.0..1.0 current brightness (0.0 when off)
};
static_assert(sizeof(Status) == 16);

// Allocates the shared torch state in the shm arena: call once before the first fork.
void init();

// Validates wire records from the host link or guest device.
bool valid_status(const Status& s);
bool valid_request(const Request& r);

// Records a status update from Android's TorchLink (or marks unavailable on disconnect).
void report_status(const Status& s);

// Returns the latest status (and optionally its generation counter).
Status current_status(uint32_t* generation = nullptr);

// Records a guest request and wakes the host link to forward it to Android.
void request(bool on, float level);

// Turns the torch off if the given host process still owns an active ON request
// (called when a guest process exits or is reaped after being killed).
void release_process(int32_t host_pid);

// Reads the latest guest request; returns false before any guest has requested a state.
bool desired(bool* on, float* level, uint32_t* generation);

// Shared futex word incremented on every guest request (for hostlink's watcher thread).
std::atomic<uint32_t>* cmd_generation();

// Advances cmd_generation and wakes all waiters without changing the desired torch state
// (used when stopping hostlink's command watcher thread).
void wake_cmd_watchers();

// Opens /dev/idroid-torch: a SOCK_SEQPACKET descriptor that immediately delivers the current
// Status record and accepts Request records. Returns -1 with errno on failure.
int open_device(bool cloexec, bool nonblock);

void before_fork();
void after_fork(bool child);

}  // namespace idroid::torch
