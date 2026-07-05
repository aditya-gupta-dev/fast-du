// fastdu.cpp
//
// Maximum-throughput recursive directory size calculator for Linux.
//
// Design summary:
//  - Directory reads via raw getdents64 syscall (no glibc readdir() buffering
//    overhead, no malloc per entry, no locale/lock machinery).
//  - Directory descent via openat() relative to parent fd (no path string
//    building/concatenation, no repeated path resolution from root).
//  - File sizes via raw statx(STATX_SIZE) — only the field we need, so on
//    filesystems that can serve it cheaply, we don't pay for full stat cost.
//  - dirent d_type is used to avoid a stat() call for directories entirely
//    (we only need statx for regular files' sizes); DT_UNKNOWN falls back
//    to statx to fetch the type properly (some filesystems, e.g. some old
//    XFS configs or overlayfs configurations, don't fill d_type).
//  - Iterative traversal: each open directory fd is a "task". No recursion,
//    no call-stack growth, no risk of stack overflow on pathological deep
//    trees.
//  - Per-thread lock-free work-stealing deque (Chase-Lev), so a thread that
//    finds a huge fanout keeps almost all of that work local (LIFO pop),
//    while idle threads steal from the *other* end (FIFO) to minimize
//    contention and preserve cache locality of the productive thread.
//  - Fork-join style outstanding-task counter (atomic) for termination
//    detection instead of any global lock / barrier per level.
//  - Thread-local accumulators, cache-line padded, combined once at the end
//    — no false sharing, no per-file atomic contention.
//  - CPU affinity pinning per worker thread.
//  - Zero-copy: directory entry names are used in-place from the getdents64
//    kernel buffer for openat()/statx() — never copied into std::string.
//  - Branch hints (__builtin_expect) on the hot per-entry switch.
//
// Build:
//   see accompanying Makefile. Summary:
//     g++ -O3 -march=native -mtune=native -flto -fno-plt -funroll-loops
//         -fomit-frame-pointer -DNDEBUG -pthread fastdu.cpp -o fastdu
// Usage:
//   ./fastdu [path] [num_threads]
//
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif

#include <atomic>
#include <array>
#include <cerrno>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <chrono>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include <fcntl.h>
#include <pthread.h>
#include <sched.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <unistd.h>

struct kdirent64 {
    uint64_t       d_ino;
    int64_t        d_off;
    unsigned short d_reclen;
    unsigned char  d_type;
    char           d_name[]; // NUL-terminated by kernel
};

#ifndef DT_UNKNOWN
#define DT_UNKNOWN 0
#define DT_DIR     4
#define DT_REG     8
#define DT_LNK     10
#endif

struct kstatx_timestamp {
    int64_t  tv_sec;
    uint32_t tv_nsec;
    int32_t  __reserved;
};

struct kstatx {
    uint32_t stx_mask;
    uint32_t stx_blksize;
    uint64_t stx_attributes;
    uint32_t stx_nlink;
    uint32_t stx_uid;
    uint32_t stx_gid;
    uint16_t stx_mode;
    uint16_t __spare0[1];
    uint64_t stx_ino;
    uint64_t stx_size;
    uint64_t stx_blocks;
    uint64_t stx_attributes_mask;
    kstatx_timestamp stx_atime;
    kstatx_timestamp stx_btime;
    kstatx_timestamp stx_ctime;
    kstatx_timestamp stx_mtime;
    uint32_t stx_rdev_major;
    uint32_t stx_rdev_minor;
    uint32_t stx_dev_major;
    uint32_t stx_dev_minor;
    uint64_t stx_mnt_id;
    uint32_t stx_dio_mem_align;
    uint32_t stx_dio_offset_align;
    uint64_t __spare3[9];
};

constexpr uint32_t K_STATX_TYPE = 0x00000001u;
constexpr uint32_t K_STATX_MODE = 0x00000002u;
constexpr uint32_t K_STATX_SIZE = 0x00000200u;
constexpr uint32_t K_STATX_BLOCKS = 0x00000400u;

