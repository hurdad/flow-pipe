#include "flowpipe/signal_handler.h"

#include <atomic>
#include <csignal>

namespace flowpipe {

// 0 until the first SIGINT/SIGTERM, then that signal's number. A lock-free
// std::atomic rather than volatile sig_atomic_t: the kernel delivers a
// process-directed signal to any thread that does not block it (usually a
// worker), while relay()/received_signal() read it on the runtime's main
// thread. volatile sig_atomic_t is only safe within one thread; operations
// on a lock-free atomic are both async-signal-safe ([support.signal]) and
// properly synchronised between threads.
static std::atomic<int> g_signaled{0};
static_assert(std::atomic<int>::is_always_lock_free, "the signal handler needs a lock-free atomic");

// Pointer to the runtime stop flag, set from the main thread in install()
// before the handlers are registered and cleared in uninstall() after they
// are removed, so the handler never sees a dangling flag.
static std::atomic<bool>* g_stop_flag = nullptr;

// Dispositions in effect before install(), restored by uninstall().
static struct sigaction g_prev_sigint{};
static struct sigaction g_prev_sigterm{};
static bool g_installed = false;

static void handle_signal(int sig) {
  if (g_signaled.load(std::memory_order_acquire) != 0) {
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
  // Only record the signal here; the stop flag is set from the main thread
  // via relay(). Signal numbers are positive, so this also records "a
  // signal arrived".
  g_signaled.store(sig, std::memory_order_release);
}

void SignalHandler::install(std::atomic<bool>& stop_flag) {
  // A previous run() in this process may have been stopped by a signal;
  // start each run with a clean slate.
  g_signaled.store(0, std::memory_order_release);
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

int SignalHandler::received_signal() noexcept {
  return g_signaled.load(std::memory_order_acquire);
}

bool SignalHandler::relay() noexcept {
  if (g_signaled.load(std::memory_order_acquire) != 0 && g_stop_flag) {
    g_stop_flag->store(true, std::memory_order_release);
    return true;
  }
  return false;
}

}  // namespace flowpipe
