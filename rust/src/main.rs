//! fastsize — maximum-throughput recursive directory size calculator for Linux.
//!
//! Design summary (see README.md for the full rationale of every choice):
//!
//!  * No `std::fs`. Directory listing uses the raw `getdents64(2)` syscall
//!    directly into a reusable per-thread buffer (zero per-entry allocation).
//!  * Every path lookup is done *relative to an open directory fd*
//!    (`openat`/`statx` with `AT_*` dirfd semantics) instead of building and
//!    resolving full path strings. This avoids repeated path-prefix
//!    concatenation/allocation and repeated component-by-component VFS
//!    lookups from the root on every file.
//!  * File sizes are obtained with `statx(dirfd, name, ..., STATX_SIZE)`
//!    directly — the file itself is never `open()`ed, saving an open+close
//!    syscall pair per file.
//!  * Traversal is iterative (explicit work queue), not recursive: no stack
//!    depth risk on pathologically deep trees, and the unit of work (one
//!    open directory fd) is exactly what a work-stealing scheduler wants.
//!  * Work distribution is a classic Chase-Lev work-stealing deque
//!    (`crossbeam-deque`): each worker pushes/pops its own directory
//!    subtree work-locally (LIFO, cache-friendly, no contention) and only
//!    contended-steals from others when it runs dry.
//!  * Termination is detected with a single lock-free outstanding-task
//!    counter (increment-before-push, decrement-after-drain), which is O(1)
//!    per directory and needs no barrier/consensus protocol.
//!  * Each worker accumulates size/file/dir/error counts in plain thread-
//!    local `u64`s — zero atomics on the hot path — and only *converges*
//!    results (a handful of adds) once, at thread join. This is the single
//!    biggest contention-avoidance win in the program.
//!  * Threads are pinned 1:1 to CPUs with `sched_setaffinity` to avoid
//!    migration/cache-locality loss, and the small amount of genuinely
//!    shared state (the injector queue, the outstanding-task counter) is
//!    isolated on its own cache line to prevent false sharing with anything
//!    else.
//!
//! Deliberately NOT done, with justification:
//!  * SIMD: there is no bulk numeric/byte-scan hot loop here that SIMD
//!    would accelerate. `getdents64` parsing walks variable-length records
//!    one at a time (a bit-shift and a struct-field read); the size sum is
//!    a handful of adds per directory. Vectorizing either would add
//!    complexity for zero measurable throughput gain — this workload is
//!    syscall- and storage-latency bound, not compute bound. Reaching for
//!    AVX intrinsics here would be cargo-culting, so it's omitted.
//!  * NUMA-aware page placement: irrelevant — we never map or touch file
//!    *contents*, only metadata, so there's no large buffer whose NUMA node
//!    placement would matter. What *does* matter (and is done) is pinning
//!    worker threads to CPUs so the kernel's own NUMA-aware VFS/dcache
//!    lookups stay local to the calling core.
//!  * `io_uring`: genuinely could help by batching `statx`/`getdents64`
//!    submissions and overlapping syscall latency across many in-flight
//!    directories per thread. It's noted in README.md as the natural next
//!    step but is a substantial rewrite (SQ/CQ ring management, fixed
//!    buffers/files) that would roughly double this file's size and pull
//!    in `io-uring` crate + kernel-version constraints (5.6+ minimum, 5.19+
//!    for io_uring-native statx). Left out to keep this a single, auditable
//!    syscall-based implementation.

use crossbeam_deque::{Injector, Steal, Stealer, Worker};
use std::ffi::CStr;
use std::os::unix::io::RawFd;
use std::sync::atomic::{AtomicBool, AtomicI64, AtomicU64, Ordering};
use std::sync::Arc;
use std::time::Instant;

/// Size of the buffer passed to getdents64. 256 KiB amortizes the syscall
/// cost well for large directories while staying comfortably on the stack-
/// adjacent heap allocation done once per worker thread (not per directory).
const GETDENTS_BUF_SIZE: usize = 256 * 1024;

const D_RECLEN_OFFSET: usize = 16;
const D_TYPE_OFFSET: usize = 18;
const D_NAME_OFFSET: usize = 19;

#[inline]
unsafe fn raw_getdents64(fd: RawFd, buf: &mut [u8]) -> isize {
    libc::syscall(libc::SYS_getdents64, fd, buf.as_mut_ptr(), buf.len()) as isize
}

/// One unit of work: an already-open directory file descriptor.
/// The fd itself *is* the "path" — we never materialize a string path.
struct DirTask {
    fd: RawFd,
}
unsafe impl Send for DirTask {}