constexpr int K_AT_SYMLINK_NOFOLLOW = 0x100;
constexpr int K_AT_STATX_SYNC_AS_STAT = 0x0000;

#ifndef S_ISDIR
#define S_ISDIR(m) (((m) & 0170000) == 0040000)
#define S_ISREG(m) (((m) & 0170000) == 0100000)
#endif

static inline long raw_getdents64(int fd, void* buf, size_t count) {
    return syscall(SYS_getdents64, fd, buf, count);
}

static inline long raw_statx(int dirfd, const char* path, int flags, uint32_t mask, kstatx* out) {
    return syscall(SYS_statx, dirfd, path, flags, mask, out);
}

#if defined(__GNUC__)
#define LIKELY(x)   __builtin_expect(!!(x), 1)
#define UNLIKELY(x) __builtin_expect(!!(x), 0)
#else
#define LIKELY(x)   (x)
#define UNLIKELY(x) (x)
#endif

template <typename T, size_t Capacity>
class WorkStealingDeque {
    static_assert((Capacity & (Capacity - 1)) == 0, "Capacity must be a power of two");
    static constexpr int64_t kMask = static_cast<int64_t>(Capacity - 1);

    alignas(64) std::atomic<int64_t> top_{0};
    alignas(64) std::atomic<int64_t> bottom_{0};
    alignas(64) std::array<std::atomic<T>, Capacity> buffer_{};

public:
    bool push(T item) {
        int64_t b = bottom_.load(std::memory_order_relaxed);
        int64_t t = top_.load(std::memory_order_acquire);
        if (b - t >= static_cast<int64_t>(Capacity)) {
            return false; 
        }
        buffer_[b & kMask].store(item, std::memory_order_relaxed);
        std::atomic_thread_fence(std::memory_order_release);
        bottom_.store(b + 1, std::memory_order_relaxed);
        return true;
    }

    bool pop(T& out) {
        int64_t b = bottom_.load(std::memory_order_relaxed) - 1;
        bottom_.store(b, std::memory_order_relaxed);
        std::atomic_thread_fence(std::memory_order_seq_cst);
        int64_t t = top_.load(std::memory_order_relaxed);

        if (t > b) {
            bottom_.store(t, std::memory_order_relaxed);
            return false;
        }
        out = buffer_[b & kMask].load(std::memory_order_relaxed);
        if (t == b) {
            if (!top_.compare_exchange_strong(t, t + 1,
                                               std::memory_order_seq_cst,
                                               std::memory_order_relaxed)) {
                bottom_.store(t + 1, std::memory_order_relaxed);
                return false;
            }
            bottom_.store(t + 1, std::memory_order_relaxed);
        }
        return true;
    }

    bool steal(T& out) {
        int64_t t = top_.load(std::memory_order_acquire);
        std::atomic_thread_fence(std::memory_order_seq_cst);
        int64_t b = bottom_.load(std::memory_order_acquire);
        if (t >= b) return false;
        out = buffer_[t & kMask].load(std::memory_order_relaxed);
        if (!top_.compare_exchange_strong(t, t + 1,
                                           std::memory_order_seq_cst,
                                           std::memory_order_relaxed)) {
            return false; 
        }
        return true;
    }
};

struct alignas(64) Worker {
    WorkStealingDeque<int, 4096> deque;
    uint64_t apparent_bytes = 0; // sum of stx_size
    uint64_t disk_bytes = 0;     // sum of stx_blocks * 512 
    uint64_t file_count = 0;
    uint64_t dir_count = 0;
    uint64_t error_count = 0;
    char _pad[64 - (5 * sizeof(uint64_t)) % 64 == 64 ? 0 : 64 - (5 * sizeof(uint64_t)) % 64];
};

static std::vector<std::unique_ptr<Worker>> g_workers;
static std::atomic<int64_t> g_outstanding{0};
static std::mutex g_overflow_mutex;
static std::vector<int> g_overflow_stack;

