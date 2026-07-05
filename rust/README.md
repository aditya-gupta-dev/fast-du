# fastsize — Linux recursive directory-size calculator (Rust)

Benchmark-oriented, syscall-level, work-stealing multithreaded tool that sums
the on-disk size of every file under a directory tree as fast as the kernel
will let it. See the module doc at the top of `src/main.rs` for the full
design rationale, including which "obvious" optimizations (SIMD, NUMA page
placement) were deliberately **not** used because they don't apply to this
workload, and why.

## What it actually does, syscall by syscall

- `openat(2)` the root once.
- `getdents64(2)` in a raw 256 KiB buffer per directory (no `libc::readdir`,
  no allocation per entry — the kernel writes directly into a buffer you
  already own).
- For each entry: `DT_DIR` → `openat(parent_fd, name, O_DIRECTORY|O_NOFOLLOW)`
  and push it as new work. Anything else → `statx(parent_fd, name,
  AT_SYMLINK_NOFOLLOW, STATX_SIZE)` — **the file is never opened**, only its
  metadata is read, relative to the parent directory's fd.
- Symlinks are sized as themselves (not followed), matching `du`'s default.

No path strings are ever concatenated or resolved from the root; every
lookup is one hop, relative to an fd you already have open.

## Build

Requires a reasonably recent stable Rust (1.75+) and, ideally, `lld` and
`llvm-profdata` (from LLVM, for the PGO section) on your `PATH`.

```bash
cd fastsize-rs
cargo build --release
# binary at target/release/fastsize
```

`.cargo/config.toml` already sets `-C target-cpu=native`, and
`Cargo.toml`'s `[profile.release]` already sets fat LTO, a single codegen
unit, `panic = "abort"`, and symbol stripping. This is deliberately the
strongest normal release profile; there is no stronger "-O3" in Rust terms
(`opt-level = 3` **is** rustc's `-O3`).

> `target-cpu=native` means the binary is tuned for *the machine you build
> it on*. If you build on a different CPU generation than the one you
> benchmark/deploy on, either build on the target machine, or replace
> `native` in `.cargo/config.toml` with an explicit microarchitecture (e.g.
> `-C target-cpu=x86-64-v3`) for a portable-but-still-modern baseline.

### PGO (profile-guided optimization)

Worthwhile here mainly because it lets LLVM see the *real* branch
distribution of `getdents64`'s entry-type dispatch (mostly files vs. mostly
directories differs a lot between workloads) and inline/lay out accordingly.

```bash
# 1. Instrumented build
mkdir -p /tmp/fastsize-pgo
RUSTFLAGS="-C target-cpu=native -C profile-generate=/tmp/fastsize-pgo" \
  cargo build --release --target-dir target/pgo-gen

# 2. Run it against representative data (ideally: your real, largest,
#    most-typical target directory tree, run more than once)
./target/pgo-gen/release/fastsize /path/to/representative/tree
./target/pgo-gen/release/fastsize /path/to/another/representative/tree

# 3. Merge the profiles
llvm-profdata merge -o /tmp/fastsize-pgo/merged.profdata /tmp/fastsize-pgo

# 4. Rebuild using the profile
RUSTFLAGS="-C target-cpu=native -C profile-use=/tmp/fastsize-pgo/merged.profdata" \
  cargo build --release --target-dir target/pgo-use

# Final binary:
./target/pgo-use/release/fastsize /path/to/tree
```

Expect PGO to move the needle a few percent at most — this workload is
dominated by syscall/storage latency, not by the branch mispredictions or
inlining decisions PGO fixes. It's worth doing for a benchmark shootout, not
essential for production use.

## Usage

```bash
fastsize <path> [num_threads]
```

`num_threads` defaults to the number of logical CPUs (`num_cpus::get()`,
i.e. `/proc/cpuinfo`/`sched_getaffinity`-derived). Output:

```
total size:  123456789 bytes
files:       48213
directories: 3021
elapsed:     0.041233s
throughput:  1169482 files/sec
```

