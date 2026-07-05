# fastdu (C++)

A maximum-throughput recursive file-size calculator for Linux, built on raw
syscalls and a lock-free work-stealing scheduler.

## Semantics (read this before comparing against `du`)

`fastdu` reports the sum of `stx_size` over **regular files only**. It does
**not** include:
- the inode size of directories themselves (`du -sb` does — that's the
  entire source of any small discrepancy you'll see vs. `du`)
- symlinks (not followed, not counted — matches `du`'s default non-`-L`
  behavior for link targets, but `du -sb` still counts a symlink's own
  small inode size, which we don't)
- special files (sockets, FIFOs, block/char devices)

It also reports **disk usage** (`stx_blocks * 512`), which is the metric
directly comparable to plain `du -s`.

Verified against `find -type f | wc -l` / `find -type d | wc -l` for exact
count correctness on a real tree — matches exactly (see the empirical
verification in the commit history / conversation; not included here to
keep this file short).

## Design

| Concern | Approach |
|---|---|
| Directory reads | Raw `getdents64` syscall into a reused 64KB stack buffer — no `readdir()` libc buffering/locale overhead, zero heap allocation |
| Descent | `openat(dirfd, name, O_DIRECTORY\|O_NOFOLLOW)` relative to parent fd — no path string building, no repeated path resolution from root |
| File metadata | Raw `statx(STATX_SIZE\|STATX_BLOCKS)` — only the fields needed |
| Type detection | `dirent.d_type` avoids a syscall entirely for the common case; `DT_UNKNOWN` (rare, some FUSE/overlay setups) falls back to `statx` for type |
| Traversal | Iterative — each open dir fd is a task on an explicit work queue; no call-stack recursion, no stack-depth risk on pathological trees |
| Scheduling | Per-thread lock-free Chase-Lev work-stealing deque. Owner pops LIFO (cache-hot, no CAS in the common case); idle threads steal FIFO from others' queues (leaves the producer's freshest work alone, minimizes contention) |
| Termination | Atomic outstanding-task counter (fork-join style) — no barriers, no global lock on the common path |
| Accumulation | Thread-local counters, cache-line aligned/padded, merged once at the end — zero per-file atomic contention |
| Affinity | Each worker pinned to a specific CPU via `pthread_setaffinity_np`, enumerated from the *actual* allowed set (`sched_getaffinity`, respects cgroup/taskset limits) rather than raw core count |
| Zero-copy | Entry names used in place from the kernel's `getdents64` buffer for `openat`/`statx` — never copied into `std::string` |
| Branch hints | `__builtin_expect` on the hot per-entry dispatch (regular files and successful syscalls are the expected path) |
| Prefetch | Next dirent record's header prefetched while the current one is processed |

## What's *not* included, on purpose

- **SIMD**: there is no vectorizable data-parallel work in this problem.
  We're bound by syscall latency and directory/metadata lookups, not by
  bulk data we control the layout of. Adding SIMD here would be
  performance theater. (It *would* matter if this tool also hashed file
  contents — that's a different, memory-bandwidth-bound problem.)
- **NUMA-aware memory placement**: this workload is syscall/IO-latency
  bound, not memory-bandwidth bound, so `numa_alloc_onnode` /
  interleave-by-hand buys essentially nothing over what the kernel already
  does. If your tree is genuinely NUMA-skewed (e.g. some subtrees live on
  storage attached to a specific node's controller), the practical lever is
  `numactl --interleave=all ./fastdu ...` at launch, not code changes.
- **io_uring**: this is the one place a *large* further win plausibly
  exists — batching `openat`/`statx` submissions to eliminate the
  synchronous syscall round-trip per entry, especially valuable against
  NVMe where a cold-cache lookup can dominate. It's a genuinely different
  architecture (submission/completion queues, request lifecycle
  management) and substantial enough to warrant its own implementation
  rather than being bolted onto this one — happy to build it as a fourth
  variant if you want to push further.

## Build

```sh
make            # -O3 -march=native -flto -funroll-loops -fomit-frame-pointer
make pgo        # two-stage profile-guided optimization build (see below)
```

`-march=native` assumes you build and run on the same machine (or an
identical microarchitecture). For a binary you'll ship to a fleet, pin a
specific target instead, e.g. `-march=x86-64-v3` or `-march=skylake-avx512`,
edited into the `Makefile`.

### PGO

```sh
PGO_TRAINING_DIR=/path/representative/of/production make pgo
```

This does an instrumented build, runs it once against a directory tree
that resembles what you'll actually scan in production (profile quality
depends entirely on how representative this run is — training against
`/usr` and then running against a tree of millions of tiny files will not
give you good profile data), then rebuilds using the collected profile.
Produces `fastdu-pgo`.

## Benchmark

```sh
make bench BENCH_DIR=/path/to/scan
```

Uses [hyperfine](https://github.com/sharkdp/hyperfine) if available for
statistically sound repeated measurement, comparing multi-threaded vs.
single-threaded fastdu vs. `du -sb`. Falls back to plain `time` otherwise.

For deeper analysis:

```sh
perf stat -e task-clock,cycles,instructions,cache-misses,context-switches \
    ./fastdu /path/to/scan $(nproc)

# Syscall-level breakdown (expect getdents64/openat/statx to dominate):
strace -c -f ./fastdu /path/to/scan 4 2>&1 | tail -30
```

### What to expect

- **First run (cold cache)**: dominated by storage latency. On NVMe,
  parallelism helps a lot here because many outstanding requests can be
  in flight; on spinning disks, parallelism can *hurt* by turning
  sequential-ish access into seek-heavy access.
- **Warm cache (repeat run)**: dominated by syscall overhead and dentry/
  inode cache lookups, which is where the work-stealing scheduler and
  reduced per-entry overhead (no `readdir()` allocation, no `statx` on
  directories) show up as real wins over naive `nftw`/`std::filesystem`
  based implementations.
- Compare against `find /path -printf '%s\n' | awk '{s+=$1} END {print s}'`
  or `du -sb` on the *same warm-cache run* for a fair baseline — comparing
  a cold-cache `fastdu` run against a warm-cache `du` run (or vice versa)
  will produce a meaningless number.