static inline void submit_dir_task(Worker& w, int fd) {
    g_outstanding.fetch_add(1, std::memory_order_relaxed);
    if (!w.deque.push(fd)) {
        std::lock_guard<std::mutex> lk(g_overflow_mutex);
        g_overflow_stack.push_back(fd);
    }
}

static inline bool try_take_overflow(int& fd) {
    std::lock_guard<std::mutex> lk(g_overflow_mutex);
    if (g_overflow_stack.empty()) return false;
    fd = g_overflow_stack.back();
    g_overflow_stack.pop_back();
    return true;
}

static void process_directory(Worker& w, int dirfd) {
    alignas(64) char buf[1 << 16];

    for (;;) {
        long nread = raw_getdents64(dirfd, buf, sizeof(buf));
        if (UNLIKELY(nread < 0)) {
            if (errno == EINTR) continue;
            w.error_count++;
            break;
        }
        if (nread == 0) break; 

        long pos = 0;
        while (pos < nread) {
            auto* d = reinterpret_cast<kdirent64*>(buf + pos);
            if (pos + d->d_reclen < nread) {
                __builtin_prefetch(buf + pos + d->d_reclen, 0, 1);
            }
            pos += d->d_reclen;

            const char* name = d->d_name;
            if (UNLIKELY(name[0] == '.' &&
                         (name[1] == '\0' || (name[1] == '.' && name[2] == '\0')))) {
                continue;
            }

            switch (d->d_type) {
                case DT_REG: {
                    kstatx sx{};
                    if (LIKELY(raw_statx(dirfd, name, K_AT_SYMLINK_NOFOLLOW | K_AT_STATX_SYNC_AS_STAT,
                                          K_STATX_SIZE | K_STATX_BLOCKS, &sx) == 0)) {
                        w.apparent_bytes += sx.stx_size;
                        w.disk_bytes += sx.stx_blocks * 512ull;
                        w.file_count++;
                    } else {
                        w.error_count++;
                    }
                    break;
                }
                case DT_DIR: {
                    int fd = openat(dirfd, name,
                                     O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
                    if (LIKELY(fd >= 0)) {
                        w.dir_count++;
                        submit_dir_task(w, fd);
                    } else {
                        w.error_count++;
                    }
                    break;
                }
                case DT_LNK:
                    break;
                default: {
                    kstatx sx{};
                    if (raw_statx(dirfd, name, K_AT_SYMLINK_NOFOLLOW | K_AT_STATX_SYNC_AS_STAT,
                                   K_STATX_TYPE | K_STATX_MODE | K_STATX_SIZE | K_STATX_BLOCKS,
                                   &sx) == 0) {
                        if (S_ISDIR(sx.stx_mode)) {
                            int fd = openat(dirfd, name,
                                             O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
                            if (fd >= 0) {
                                w.dir_count++;
                                submit_dir_task(w, fd);
                            } else {
                                w.error_count++;
                            }
                        } else if (S_ISREG(sx.stx_mode)) {
                            w.apparent_bytes += sx.stx_size;
                            w.disk_bytes += sx.stx_blocks * 512ull;
                            w.file_count++;
                        }
                    } else {
                        w.error_count++;
                    }
                    break;
                }
            }
        }
    }

    close(dirfd);
    g_outstanding.fetch_sub(1, std::memory_order_acq_rel);
}

static void pin_thread_to_cpu(std::thread& t, int cpu) {
    cpu_set_t cpuset;
    CPU_ZERO(&cpuset);
    CPU_SET(cpu, &cpuset);
    pthread_setaffinity_np(t.native_handle(), sizeof(cpu_set_t), &cpuset);
}

static void worker_loop(int id, int num_workers) {
    Worker& w = *g_workers[id];
    int misses = 0;

    while (g_outstanding.load(std::memory_order_acquire) > 0) {
        int fd;
        if (w.deque.pop(fd)) {
            process_directory(w, fd);
            misses = 0;
            continue;
        }
        if (try_take_overflow(fd)) {
            process_directory(w, fd);
            misses = 0;
            continue;
        }
        bool stole = false;
        for (int i = 1; i < num_workers; ++i) {
            int victim = (id + i) % num_workers;
            if (g_workers[victim]->deque.steal(fd)) {
                process_directory(w, fd);
                stole = true;
                break;
            }
        }
        if (stole) {
            misses = 0;
            continue;
        }
        ++misses;
        if (misses < 64) {
            std::this_thread::yield();
        } else {
            std::this_thread::sleep_for(std::chrono::microseconds(50));
        }
    }
}

static std::vector<int> enumerate_allowed_cpus() {
    cpu_set_t set;
    CPU_ZERO(&set);
    std::vector<int> cpus;
    if (sched_getaffinity(0, sizeof(set), &set) == 0) {
        for (int i = 0; i < CPU_SETSIZE; ++i) {
            if (CPU_ISSET(i, &set)) cpus.push_back(i);
        }
    }
    if (cpus.empty()) {
        unsigned n = std::thread::hardware_concurrency();
        for (unsigned i = 0; i < (n ? n : 1); ++i) cpus.push_back(static_cast<int>(i));
    }
    return cpus;
}

static std::string human_bytes(uint64_t bytes) {
    static const char* units[] = {"B", "KiB", "MiB", "GiB", "TiB", "PiB"};
    double v = static_cast<double>(bytes);
    int u = 0;
    while (v >= 1024.0 && u < 5) { v /= 1024.0; ++u; }
    char out[64];
    snprintf(out, sizeof(out), "%.2f %s", v, units[u]);
    return out;
}

int main(int argc, char** argv) {
    const char* path = argc > 1 ? argv[1] : ".";
    std::vector<int> allowed_cpus = enumerate_allowed_cpus();
    int num_threads = argc > 2 ? std::atoi(argv[2]) : static_cast<int>(allowed_cpus.size());
    if (num_threads < 1) num_threads = 1;

    int root_fd = openat(AT_FDCWD, path, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    if (root_fd < 0) {
        std::fprintf(stderr, "fastdu: cannot open '%s': %s\n", path, std::strerror(errno));
        return 1;
    }

    g_workers.reserve(num_threads);
    for (int i = 0; i < num_threads; ++i) g_workers.emplace_back(std::make_unique<Worker>());

    submit_dir_task(*g_workers[0], root_fd);

    auto t0 = std::chrono::steady_clock::now();

    std::vector<std::thread> threads;
    threads.reserve(num_threads);
    for (int i = 0; i < num_threads; ++i) {
        threads.emplace_back(worker_loop, i, num_threads);
        pin_thread_to_cpu(threads.back(), allowed_cpus[i % allowed_cpus.size()]);
    }
    for (auto& t : threads) t.join();

    auto t1 = std::chrono::steady_clock::now();
    double secs = std::chrono::duration<double>(t1 - t0).count();

    uint64_t total_apparent = 0, total_disk = 0, total_files = 0, total_dirs = 0, total_errors = 0;
    for (auto& w : g_workers) {
        total_apparent += w->apparent_bytes;
        total_disk += w->disk_bytes;
        total_files += w->file_count;
        total_dirs += w->dir_count;
        total_errors += w->error_count;
    }

    std::printf("Path:              %s\n", path);
    std::printf("Threads:           %d\n", num_threads);
    std::printf("Apparent size:     %llu bytes (%s)\n",
                (unsigned long long)total_apparent, human_bytes(total_apparent).c_str());
    std::printf("Disk usage:        %llu bytes (%s)\n",
                (unsigned long long)total_disk, human_bytes(total_disk).c_str());
    std::printf("Files:             %llu\n", (unsigned long long)total_files);
    std::printf("Directories:       %llu\n", (unsigned long long)total_dirs);
    std::printf("Errors:            %llu\n", (unsigned long long)total_errors);
    std::printf("Elapsed:           %.4f s\n", secs);
    if (secs > 0) {
        std::printf("Throughput:        %.0f entries/sec\n",
                    (total_files + total_dirs) / secs);
    }
    return 0;
}