## Benchmarking correctly

Filesystem benchmarks lie easily if you don't control for the page/dentry
cache. Do both a **cold-cache** and **warm-cache** run and report both —
they measure different things (storage latency vs. pure CPU/syscall
overhead).

```bash
# Warm-cache (repeat a few times, take the median — this is what most
# "how fast is my tool" benchmarks implicitly measure):
hyperfine --warmup 3 './target/release/fastsize /path/to/tree'

# Cold-cache (measures actual NVMe/storage throughput+latency; requires root
# for drop_caches, and only makes sense on a filesystem, not tmpfs):
sync && echo 3 | sudo tee /proc/sys/vm/drop_caches
/usr/bin/time -v ./target/release/fastsize /path/to/tree

# Compare directly against `du` and `find` as sanity baselines:
hyperfine --warmup 3 \
  './target/release/fastsize /path/to/tree' \
  'du -sb /path/to/tree' \
  'find /path/to/tree -type f -printf "%s\n" | awk "{s+=\$1} END {print s}"'
```

Useful lower-level instrumentation:

```bash
# Syscall count/latency breakdown (expect getdents64/statx/openat to
# dominate; if you see anything else showing up heavily, something's wrong):
strace -c -f ./target/release/fastsize /path/to/tree

# Hardware counters — IPC, cache misses, context switches (the last one
# matters a lot for validating that CPU pinning + work-stealing is actually
# keeping threads busy rather than migrating/blocking):
perf stat -e task-clock,context-switches,cpu-migrations,cache-misses,cache-references,instructions,cycles \
  ./target/release/fastsize /path/to/tree

# Confirm CPU pinning actually happened while it runs:
ps -eLo pid,tid,psr,comm | grep fastsize
```

On NVMe, directory-heavy trees are typically metadata/IOPS-bound rather
than bandwidth-bound, so thread count matters more than any single-thread
micro-optimization once you're past 4-8 threads — that's exactly why the
work-stealing design here optimizes for keeping every core issuing syscalls
concurrently rather than for single-thread instruction count.

## Correctness / behavioral notes

- Matches `du`'s default semantics: symlinks are sized as themselves, not
  followed (no `AT_SYMLINK_NOFOLLOW` removal option is exposed, but it's a
  one-line change — see `statx_size`/`open_and_enqueue_dir` — if you want
  "follow symlinks" semantics instead; note that then you must also add
  loop detection, since `du -L`-style following can infinite-loop on a
  self-referential symlink).
- `total size` is **apparent size** (`stx_size`, i.e. what `ls -l`/`stat`
  report), *not* disk usage in blocks (`stx_blocks * 512`, what `du`
  reports by default). Switch `STATX_SIZE`'s consumption from `stx_size` to
  `stx_blocks * 512` in `statx_size`/`statx_size_or_type` if you want
  `du`-equivalent block-usage totals (matters a lot on sparse files and
  filesystems with compression).
- Permission-denied directories/files and entries that vanish mid-walk
  (TOCTOU) are counted in `errors` and skipped, not fatal.
- Not filesystem-boundary-aware (no `-x`/`--one-file-system` equivalent):
  it will cross bind mounts/other filesystems mounted under the tree. Add
  an `stx_dev_major`/`stx_dev_minor` check against the root's device if you
  need that restriction (requires `STATX_BASIC_STATS` or at least adding
  the dev fields to the mask, at the cost of a slightly heavier `statx`).

## Known limitation / honest caveat

This code was written and reviewed carefully but **could not be compiled or
run in the environment that produced it** (no Rust toolchain or network
access to fetch crates was available there). Before relying on it, build it
yourself and sanity-check the total against `du -sb`/`find | wc -l` on a
tree with a known size. The most likely class of any remaining bug is a
libc struct-field type mismatch (e.g. `statx.stx_mode`'s exact width) that
would surface immediately as a compile error, not a silent miscalculation.
