#include "flowpipe/signal_handler.h"

#include <csignal>

namespace flowpipe {

// Written only from the signal handler using async-signal-safe assignment.
static volatile sig_atomic_t g_signaled = 0;

// Pointer to the runtime stop flag, set from the main thread in install()
// before the handlers are registered and cleared in uninstall() after they
// are removed, so the handler never sees a dangling flag.
static std::atomic<bool>* g_stop_flag = nullptr;

// Dispositions in effect before install(), restored by uninstall().
static struct sigaction g_prev_sigint{};
static struct sigaction g_prev_sigterm{};
static bool g_installed = false;

static void handle_signal(int sig) {
  if (g_signaled) {
    // Second SIGINT/SIGTERM: the cooperative shutdown requested by the first
    // one has not finished (e.g. a plugin is stuck in a blocking call). Give
    // up on it: restore the default disposition and re-raise, so the process
    // terminates the way an unhandled signal would. signal() and raise() are
    // both async-signal-safe; the re-raised signal stays blocked until this
    // handler returns, then the default action runs.
    (void)std::signal(sig, SIG_DFL);
    (void)std::raise(sig);
    return;
  }
  // Only sig_atomic_t assignment is guaranteed async-signal-safe by POSIX.
  // The actual atomic<bool> store is done from the main thread via relay().
  g_signaled = 1;
}

void SignalHandler::install(std::atomic<bool>& stop_flag) {
  // A previous run() in this process may have been stopped by a signal;
  // start each run with a clean slate.
  g_signaled = 0;
  g_stop_flag = &stop_flag;

  struct sigaction sa{};
  sa.sa_handler = handle_signal;
  sigemptyset(&sa.sa_mask);
  // SA_RESTART: automatically restart interrupted syscalls where possible.
  sa.sa_flags = SA_RESTART;
  if (g_installed) {
    // Nested install without uninstall: keep the original dispositions.
    sigaction(SIGINT, &sa, nullptr);
    sigaction(SIGTERM, &sa, nullptr);
  } else {
    sigaction(SIGINT, &sa, &g_prev_sigint);
    sigaction(SIGTERM, &sa, &g_prev_sigterm);
    g_installed = true;
  }
}

void SignalHandler::uninstall() noexcept {
  if (g_installed) {
    sigaction(SIGINT, &g_prev_sigint, nullptr);
    sigaction(SIGTERM, &g_prev_sigterm, nullptr);
    g_installed = false;
  }
  g_stop_flag = nullptr;
}

bool SignalHandler::relay() noexcept {
  if (g_signaled && g_stop_flag) {
    g_stop_flag->store(true, std::memory_order_release);
    return true;
  }
  return false;
}

}  // namespace flowpipe
