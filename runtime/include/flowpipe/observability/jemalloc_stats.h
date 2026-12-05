#pragma once

#include <cstdint>

namespace flowpipe::observability {

// Runtime-internal: a snapshot of jemalloc's allocator statistics.
struct JemallocStats {
  uint64_t allocated = 0;  // stats.allocated
  uint64_t active = 0;     // stats.active
  uint64_t resident = 0;   // stats.resident
  uint64_t mapped = 0;     // stats.mapped
  // Allocation/deallocation counts summed over all arenas and size classes
  // (stats.arenas.<MALLCTL_ARENAS_ALL>.{small,large}.{nmalloc,ndalloc}).
  uint64_t nmalloc = 0;
  uint64_t ndalloc = 0;
};

// Refreshes jemalloc's statistics cache (mallctl "epoch"; jemalloc only
// updates the stats.* values when the epoch is advanced) and reads every
// field of `out`. Returns false if any mallctl call failed (for example when
// jemalloc was built without --enable-stats); fields that could not be read
// are left at 0.
bool ReadJemallocStats(JemallocStats* out) noexcept;

}  // namespace flowpipe::observability
