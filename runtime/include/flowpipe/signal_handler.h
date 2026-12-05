#pragma once

#include <atomic>

namespace flowpipe {

class SignalHandler {
 public:
  // Install handlers for SIGINT and SIGTERM and clear any signal recorded by
  // a previous install. stop_flag must remain valid until uninstall().
  //
  // The first signal only records a stop request (see relay()). A second
  // SIGINT/SIGTERM before uninstall() restores the default disposition and
  // re-raises it, terminating the process even if a stage is stuck.
  static void install(std::atomic<bool>& stop_flag);

  // Restore the dispositions that were in effect before install() and forget
  // the stop flag. Safe to call when not installed.
  static void uninstall() noexcept;

  // Relay any received signal to the stop flag using release semantics.
  // Must be called periodically from the main thread (not from a signal handler).
  // Returns true if a signal was relayed.
  static bool relay() noexcept;
};

}  // namespace flowpipe
