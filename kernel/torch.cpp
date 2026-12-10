// SPDX-License-Identifier: GPL-3.0-or-later

#include "torch.h"

#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <sys/eventfd.h>
#include <sys/socket.h>
#include <unistd.h>

#include <algorithm>
#include <cerrno>
#include <cmath>
#include <cstring>
#include <mutex>
#include <new>
#include <vector>

#include "log.h"
#include "shm.h"
#include "signals.h"

namespace idroid::torch {
namespace {

struct Shared {
  shm::Lock lock;
  std::atomic<uint32_t> status_generation{0};
  std::atomic<uint32_t> cmd_generation{0};
  Status status{kStatusMagic, 0, 0, 0.0f};
  uint64_t next_controller_id = 1;
  uint64_t owner_id = 0;
  int32_t owner_host_pid = 0;
  bool has_desired = false;
  bool desired_on = false;
  float desired_level = 0.0f;
};
Shared* g_shared = nullptr;

struct Device {
  uint64_t id;
  int sock;
  int wake_fd;
  uint32_t sent_gen;
  bool status_pending;
};

std::mutex g_devs_lock;
std::vector<Device*> g_devs;
bool g_watching = false;

void request_from(uint64_t controller_id, int32_t host_pid, bool on, float level) {
  if (!g_shared) return;
  const float clamped = on && std::isfinite(level) ? std::clamp(level, 0.0f, 1.0f) : 0.0f;
  const bool want_on = on && clamped > 0.0f;
  {
    shm::Hold hold(g_shared->lock);
    g_shared->has_desired = true;
    g_shared->desired_on = want_on;
    g_shared->desired_level = want_on ? clamped : 0.0f;
    g_shared->owner_id = want_on ? controller_id : 0;
    g_shared->owner_host_pid = want_on ? host_pid : 0;
    g_shared->cmd_generation.fetch_add(1, std::memory_order_release);
  }
  shm::futex_wake_all(&g_shared->cmd_generation);
}

void release_owner(uint64_t controller_id) {
  if (!g_shared || controller_id == 0) return;
  bool released = false;
  {
    shm::Hold hold(g_shared->lock);
    if (g_shared->desired_on && g_shared->owner_id == controller_id) {
      g_shared->has_desired = true;
      g_shared->desired_on = false;
      g_shared->desired_level = 0.0f;
      g_shared->owner_id = 0;
      g_shared->owner_host_pid = 0;
      g_shared->cmd_generation.fetch_add(1, std::memory_order_release);
      released = true;
    }
  }
  if (released) shm::futex_wake_all(&g_shared->cmd_generation);
}

void* status_watch_main(void* arg) {
  uint32_t seen = static_cast<uint32_t>(reinterpret_cast<uintptr_t>(arg));
  while (true) {
    shm::wait(&g_shared->status_generation, seen, -1);
    std::lock_guard<std::mutex> hold(g_devs_lock);
    const uint32_t now = g_shared->status_generation.load(std::memory_order_acquire);
    if (now == seen) continue;
    seen = now;
    const uint64_t one = 1;
    for (Device* d : g_devs) {
      if (write(d->wake_fd, &one, sizeof one) < 0) {}
    }
  }
}

bool send_status_if_newer(Device* d) {
  uint32_t gen = 0;
  Status st = current_status(&gen);
  if (gen == d->sent_gen) {
    d->status_pending = false;
    return true;
  }
  ssize_t w = send(d->sock, &st, sizeof st, MSG_DONTWAIT | MSG_NOSIGNAL);
  if (w < 0 && (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR)) {
    d->status_pending = true;
    return true;
  }
  if (w != static_cast<ssize_t>(sizeof st)) return false;
  d->sent_gen = gen;
  d->status_pending = false;
  return true;
}

void* device_main(void* arg) {
  Device* d = static_cast<Device*>(arg);
  if (!send_status_if_newer(d)) goto done;
  while (true) {
    const short sock_events = static_cast<short>(POLLIN | (d->status_pending ? POLLOUT : 0));
    pollfd fds[2] = {{d->sock, sock_events, 0}, {d->wake_fd, POLLIN, 0}};
    if (poll(fds, 2, -1) < 0) {
      if (errno == EINTR) continue;
      break;
    }
    if (fds[1].revents & POLLIN) {
      uint64_t val = 0;
      while (read(d->wake_fd, &val, sizeof val) > 0) {}
      if (!send_status_if_newer(d)) break;
    }
    if (d->status_pending && (fds[0].revents & POLLOUT)) {
      if (!send_status_if_newer(d)) break;
    }
    if (fds[0].revents & (POLLIN | POLLHUP | POLLERR)) {
      uint8_t buf[64];
      ssize_t r = recv(d->sock, buf, sizeof buf, MSG_DONTWAIT);
      if (r == 0) break;  // guest closed /dev/idroid-torch
      if (r < 0) {
        if (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR) continue;
        break;
      }
      if (r != static_cast<ssize_t>(sizeof(Request))) {
        logf("ikernel: torch: unexpected request size %zd", r);
        break;
      }
      Request req{};
      memcpy(&req, buf, sizeof req);
      if (!valid_request(req)) {
        logf("ikernel: torch: invalid request");
        break;
      }
      request_from(d->id, static_cast<int32_t>(getpid()),
                   req.on != 0 && req.level > 0.0f, req.on ? req.level : 0.0f);
    }
  }
done:
  release_owner(d->id);
  {
    std::lock_guard<std::mutex> hold(g_devs_lock);
    std::erase(g_devs, d);
    close(d->sock);
    close(d->wake_fd);
  }
  delete d;
  return nullptr;
}

}  // namespace

void init() {
  g_shared = new (shm::alloc(sizeof(Shared))) Shared();
}

bool valid_status(const Status& s) {
  if (s.magic != kStatusMagic) return false;
  if ((s.flags & ~kFlagsMask) != 0) return false;
  if (s.max_strength > kMaxStrengthBound) return false;
  if (!std::isfinite(s.level) || s.level < 0.0f || s.level > 1.0f) return false;
  if (!(s.flags & kFlagHasFlash)) {
    if ((s.flags & (kFlagAvailable | kFlagOn)) != 0) return false;
    if (s.max_strength != 0 || s.level != 0.0f) return false;
  }
  if (!(s.flags & kFlagOn) && s.level != 0.0f) return false;
  return true;
}

bool valid_request(const Request& r) {
  if (r.magic != kRequestMagic) return false;
  if (r.on > 1) return false;
  if (!std::isfinite(r.level) || r.level < 0.0f || r.level > 1.0f) return false;
  return true;
}

void report_status(const Status& s) {
  if (!g_shared || !valid_status(s)) return;
  bool first;
  {
    shm::Hold hold(g_shared->lock);
    first = g_shared->status_generation.load(std::memory_order_relaxed) == 0;
    g_shared->status = s;
    g_shared->status_generation.fetch_add(1, std::memory_order_release);
  }
  shm::futex_wake_all(&g_shared->status_generation);
  if (first) {
    logf("ikernel: torch: %s, available=%u, on=%u, max_strength=%u",
         (s.flags & kFlagHasFlash) ? "flash present" : "no flash",
         (s.flags & kFlagAvailable) ? 1u : 0u,
         (s.flags & kFlagOn) ? 1u : 0u,
         s.max_strength);
  }
}

Status current_status(uint32_t* generation) {
  if (!g_shared) {
    if (generation) *generation = 0;
    return Status{kStatusMagic, 0, 0, 0.0f};
  }
  shm::Hold hold(g_shared->lock);
  if (generation) *generation = g_shared->status_generation.load(std::memory_order_acquire);
  return g_shared->status;
}

void request(bool on, float level) {
  request_from(0, 0, on, level);
}

void release_process(int32_t host_pid) {
  if (!g_shared || host_pid <= 0) return;
  bool released = false;
  {
    shm::Hold hold(g_shared->lock);
    if (g_shared->desired_on && g_shared->owner_host_pid == host_pid) {
      g_shared->has_desired = true;
      g_shared->desired_on = false;
      g_shared->desired_level = 0.0f;
      g_shared->owner_id = 0;
      g_shared->owner_host_pid = 0;
      g_shared->cmd_generation.fetch_add(1, std::memory_order_release);
      released = true;
    }
  }
  if (released) shm::futex_wake_all(&g_shared->cmd_generation);
}

bool desired(bool* on, float* level, uint32_t* generation) {
  if (!g_shared) {
    if (on) *on = false;
    if (level) *level = 0.0f;
    if (generation) *generation = 0;
    return false;
  }
  shm::Hold hold(g_shared->lock);
  const uint32_t gen = g_shared->cmd_generation.load(std::memory_order_acquire);
  if (generation) *generation = gen;
  if (!g_shared->has_desired) {
    if (on) *on = false;
    if (level) *level = 0.0f;
    return false;
  }
  if (on) *on = g_shared->desired_on;
  if (level) *level = g_shared->desired_level;
  return true;
}

std::atomic<uint32_t>* cmd_generation() {
  return g_shared ? &g_shared->cmd_generation : nullptr;
}

void wake_cmd_watchers() {
  if (!g_shared) return;
  g_shared->cmd_generation.fetch_add(1, std::memory_order_release);
  shm::futex_wake_all(&g_shared->cmd_generation);
}

int open_device(bool cloexec, bool nonblock) {
  if (!g_shared) {
    errno = ENXIO;
    return -1;
  }
  // Hold the fork mutex from descriptor creation through registration (or rollback)
  // so a concurrent fork cannot inherit untracked torch descriptors into a child.
  std::lock_guard<std::mutex> hold(g_devs_lock);
  int pair[2];
  if (socketpair(AF_UNIX, SOCK_SEQPACKET | SOCK_CLOEXEC, 0, pair) != 0) return -1;
  fcntl(pair[0], F_SETFL, fcntl(pair[0], F_GETFL) | O_NONBLOCK);
  if (nonblock) fcntl(pair[1], F_SETFL, fcntl(pair[1], F_GETFL) | O_NONBLOCK);
  if (!cloexec) fcntl(pair[1], F_SETFD, 0);

  int wake = eventfd(0, EFD_CLOEXEC | EFD_NONBLOCK);
  if (wake < 0) {
    const int err = errno;
    close(pair[0]);
    close(pair[1]);
    errno = err;
    return -1;
  }

  // Deliver the initial status immediately so a nonblocking read right after open() succeeds.
  uint32_t initial_gen = 0;
  Status initial = current_status(&initial_gen);
  if (send(pair[0], &initial, sizeof initial, MSG_DONTWAIT | MSG_NOSIGNAL) != static_cast<ssize_t>(sizeof initial)) {
    const int err = errno;
    close(wake);
    close(pair[0]);
    close(pair[1]);
    errno = err;
    return -1;
  }

  uint64_t id = 0;
  {
    shm::Hold shold(g_shared->lock);
    id = g_shared->next_controller_id++;
  }
  Device* d = new (std::nothrow) Device{id, pair[0], wake, initial_gen, false};
  if (!d) {
    close(wake);
    close(pair[0]);
    close(pair[1]);
    errno = ENOMEM;
    return -1;
  }

  int err = 0;
  if (!g_watching) {
    pthread_t wt;
    pthread_attr_t wattr;
    pthread_attr_init(&wattr);
    pthread_attr_setdetachstate(&wattr, PTHREAD_CREATE_DETACHED);
    err = create_host_thread(&wt, &wattr, status_watch_main,
                             reinterpret_cast<void*>(static_cast<uintptr_t>(initial_gen)));
    pthread_attr_destroy(&wattr);
    if (err == 0) g_watching = true;
  }
  if (err == 0) {
    g_devs.push_back(d);
    pthread_t dt;
    pthread_attr_t dattr;
    pthread_attr_init(&dattr);
    pthread_attr_setdetachstate(&dattr, PTHREAD_CREATE_DETACHED);
    err = create_host_thread(&dt, &dattr, device_main, d);
    pthread_attr_destroy(&dattr);
    if (err != 0) g_devs.pop_back();
  }
  if (err != 0) {
    close(wake);
    close(pair[0]);
    close(pair[1]);
    delete d;
    errno = err;
    return -1;
  }
  return pair[1];
}

void before_fork() { g_devs_lock.lock(); }

void after_fork(bool child) {
  if (child) {
    for (Device* d : g_devs) {
      close(d->sock);
      close(d->wake_fd);
      delete d;
    }
    g_devs.clear();
    g_watching = false;
  }
  g_devs_lock.unlock();
}

}  // namespace idroid::torch
