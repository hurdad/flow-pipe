#include "flowpipe/observability/jemalloc_stats.h"

#include <jemalloc/jemalloc.h>

#include <cstddef>
#include <string>

namespace flowpipe::observability {

namespace {

bool ReadU64(const char* name, uint64_t* value) noexcept {
  size_t sz = sizeof(*value);
  return mallctl(name, value, &sz, nullptr, 0) == 0 && sz == sizeof(*value);
}

// "stats.arenas.<MALLCTL_ARENAS_ALL>.<suffix>": the merged statistics of all
// arenas. There is no top-level stats.nmalloc/stats.ndalloc mallctl.
bool ReadAllArenas(const char* suffix, uint64_t* value) noexcept {
  try {
    const std::string name =
        "stats.arenas." + std::to_string(MALLCTL_ARENAS_ALL) + "." + std::string(suffix);
    return ReadU64(name.c_str(), value);
  } catch (...) {
    return false;
  }
}

}  // namespace

bool ReadJemallocStats(JemallocStats* out) noexcept {
  if (out == nullptr) {
    return false;
  }
  *out = JemallocStats{};

  // Writing any value to "epoch" refreshes the cached statistics; without it
  // every read returns the values from the previous refresh (or from
  // jemalloc's initialisation).
  uint64_t epoch = 1;
  size_t epoch_sz = sizeof(epoch);
  bool ok = mallctl("epoch", &epoch, &epoch_sz, &epoch, sizeof(epoch)) == 0;

  ok = ReadU64("stats.allocated", &out->allocated) && ok;
  ok = ReadU64("stats.active", &out->active) && ok;
  ok = ReadU64("stats.resident", &out->resident) && ok;
  ok = ReadU64("stats.mapped", &out->mapped) && ok;

  uint64_t small = 0;
  uint64_t large = 0;
  ok = ReadAllArenas("small.nmalloc", &small) && ok;
  ok = ReadAllArenas("large.nmalloc", &large) && ok;
  out->nmalloc = small + large;

  small = 0;
  large = 0;
  ok = ReadAllArenas("small.ndalloc", &small) && ok;
  ok = ReadAllArenas("large.ndalloc", &large) && ok;
  out->ndalloc = small + large;

  return ok;
}

}  // namespace flowpipe::observability
