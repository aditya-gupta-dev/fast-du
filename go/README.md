# fastdu (Go)

Same design as the C++ version, translated to what Go's runtime actually
lets you control. See the C++ README for full semantics (apparent size =
regular files only, disk usage = `blocks*512`, symlinks not followed/not
counted, etc.) — identical here, and verified to produce byte-for-byte
identical output to the C++ binary on the same tree (see Correctness below).

## Design differences from the C++ version, and why

| Concern | C++ | Go | Why the difference |
|---|---|---|---|
| Concurrency unit | OS thread via `std::thread` | goroutine, but a **fixed long-lived pool**, not one-per-directory | A fixed pool lets our own deque (not Go's scheduler) own scheduling/locality decisions, matching the C++ architecture |
| Work-stealing queue | Chase-Lev over `std::atomic` with mixed acquire/release/seqcst ordering | Chase-Lev over `sync/atomic`, always sequentially consistent | Go's memory model (since 1.19) only defines atomics as seqcst — there's no relaxed/acquire/release knob to reach for |
| CPU pinning | `pthread_setaffinity_np` on the actual OS thread | `runtime.LockOSThread()` + `unix.SchedSetaffinity` | Requires locking the goroutine to its OS thread first, since goroutines are M:N multiplexed by default |
| getdents64/openat/statx | Direct syscalls, name pointers used in place | Same — raw `unix.Syscall6` with a pointer straight into the getdents64 buffer, bypassing `unix.Openat`/`unix.Statx`'s string-argument wrappers (which allocate a fresh NUL-terminated copy per call via `BytePtrFromString`) | Avoiding that allocation is the single most impactful Go-specific optimization in this program — see below |
| Cache-line alignment | `alignas(64)` | Manual byte-array padding | Go has no alignment attribute; padding prevents cross-struct false sharing but can't force the first element's address to a 64-byte boundary |
| SIMD / prefetch / branch hints | present in minor amount, mostly N/A for this workload | **absent** | Same reasoning as the C++ README: this workload isn't data-parallel or branch-predictable in a way either would meaningfully help, and Go doesn't expose these as language-level intrinsics anyway |

### The allocation that actually mattered

`unix.Openat(dirfd, name string, ...)` and `unix.Statx(dirfd, name string, ...)`
both take a Go `string` and call `BytePtrFromString` internally — a fresh
heap allocation and copy, per call, for every single file and directory
in the tree. For a tree with a million entries, that's a million small
allocations purely for argument marshalling, before any real work happens.

Since the kernel's `getdents64` output is already NUL-terminated per entry
(padding within `d_reclen` guarantees this), we just take a pointer
directly into that buffer and pass it to a hand-written `unix.Syscall6`
wrapper. Zero allocations, and it's the reason GC mode barely matters for
this program — see below.

## GC modes

Go's runtime reads `GOGC` and `GOMEMLIMIT` from the environment
automatically at startup — you don't need separate builds. The binary also
exposes `-gcmode` as a flag for convenience/scripting:

```sh
./fastdu -path /data -gcmode=default              # GOGC=100 equivalent
./fastdu -path /data -gcmode=off                   # debug.SetGCPercent(-1)
./fastdu -path /data -gcmode=limited -memlimit-mb=256  # off, but with a soft cap
```

Equivalently, without any flag, plain env vars work identically because
the Go runtime itself reads them:

```sh
GOGC=off ./fastdu -path /data
GOGC=off GOMEMLIMIT=256MiB ./fastdu -path /data
```

### What we actually measured

On a scan of `/usr` (~107k files, ~13k directories, warm page cache, 8
threads), across repeated runs:

```
default GC:  0.27-0.28s, 0 GC cycles, 0s total GC pause
GOGC=off:    0.26-0.28s, (GC disabled entirely)
```

**These are statistically indistinguishable, and that's the honest,
correct result for this program** — not a benchmarking failure. Because
the hot path (getdents64 parsing, openat, statx) allocates nothing, the
default-GC run never generates enough garbage to trigger even a single
collection. `GOGC=off` has nothing to disable in practice here.

This is a real, useful finding, not a null result to gloss over: **the
allocation-avoidance work above did more for this program than any GC
tuning could**, because it eliminated the garbage that GC tuning would
otherwise need to manage. If you fork this to do more per-file work (content
hashing, building a path string per file, collecting results into growing
slices instead of fixed accumulators), allocations will reappear and GC
mode will start to matter — at which point:

- **`default` (GOGC=100)**: safe general-purpose choice. The collector
  keeps heap growth bounded by re-collecting roughly every time live heap
  doubles. Costs some CPU to GC workers concurrently with your scan.
- **`off` (GOGC=-1)**: eliminates all GC CPU overhead and STW pauses
  entirely. Correct choice for a short-lived batch job where you know
  allocations are bounded (e.g. one accumulator struct per worker, no
  per-file growth) — the risk is exactly proportional to how *not*-bounded
  your actual allocations are. If something unexpectedly allocates
  per-entry (e.g. you add per-file path logging that builds strings), this
  mode will let memory grow completely unchecked until OOM.
- **`limited` (GOGC=-1 + GOMEMLIMIT)**: the recommended pattern for
  exactly this kind of "should be zero-alloc but I want a safety net"
  situation. GC stays off in the common case, but the runtime will still
  collect if resident memory approaches the limit, so a bug that
  introduces unexpected per-entry allocation degrades gracefully (slower,
  via GC kicking back in) instead of getting OOM-killed.

### GOMAXPROCS

Set explicitly to the worker count via `-threads` (default: the actual
allowed CPU set from `sched_getaffinity`, which respects cgroup/container
CPU limits — not just the raw core count `runtime.NumCPU()` would report
in every environment). Since Go 1.21, the runtime auto-detects cgroup CPU
quota for its default `GOMAXPROCS`, but setting it explicitly removes any
ambiguity and matches the worker pool size exactly, which matters here
since worker count also equals deque count.

### Other runtime flags worth knowing about, not exposed by this binary

- `GODEBUG=asyncpreemptoff=1`: disables signal-based goroutine preemption.
  Saves a small amount of overhead if you have long-running tight loops
  (which our per-getdents64-buffer inner loop arguably is), at the cost of
  the runtime being unable to preempt a goroutine that never makes a
  function call with a preemption check. Not enabled by default here
  because the risk/reward is marginal for this workload — the inner loop
  does make syscalls constantly, which are natural preemption points.
- `GOMAXPROCS` mismatch with CPU affinity: if you set `-threads` higher
  than the number of CPUs your pinning loop actually assigns (i.e. you
  oversubscribe), extra goroutines still get created and scheduled onto
  the pinned OS threads round-robin by Go's scheduler — harmless for this
  program (workers are symmetric), just not the 1:1 mapping you'd want if
  you were doing something latency-sensitive per thread.

## Build

```sh
make            # CGO_ENABLED=0 go build -ldflags="-s -w"
```

### A network note

`golang.org/x/sys` is fetched through a `replace` directive in `go.mod`
pointing at its GitHub mirror (`github.com/golang/sys`), because this was
built in an environment whose network egress allowlist includes
`github.com`/`codeload.github.com` but not `golang.org` (which the
canonical module path needs for `go-import` meta-tag discovery). If you're
building with normal, unrestricted network access, you can delete the
`replace` line from `go.mod` and everything works identically against the
canonical module.

## Correctness

Verified against both `find -type f | wc -l` (exact match) and the C++
implementation (byte-for-byte identical apparent size, disk usage, file
count, and directory count) on the same live directory tree.

## Benchmark

```sh
make bench BENCH_DIR=/path/to/scan
```

Runs all three GC modes plus a single-threaded baseline back-to-back on a
warm page cache (the only fair comparison — see above for why cache state
dominates everything else on the first, cold run), plus `du -sb` for
reference.