#[repr(align(64))] 
struct SharedState {
    injector: Injector<DirTask>,
    stealers: Vec<Stealer<DirTask>>,
    outstanding: AtomicI64,
    done: AtomicBool,
    errors: AtomicU64,
}

#[derive(Default, Clone, Copy)]
struct ThreadResult {
    total_size: u64,
    file_count: u64,
    dir_count: u64,
}

fn main() {
    let mut args = std::env::args_os().skip(1);
    let root_path = match args.next() {
        Some(p) => p,
        None => {
            eprintln!("usage: fastsize <path> [num_threads]");
            std::process::exit(2);
        }
    };
    let num_threads = args
        .next()
        .and_then(|s| s.to_str().and_then(|s| s.parse::<usize>().ok()))
        .unwrap_or_else(num_cpus::get)
        .max(1);

    let root_cpath = match std::ffi::CString::new(root_path.into_encoded_bytes()) {
        Ok(c) => c,
        Err(_) => {
            eprintln!("error: path contains a NUL byte");
            std::process::exit(2);
        }
    };

    let root_fd = unsafe {
        libc::openat(
            libc::AT_FDCWD,
            root_cpath.as_ptr(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        )
    };
    if root_fd < 0 {
        let err = std::io::Error::last_os_error();
        eprintln!("error: cannot open root path: {err}");
        std::process::exit(1);
    }

    let start = Instant::now();

    let workers: Vec<Worker<DirTask>> = (0..num_threads).map(|_| Worker::new_lifo()).collect();
    let stealers: Vec<Stealer<DirTask>> = workers.iter().map(|w| w.stealer()).collect();

    let shared = Arc::new(SharedState {
        injector: Injector::new(),
        stealers,
        outstanding: AtomicI64::new(1), 
        done: AtomicBool::new(false),
        errors: AtomicU64::new(0),
    });

    shared.injector.push(DirTask { fd: root_fd });

    let available_cpus = num_cpus::get();
    let handles: Vec<_> = workers
        .into_iter()
        .enumerate()
        .map(|(id, local)| {
            let shared = Arc::clone(&shared);
            std::thread::Builder::new()
                .name(format!("fastsize-w{id}"))
                .spawn(move || worker_loop(id, available_cpus, local, shared))
                .expect("failed to spawn worker thread")
        })
        .collect();

    let mut total = ThreadResult::default();
    for h in handles {
        let r = h.join().expect("worker thread panicked");
        total.total_size += r.total_size;
        total.file_count += r.file_count;
        total.dir_count += r.dir_count;
    }

    let elapsed = start.elapsed();
    let errors = shared.errors.load(Ordering::Relaxed);

    println!("total size:  {} bytes", total.total_size);
    println!("files:       {}", total.file_count);
    println!("directories: {}", total.dir_count);
    if errors > 0 {
        println!("errors:      {errors} (permission denied / vanished entries, skipped)");
    }
    println!("elapsed:     {:.6}s", elapsed.as_secs_f64());
    if elapsed.as_secs_f64() > 0.0 {
        let files_per_sec = total.file_count as f64 / elapsed.as_secs_f64();
        println!("throughput:  {files_per_sec:.0} files/sec");
    }
}

unsafe fn pin_to_cpu(cpu: usize) {
    let mut set: libc::cpu_set_t = std::mem::zeroed();
    libc::CPU_ZERO(&mut set);
    libc::CPU_SET(cpu % (libc::CPU_SETSIZE as usize), &mut set);
    let _ = libc::sched_setaffinity(0, std::mem::size_of::<libc::cpu_set_t>(), &set);
}

fn find_task(local: &Worker<DirTask>, shared: &SharedState) -> Option<DirTask> {
    if let Some(t) = local.pop() {
        return Some(t);
    }
    for _ in 0..8 {
        match shared.injector.steal_batch_and_pop(local) {
            Steal::Success(t) => return Some(t),
            Steal::Empty => break,
            Steal::Retry => continue,
        }
    }
    for stealer in &shared.stealers {
        loop {
            match stealer.steal() {
                Steal::Success(t) => return Some(t),
                Steal::Empty => break,
                Steal::Retry => continue,
            }
        }
    }
    None
}

fn worker_loop(
    id: usize,
    available_cpus: usize,
    local: Worker<DirTask>,
    shared: Arc<SharedState>,
) -> ThreadResult {
    unsafe { pin_to_cpu(id % available_cpus) };

    let mut buf = vec![0u8; GETDENTS_BUF_SIZE];
    let mut result = ThreadResult::default();

    let mut spins: u32 = 0;

    loop {
        match find_task(&local, &shared) {
            Some(task) => {
                spins = 0;
                process_dir(task.fd, &mut buf, &local, &shared, &mut result);
                unsafe { libc::close(task.fd) };
                if shared.outstanding.fetch_sub(1, Ordering::AcqRel) == 1 {
                    shared.done.store(true, Ordering::Release);
                }
            }
            None => {
                if shared.done.load(Ordering::Acquire) {
                    break;
                }
                spins += 1;
                if spins < 1000 {
                    std::hint::spin_loop();
                } else {
                    std::thread::yield_now();
                }
            }
        }
    }

    result
}

fn process_dir(
    fd: RawFd,
    buf: &mut [u8],
    local: &Worker<DirTask>,
    shared: &SharedState,
    result: &mut ThreadResult,
) {
    result.dir_count += 1;
    loop {
        let nread = unsafe { raw_getdents64(fd, buf) };
        if nread < 0 {
            shared.errors.fetch_add(1, Ordering::Relaxed);
            return;
        }
        if nread == 0 {
            return; 
        }

        let mut offset: usize = 0;
        let nread = nread as usize;
        while offset < nread {
            let reclen = u16::from_ne_bytes([
                buf[offset + D_RECLEN_OFFSET],
                buf[offset + D_RECLEN_OFFSET + 1],
            ]) as usize;
            let d_type = buf[offset + D_TYPE_OFFSET];

            let name: &CStr =
                unsafe { CStr::from_ptr(buf[offset + D_NAME_OFFSET..].as_ptr() as *const i8) };
            let name_bytes = name.to_bytes();

            if name_bytes != b"." && name_bytes != b".." {
                handle_entry(fd, name, d_type, local, shared, result);
            }

            offset += reclen;
        }
    }
}

#[inline]
fn handle_entry(
    parent_fd: RawFd,
    name: &CStr,
    d_type: u8,
    local: &Worker<DirTask>,
    shared: &SharedState,
    result: &mut ThreadResult,
) {
    match d_type {
        libc::DT_DIR => open_and_enqueue_dir(parent_fd, name, local, shared),
        libc::DT_UNKNOWN => {
            match statx_size_or_type(parent_fd, name) {
                EntryKind::Dir => open_and_enqueue_dir(parent_fd, name, local, shared),
                EntryKind::SizedFile(size) => {
                    result.total_size += size;
                    result.file_count += 1;
                }
                EntryKind::Error => {
                    shared.errors.fetch_add(1, Ordering::Relaxed);
                }
            }
        }
        _ => match statx_size(parent_fd, name) {
            Some(size) => {
                result.total_size += size;
                result.file_count += 1;
            }
            None => {
                shared.errors.fetch_add(1, Ordering::Relaxed);
            }
        },
    }
}

fn open_and_enqueue_dir(parent_fd: RawFd, name: &CStr, local: &Worker<DirTask>, shared: &SharedState) {
    let sub_fd = unsafe {
        libc::openat(
            parent_fd,
            name.as_ptr(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC,
        )
    };
    if sub_fd < 0 {
        shared.errors.fetch_add(1, Ordering::Relaxed);
        return;
    }
    shared.outstanding.fetch_add(1, Ordering::AcqRel);
    local.push(DirTask { fd: sub_fd });
}

enum EntryKind {
    Dir,
    SizedFile(u64),
    Error,
}

fn statx_size(dirfd: RawFd, name: &CStr) -> Option<u64> {
    let mut stx: libc::statx = unsafe { std::mem::zeroed() };
    let ret = unsafe {
        libc::statx(
            dirfd,
            name.as_ptr(),
            libc::AT_SYMLINK_NOFOLLOW,
            libc::STATX_SIZE,
            &mut stx,
        )
    };
    if ret == 0 {
        Some(stx.stx_size)
    } else {
        None
    }
}

fn statx_size_or_type(dirfd: RawFd, name: &CStr) -> EntryKind {
    let mut stx: libc::statx = unsafe { std::mem::zeroed() };
    let ret = unsafe {
        libc::statx(
            dirfd,
            name.as_ptr(),
            libc::AT_SYMLINK_NOFOLLOW,
            libc::STATX_TYPE | libc::STATX_SIZE,
            &mut stx,
        )
    };
    if ret != 0 {
        return EntryKind::Error;
    }
    if (stx.stx_mode as u32 & libc::S_IFMT) == libc::S_IFDIR {
        EntryKind::Dir
    } else {
        EntryKind::SizedFile(stx.stx_size)
    }
}
